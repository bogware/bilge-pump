output "url" {
  description = "HTTPS URL of the load balancer (point your DNS name at alb_dns_name)."
  value       = local.console ? "https://${aws_lb.this[0].dns_name}" : null
}

output "alb_dns_name" {
  description = "Load balancer DNS name."
  value       = local.console ? aws_lb.this[0].dns_name : null
}

output "alb_zone_id" {
  description = "Load balancer hosted zone ID (for Route 53 alias records)."
  value       = local.console ? aws_lb.this[0].zone_id : null
}

output "cluster_name" {
  description = "ECS cluster name."
  value       = aws_ecs_cluster.this.name
}

output "service_name" {
  description = "ECS service name."
  value       = local.console ? aws_ecs_service.this[0].name : null
}

output "task_role_arn" {
  description = "IAM role used by bilge-pump (grant it access to extra KMS keys / secrets as needed)."
  value       = aws_iam_role.task.arn
}

output "task_security_group_id" {
  description = "Security group of the bilge-pump tasks."
  value       = aws_security_group.task.id
}

output "backup_bucket" {
  description = "Backup bucket name."
  value       = var.backup_bucket_name
}

output "database_url_secret_arn" {
  description = "Secrets Manager ARN of the PostgreSQL DSN (when created)."
  value       = local.create_rds ? aws_secretsmanager_secret.database_url[0].arn : null
}

output "log_group" {
  description = "CloudWatch log group."
  value       = aws_cloudwatch_log_group.this.name
}

output "job_task_definition" {
  description = "Task definition of the scheduled tasks (mode = \"scheduled\"). Use it with `aws ecs run-task` to start a backup or restore by hand."
  value       = local.scheduled ? aws_ecs_task_definition.job[0].arn : null
}

output "alerts_topic_arn" {
  description = "SNS topic that receives alarms and bilge-pump notifications."
  value       = local.create_alerts ? aws_sns_topic.alerts[0].arn : null
}

output "encryption_kms_key_arn" {
  description = "KMS key that unlocks the backups. They can't be read without it or one of the recovery_recipients."
  value       = local.managed ? local.encryption_key_arn : null
}

output "bilge_pump_config_yaml" {
  description = "Configuration the tasks run with."
  value       = local.config_yaml
}
