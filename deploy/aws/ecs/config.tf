# The configuration of bilge-pump: bilge_pump_config_yaml as it is, or generated
# from the sources and the policy variables.

locals {
  managed = var.bilge_pump_config_yaml == "" && length(var.sources) > 0

  encryption_key_arn = local.managed ? (var.encryption_kms_key_arn != "" ? var.encryption_kms_key_arn : aws_kms_key.backup[0].arn) : ""
  copy_key_arns      = distinct([for c in var.copies : c.kms_key_arn if c.kms_key_arn != ""])

  # Sections are encoded one by one because their parts differ in type.
  wrappers = concat(
    [jsonencode({ type = "aws-kms", keyId = local.encryption_key_arn })],
    length(var.recovery_recipients) > 0 ? [jsonencode({ type = "age", recipients = var.recovery_recipients })] : [],
  )

  immutability = var.immutability_mode == "none" ? jsonencode({ mode = "none" }) : jsonencode({
    mode           = var.immutability_mode
    period         = "${var.immutability_days}d"
    extendOnRetain = true
  })

  destinations = [
    for d in concat(
      [{ name = "primary", bucket = var.backup_bucket_name, region = data.aws_region.current.region }],
      [for c in var.copies : { name = c.name, bucket = c.bucket, region = c.region }],
      ) : {
      name         = d.name
      storage      = { type = "s3", s3 = { bucket = d.bucket, region = d.region } }
      encryption   = { wrappers = [for w in local.wrappers : jsondecode(w)] }
      immutability = jsondecode(local.immutability)
    }
  ]

  # An unchanged repository keeps its snapshot for up to 7 days. Without a
  # persistent cache, drills can't tell a quiet repository from one whose
  # backups stopped, so they have to accept snapshots of that age.
  drill_max_age = var.cache_storage == "efs" ? "48h" : "192h"

  policy = merge(
    {
      name          = var.policy_name
      sources       = [for s in var.sources : s.name]
      destinations  = local.destinations[*].name
      notifications = concat(local.create_alerts ? ["aws-alerts"] : [], [for n in var.notifications : n.name])
      concurrency   = var.concurrency
      retention     = var.retention
      drill         = { enabled = var.drill_schedule != "", schedule = var.drill_schedule, maxAge = local.drill_max_age }
      verify        = { schedule = var.verify_schedule }
      # Only the server reads the schedules; tasks are started by EventBridge.
      schedule = { cron = var.schedule, timezone = var.schedule_timezone, missedRuns = "run-once" }
    },
    var.policy,
  )

  notifiers = concat(
    local.create_alerts ? [jsonencode({ name = "aws-alerts", type = "sns", sns = { topicArn = aws_sns_topic.alerts[0].arn } })] : [],
    [for n in var.notifications : jsonencode(n)],
  )

  generated_config = join("", compact([
    yamlencode({ version = 1 }),
    yamlencode({ telemetry = { log = { format = "json" }, metrics = { enabled = local.console } } }),
    local.console ? yamlencode({
      server = {
        listen     = ":8080"
        publicUrl  = var.public_url
        configMode = local.managed ? "file" : "database"
        store = {
          driver = local.use_postgres ? "postgres" : "sqlite"
          dsn    = local.use_postgres ? "env:BILGE_PUMP_DATABASE_URL" : null
        }
        trustedProxies = ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]
      }
    }) : "",
    local.managed ? yamlencode({ sources = var.sources }) : "",
    local.managed ? yamlencode({ destinations = local.destinations }) : "",
    local.managed ? yamlencode({ policies = [local.policy] }) : "",
    local.managed && length(local.notifiers) > 0 ? yamlencode({ notifications = [for n in local.notifiers : jsondecode(n)] }) : "",
  ]))

  config_yaml = var.bilge_pump_config_yaml != "" ? var.bilge_pump_config_yaml : local.generated_config
}

resource "aws_kms_key" "backup" {
  count                   = local.managed && var.encryption_kms_key_arn == "" ? 1 : 0
  description             = "Unlocks the bilge-pump backups of ${var.name}"
  enable_key_rotation     = true
  deletion_window_in_days = var.kms_deletion_window_days
  tags                    = local.tags
}

resource "aws_kms_alias" "backup" {
  count         = length(aws_kms_key.backup)
  name          = "alias/${var.name}-backup"
  target_key_id = aws_kms_key.backup[0].key_id
}

check "recovery" {
  assert {
    condition     = !local.managed || length(var.recovery_recipients) > 0
    error_message = "Backups can only be opened with one KMS key. Set recovery_recipients to an age public key whose private key is kept outside this AWS account."
  }
}
