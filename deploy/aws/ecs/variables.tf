variable "name" {
  description = "Name prefix for all resources."
  type        = string
  default     = "bilge-pump"
}

variable "tags" {
  description = "Tags applied to all resources."
  type        = map(string)
  default     = {}
}

variable "mode" {
  description = "\"console\": an always-on server with web console, API and its own scheduler, behind a load balancer. \"scheduled\": no server; EventBridge Scheduler starts a task for each run, and nothing runs in between."
  type        = string
  default     = "console"

  validation {
    condition     = contains(["console", "scheduled"], var.mode)
    error_message = "mode must be console or scheduled."
  }
}

# --- Networking -------------------------------------------------------------

variable "vpc_id" {
  description = "VPC to deploy into."
  type        = string
}

variable "private_subnet_ids" {
  description = "Private subnets for tasks, EFS mount targets and RDS (at least two AZs)."
  type        = list(string)
}

variable "public_subnet_ids" {
  description = "Subnets for the load balancer (public for internet-facing, private for internal). Required with mode = \"console\"."
  type        = list(string)
  default     = []
}

variable "assign_public_ip" {
  description = "Give tasks a public IP address. Needed in subnets that reach the internet without a NAT gateway."
  type        = bool
  default     = false
}

variable "internal_load_balancer" {
  description = "Create an internal (private) ALB instead of an internet-facing one."
  type        = bool
  default     = true
}

variable "allowed_ingress_cidrs" {
  description = "CIDRs allowed to reach the console/API through the ALB."
  type        = list(string)
  default     = []
}

variable "certificate_arn" {
  description = "ACM certificate ARN for the HTTPS listener. Required with mode = \"console\"."
  type        = string
  default     = ""
}

variable "ssl_policy" {
  description = "ALB TLS policy."
  type        = string
  default     = "ELBSecurityPolicy-TLS13-1-2-2021-06"
}

variable "alb_access_logs_bucket" {
  description = "Optional S3 bucket name for ALB access logs."
  type        = string
  default     = ""
}

# --- Task -------------------------------------------------------------------

variable "image" {
  description = "Container image (pin a digest in production), e.g. ghcr.io/bogware/bilge-pump:0.5.0@sha256:..."
  type        = string
  default     = "ghcr.io/bogware/bilge-pump:0.5.0"
}

variable "cpu" {
  description = "Task CPU units."
  type        = number
  default     = 1024
}

variable "memory" {
  description = "Task memory (MiB)."
  type        = number
  default     = 4096
}

variable "cpu_architecture" {
  description = "X86_64 or ARM64."
  type        = string
  default     = "ARM64"
}

variable "desired_count" {
  description = "Number of server tasks. Values above 1 require PostgreSQL (create_rds or external_database_url_secret_arn)."
  type        = number
  default     = 1

  validation {
    condition     = var.desired_count >= 0 && var.desired_count <= 10
    error_message = "desired_count must be between 0 and 10."
  }
}

variable "bilge_pump_config_yaml" {
  description = "Complete bilge-pump configuration (YAML), instead of the one generated from `sources`. Must not contain secret values; use env:/aws-sm: references. Written to /tmp/bilge-pump.yaml at container start."
  type        = string
  default     = ""
}

variable "public_url" {
  description = "External URL of the console (used for OIDC redirects and notification links)."
  type        = string
  default     = ""
}

variable "environment" {
  description = "Additional plain environment variables."
  type        = map(string)
  default     = {}
}

variable "secrets" {
  description = "Environment variables injected from Secrets Manager / SSM: map of ENV_NAME => secret or parameter ARN (optionally with :json-key:: suffix)."
  type        = map(string)
  default     = {}
}

variable "runtime_secret_arns" {
  description = "Secrets Manager ARNs the application may read at runtime via aws-sm: references."
  type        = list(string)
  default     = []
}

variable "runtime_ssm_parameter_arns" {
  description = "SSM parameter ARNs the application may read at runtime via aws-ssm: references."
  type        = list(string)
  default     = []
}

variable "enable_execute_command" {
  description = "Enable ECS Exec for break-glass debugging."
  type        = bool
  default     = false
}

variable "log_retention_days" {
  description = "CloudWatch Logs retention."
  type        = number
  default     = 365
}

variable "logs_kms_key_arn" {
  description = "Optional KMS key for CloudWatch Logs encryption."
  type        = string
  default     = null
}

# --- Backup policy ----------------------------------------------------------
# With `sources` set, the module writes the whole bilge-pump configuration:
# these sources, the backup bucket (and copies) as destinations, and one policy.

