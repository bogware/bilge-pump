# mode = "scheduled": EventBridge Scheduler starts one Fargate task per run.

locals {
  # "" stands for an unsplit policy.
  shards = var.shards > 1 ? [for i in range(1, var.shards + 1) : "${i}/${var.shards}"] : [""]

  jobs = local.scheduled ? merge(
    { for s in local.shards : (s == "" ? "backup" : "backup-${split("/", s)[0]}") => {
      schedule = var.schedule
      command  = concat(["backup", "--policy", var.policy_name], s == "" ? [] : ["--shard", s])
    } },
    { for s in compact([var.verify_schedule]) : "verify" => { schedule = s, command = ["verify", "--policy", var.policy_name] } },
    { for s in compact([var.drill_schedule]) : "drill" => { schedule = s, command = ["drill", "--policy", var.policy_name] } },
    var.extra_schedules,
  ) : {}

  # EventBridge has a year field and wants "?" for the unrestricted one of
  # day of month and day of week.
  cron_fields = { for k, j in local.jobs : k => split(" ", j.schedule) }
  job_cron = {
    for k, f in local.cron_fields : k => (
      f[4] == "*"
      ? "cron(${f[0]} ${f[1]} ${f[2]} ${f[3]} ? *)"
      : "cron(${f[0]} ${f[1]} ? ${f[3]} ${upper(f[4])} *)"
    )
  }

  # Runs the command and reports its outcome in one log line, in the format
  # of the server. The alarms for missed backups count these.
  job_script = <<-EOT
    printf '%s' "$BILGE_PUMP_CONFIG_YAML" > /tmp/bilge-pump.yaml || exit 1
    bilge-pump --config /tmp/bilge-pump.yaml "$@"
    code=$?
    case $code in 0) status=success;; 3) status=partial;; 4) status=skipped;; *) status=failed;; esac
    type=$1 shard= prev=
    for arg in "$@"; do [ "$prev" = --shard ] && shard=$arg; prev=$arg; done
    printf '{"level":"INFO","msg":"job finished","type":"%s","status":"%s","shard":"%s","exitCode":%d}\n' "$type" "$status" "$shard" "$code"
    exit $code
  EOT
}

resource "aws_ecs_task_definition" "job" {
  count                    = local.scheduled ? 1 : 0
  family                   = "${var.name}-job"
  requires_compatibilities = ["FARGATE"]
  network_mode             = "awsvpc"
  cpu                      = var.cpu
  memory                   = var.memory
  execution_role_arn       = aws_iam_role.execution.arn
  task_role_arn            = aws_iam_role.task.arn

  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = var.cpu_architecture
  }

  ephemeral_storage {
    size_in_gib = var.ephemeral_storage_gib
  }

  volume {
    name = "data"

    dynamic "efs_volume_configuration" {
      for_each = var.cache_storage == "efs" ? [1] : []
      content {
        file_system_id     = aws_efs_file_system.cache[0].id
        transit_encryption = "ENABLED"
        authorization_config {
          access_point_id = aws_efs_access_point.cache[0].id
          iam             = "ENABLED"
        }
      }
    }
  }

  volume {
    name = "tmp"
  }

  # Schedules and `aws ecs run-task` override the command with the arguments
  # of bilge-pump.
  container_definitions = jsonencode([merge(local.container, {
    entryPoint = ["/bin/sh", "-c", local.job_script, "bilge-pump"]
    command    = ["doctor"]
  })])

  tags = local.tags

  lifecycle {
    precondition {
      condition     = local.managed || var.bilge_pump_config_yaml != ""
      error_message = "mode = \"scheduled\" needs sources or bilge_pump_config_yaml."
    }
  }

  depends_on = [aws_efs_mount_target.cache]
}

data "aws_iam_policy_document" "scheduler_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["scheduler.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

resource "aws_iam_role" "scheduler" {
  count              = local.scheduled ? 1 : 0
  name               = "${var.name}-scheduler"
  assume_role_policy = data.aws_iam_policy_document.scheduler_assume.json
  tags               = local.tags
}

data "aws_iam_policy_document" "scheduler" {
  count = local.scheduled ? 1 : 0

  statement {
    sid       = "StartTasks"
    actions   = ["ecs:RunTask"]
    resources = ["${aws_ecs_task_definition.job[0].arn_without_revision}:*"]
    condition {
      test     = "ArnEquals"
      variable = "ecs:cluster"
      values   = [aws_ecs_cluster.this.arn]
    }
  }

  statement {
    sid       = "TagStartedTasks"
    actions   = ["ecs:TagResource"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "ecs:CreateAction"
      values   = ["RunTask"]
    }
  }

  statement {
    sid       = "PassTaskRoles"
    actions   = ["iam:PassRole"]
    resources = [aws_iam_role.execution.arn, aws_iam_role.task.arn]
    condition {
      test     = "StringEquals"
      variable = "iam:PassedToService"
      values   = ["ecs-tasks.amazonaws.com"]
    }
  }
}

resource "aws_iam_role_policy" "scheduler" {
  count  = local.scheduled ? 1 : 0
  name   = "${var.name}-scheduler"
  role   = aws_iam_role.scheduler[0].id
  policy = data.aws_iam_policy_document.scheduler[0].json
}

resource "aws_scheduler_schedule" "job" {
  for_each                     = local.jobs
  name                         = "${var.name}-${each.key}"
  description                  = "bilge-pump ${join(" ", each.value.command)}"
  schedule_expression          = local.job_cron[each.key]
  schedule_expression_timezone = var.schedule_timezone

  flexible_time_window {
    mode = "OFF"
  }

  target {
    arn      = aws_ecs_cluster.this.arn
    role_arn = aws_iam_role.scheduler[0].arn
    input    = jsonencode({ containerOverrides = [{ name = "bilge-pump", command = each.value.command }] })

    ecs_parameters {
      task_definition_arn = aws_ecs_task_definition.job[0].arn
      launch_type         = "FARGATE"
      propagate_tags      = "TASK_DEFINITION"

      network_configuration {
        subnets          = var.private_subnet_ids
        security_groups  = [aws_security_group.task.id]
        assign_public_ip = var.assign_public_ip
      }
    }

    retry_policy {
      maximum_event_age_in_seconds = 3600
      maximum_retry_attempts       = 10
    }
  }

  depends_on = [aws_iam_role_policy.scheduler]
}
