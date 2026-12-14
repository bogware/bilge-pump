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
  description = "Subnets for the load balancer (public for internet-facing, private for internal)."
  type        = list(string)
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
  description = "ACM certificate ARN for the HTTPS listener."
  type        = string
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
  description = "Bootstrap bilge-pump configuration (YAML). Must not contain secret values; use env:/aws-sm: references. Written to /tmp/bilge-pump.yaml at container start."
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
  description = "Create an RDS PostgreSQL instance for server state."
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