variable "sources" {
  description = "Sources to back up, in the format of the `sources` section of the bilge-pump configuration. Credentials are references such as env:GITHUB_TOKEN (see `secrets`) or aws-sm:NAME (see `runtime_secret_arns`)."
  type        = any
  default     = []
}

variable "policy_name" {
  description = "Name of the generated policy, and of the policy the schedules run."
  type        = string
  default     = "nightly"
}

variable "policy" {
  description = "Further settings of the generated policy, such as artifacts or incremental. Overrides the module's own."
  type        = any
  default     = {}
}

variable "retention" {
  description = "Retention rules of the generated policy."
  type        = any
  default     = { keepDaily = 14, keepWeekly = 8, keepMonthly = 12 }
}

variable "concurrency" {
  description = "Repositories backed up at the same time by a task."
  type        = number
  default     = 8
}

variable "schedule" {
  description = "When to back up: a cron expression with 5 fields. Name days of the week (SUN, MON-FRI) instead of numbering them."
  type        = string
  default     = "0 2 * * *"

  validation {
    condition     = can(regex("^\\S+ \\S+ (\\S+ \\S+ \\*|\\* \\S+ [A-Za-z,-]+)$", var.schedule))
    error_message = "schedule must have 5 fields, name days of the week, and restrict at most one of day of the month and day of the week."
  }
}

variable "shards" {
  description = "Split each backup across this many tasks that run at the same time (mode = \"scheduled\"). Useful from a few thousand repositories."
  type        = number
  default     = 1

  validation {
    condition     = var.shards >= 1 && var.shards <= 100 && floor(var.shards) == var.shards
    error_message = "shards must be a whole number from 1 to 100."
  }
}

variable "verify_schedule" {
  description = "When to verify the stored backups (same format; empty = never)."
  type        = string
  default     = "0 14 * * SAT"

  validation {
    condition     = var.verify_schedule == "" || can(regex("^\\S+ \\S+ (\\S+ \\S+ \\*|\\* \\S+ [A-Za-z,-]+)$", var.verify_schedule))
    error_message = "verify_schedule must have 5 fields, name days of the week, and restrict at most one of day of the month and day of the week."
  }
}

variable "drill_schedule" {
  description = "When to run a restore drill (same format; empty = never)."
  type        = string
  default     = "0 14 * * SUN"

  validation {
    condition     = var.drill_schedule == "" || can(regex("^\\S+ \\S+ (\\S+ \\S+ \\*|\\* \\S+ [A-Za-z,-]+)$", var.drill_schedule))
    error_message = "drill_schedule must have 5 fields, name days of the week, and restrict at most one of day of the month and day of the week."
  }
}

variable "schedule_timezone" {
  description = "IANA time zone of the schedules."
  type        = string
  default     = "UTC"
}

variable "extra_schedules" {
  description = "More scheduled commands (mode = \"scheduled\"), for example { monthly-full = { schedule = \"0 3 1 * *\", command = [\"backup\", \"--full\"] } }."
  type = map(object({
    schedule = string
    command  = list(string)
  }))
  default = {}

  validation {
    condition     = alltrue([for s in var.extra_schedules : can(regex("^\\S+ \\S+ (\\S+ \\S+ \\*|\\* \\S+ [A-Za-z,-]+)$", s.schedule))])
    error_message = "Schedules must have 5 fields, name days of the week, and restrict at most one of day of the month and day of the week."
  }
}

variable "immutability_mode" {
  description = "Object Lock of the generated destinations: governance (default), compliance (no one can shorten it, not even the account's root user) or none."
  type        = string
  default     = "governance"

  validation {
    condition     = contains(["governance", "compliance", "none"], var.immutability_mode)
    error_message = "immutability_mode must be governance, compliance or none."
  }
}

variable "immutability_days" {
  description = "How long each backup stays locked."
  type        = number
  default     = 30
}

variable "encryption_kms_key_arn" {
  description = "KMS key that protects the encryption keys of the generated destinations (empty = create one)."
  type        = string
  default     = ""
}

variable "kms_deletion_window_days" {
  description = "Days before a created KMS key is really deleted after the module is destroyed."
  type        = number
  default     = 30
}

variable "recovery_recipients" {
  description = "age public keys that can also open the backups. Keep the private keys offline: they are the way in when the KMS key, its region or the account is lost."
  type        = list(string)
  default     = []
}

variable "copies" {
  description = "Buckets in other regions or accounts that get a second copy. The deploy/aws/bucket module creates them."
  type = list(object({
    name        = string
    bucket      = string
    region      = string
    kms_key_arn = optional(string, "")
  }))
  default = []
}

# --- Alerts -----------------------------------------------------------------

