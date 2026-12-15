variable "name" {
  description = "Bucket name."
  type        = string
}

variable "object_lock_enabled" {
  description = "Enable S3 Object Lock (can't be disabled later). bilge-pump sets the lock of each object."
  type        = bool
  default     = true
}

variable "writer_role_arns" {
  description = "Task roles of bilge-pump in other accounts (output task_role_arn of the ecs module). Roles of the bucket's own account don't need this."
  type        = list(string)
  default     = []
}

variable "kms_key_arn" {
  description = "KMS key for SSE-KMS (empty = SSE-S3). For writers in another account, its key policy must allow them."
  type        = string
  default     = ""
}

variable "noncurrent_version_expiration_days" {
  description = "Expire noncurrent object versions after this many days (0 = never). Must exceed the lock period."
  type        = number
  default     = 400
}

variable "tags" {
  description = "Tags of the bucket."
  type        = map(string)
  default     = {}
}

output "bucket" {
  description = "Bucket name."
  value       = aws_s3_bucket.this.id
}

output "arn" {
  description = "Bucket ARN."
  value       = aws_s3_bucket.this.arn
}
