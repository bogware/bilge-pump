output "url" {
  description = "HTTPS URL of the load balancer (point your DNS name at alb_dns_name)."
  value       = "https://${aws_lb.this.dns_name}"
}

output "alb_dns_name" {
  description = "Load balancer DNS name."
  value       = aws_lb.this.dns_name
}

output "alb_zone_id" {
  description = "Load balancer hosted zone ID (for Route 53 alias records)."
  value       = aws_lb.this.zone_id
}

output "cluster_name" {
  description = "ECS cluster name."
  value       = aws_ecs_cluster.this.name
}

output "service_name" {
  description = "ECS service name."
  value       = aws_ecs_service.this.name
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
  value       = var.create_rds ? aws_secretsmanager_secret.database_url[0].arn : null
}

output "log_group" {
  description = "CloudWatch log group."
  value       = aws_cloudwatch_log_group.this.name
}