variable "create_alerts" {
  description = "Create an SNS topic with alarms for missed backups and failed tasks (default: when the module runs scheduled tasks or generates the configuration)."
  type        = bool
  default     = null
}

variable "alert_emails" {
  description = "Email addresses subscribed to the alerts. Each one gets a confirmation mail first."
  type        = list(string)
  default     = []
}

variable "missed_backup_hours" {
  description = "Raise an alarm when no backup finished for this many hours."
  type        = number
  default     = 30

  validation {
    condition     = var.missed_backup_hours >= 2 && var.missed_backup_hours <= 168
    error_message = "missed_backup_hours must be between 2 and 168."
  }
}

variable "notifications" {
  description = "More notifiers, in the format of the `notifications` section of the bilge-pump configuration: Slack, Teams, webhooks, PagerDuty."
  type        = any
  default     = []
}

# --- Cache storage ----------------------------------------------------------

variable "cache_storage" {
  description = "Where unit workspaces (git mirrors) live: \"efs\" (persistent, recommended) or \"ephemeral\" (Fargate ephemeral storage, lost on task replacement)."
  type        = string
  default     = "efs"

  validation {
    condition     = contains(["efs", "ephemeral"], var.cache_storage)
    error_message = "cache_storage must be efs or ephemeral."
  }
}

variable "ephemeral_storage_gib" {
  description = "Fargate ephemeral storage size (21-200 GiB). Used for /tmp and, with cache_storage=ephemeral, the cache."
  type        = number
  default     = 100

  validation {
    condition     = var.ephemeral_storage_gib >= 21 && var.ephemeral_storage_gib <= 200
    error_message = "ephemeral_storage_gib must be between 21 and 200."
  }
}

variable "efs_throughput_mode" {
  description = "EFS throughput mode (elastic recommended for bursty backup workloads)."
  type        = string
  default     = "elastic"
}

# --- Database ---------------------------------------------------------------

variable "create_rds" {
  description = "Create an RDS PostgreSQL instance for server state (mode = \"console\" only)."
  type        = bool
  default     = true
}

variable "external_database_url_secret_arn" {
  description = "Secrets Manager ARN holding a PostgreSQL DSN, when not creating RDS. Leave empty with create_rds=false to use SQLite on the cache volume (single task only)."
  type        = string
  default     = ""
}

variable "db_instance_class" {
  description = "RDS instance class."
  type        = string
  default     = "db.t4g.small"
}

variable "db_engine_version" {
  description = "RDS PostgreSQL major version."
  type        = string
  default     = "17"
}

variable "db_allocated_storage" {
  description = "RDS storage (GiB)."
  type        = number
  default     = 20
}

variable "db_multi_az" {
  description = "Multi-AZ RDS deployment."
  type        = bool
  default     = true
}

variable "db_deletion_protection" {
  description = "RDS deletion protection."
  type        = bool
  default     = true
}

variable "db_backup_retention_days" {
  description = "RDS automated backup retention."
  type        = number
  default     = 14
}

# --- Backup bucket ----------------------------------------------------------

variable "create_backup_bucket" {
  description = "Create an S3 bucket for backups with versioning, Object Lock and TLS-only policy."
  type        = bool
  default     = true
}

variable "backup_bucket_name" {
  description = "Name of the backup bucket to create, or of an existing bucket when create_backup_bucket=false."
  type        = string
}

variable "object_lock_enabled" {
  description = "Enable S3 Object Lock on the created bucket (cannot be disabled later). bilge-pump sets per-object retention; a default bucket retention is optional."
  type        = bool
  default     = true
}

variable "object_lock_default_mode" {
  description = "Optional default retention mode (GOVERNANCE or COMPLIANCE). Empty = no bucket default; bilge-pump applies per-object locks."
  type        = string
  default     = ""

  validation {
    condition     = contains(["", "GOVERNANCE", "COMPLIANCE"], var.object_lock_default_mode)
    error_message = "object_lock_default_mode must be empty, GOVERNANCE or COMPLIANCE."
  }
}

variable "object_lock_default_days" {
  description = "Default retention days when object_lock_default_mode is set."
  type        = number
  default     = 30
}

variable "noncurrent_version_expiration_days" {
  description = "Expire noncurrent object versions after this many days (0 = never). Must exceed your immutability period."
  type        = number
  default     = 400
}

variable "backup_bucket_kms_key_arn" {
  description = "KMS key for S3 SSE-KMS on the created bucket (empty = SSE-S3)."
  type        = string
  default     = ""
}

variable "kms_key_arns" {
  description = "KMS keys the task may use (bilge-pump keyring wrappers of type aws-kms, SSE-KMS)."
  type        = list(string)
  default     = []
}
