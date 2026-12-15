# Runs without AWS: terraform init -backend=false && terraform test

mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
  }
  mock_data "aws_region" {
    defaults = { region = "us-east-1" }
  }
  mock_data "aws_partition" {
    defaults = { partition = "aws" }
  }
  mock_data "aws_caller_identity" {
    defaults = { account_id = "111111111111" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::111111111111:role/bilge-pump" }
  }
  mock_resource "aws_ecs_cluster" {
    defaults = { arn = "arn:aws:ecs:us-east-1:111111111111:cluster/bilge-pump" }
  }
  mock_resource "aws_ecs_task_definition" {
    defaults = {
      arn                  = "arn:aws:ecs:us-east-1:111111111111:task-definition/bilge-pump:1"
      arn_without_revision = "arn:aws:ecs:us-east-1:111111111111:task-definition/bilge-pump"
    }
  }
  mock_resource "aws_kms_key" {
    defaults = { arn = "arn:aws:kms:us-east-1:111111111111:key/00000000-0000-0000-0000-000000000000" }
  }
  mock_resource "aws_sns_topic" {
    defaults = { arn = "arn:aws:sns:us-east-1:111111111111:bilge-pump-alerts" }
  }
  mock_resource "aws_lb" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:111111111111:loadbalancer/app/bilge-pump/0000000000000000" }
  }
  mock_resource "aws_lb_target_group" {
    defaults = { arn = "arn:aws:elasticloadbalancing:us-east-1:111111111111:targetgroup/bilge-pump/0000000000000000" }
  }
  mock_resource "aws_secretsmanager_secret" {
    defaults = { arn = "arn:aws:secretsmanager:us-east-1:111111111111:secret:bilge-pump/database-url-AbCdEf" }
  }
  mock_resource "aws_efs_file_system" {
    defaults = { id = "fs-0123456789abcdef0", arn = "arn:aws:elasticfilesystem:us-east-1:111111111111:file-system/fs-0123456789abcdef0" }
  }
  mock_resource "aws_efs_access_point" {
    defaults = { id = "fsap-0123456789abcdef0", arn = "arn:aws:elasticfilesystem:us-east-1:111111111111:access-point/fsap-0123456789abcdef0" }
  }
}

mock_provider "random" {}

variables {
  vpc_id              = "vpc-0123456789abcdef0"
  private_subnet_ids  = ["subnet-aaaa", "subnet-bbbb"]
  backup_bucket_name  = "example-backups"
  recovery_recipients = ["age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"]
  sources = [
    { name = "github", type = "github", github = { auth = { method = "token", token = "env:GITHUB_TOKEN" }, organizations = ["example-org"] } },
    { name = "ado", type = "azuredevops", azuredevops = { auth = { method = "pat", token = "env:ADO_PAT" }, organizations = ["contoso"] } },
  ]
}

run "scheduled" {
  command = apply

  variables {
    mode          = "scheduled"
    schedule      = "30 1 * * MON-FRI"
    copies        = [{ name = "west", bucket = "example-backups-west", region = "us-west-2" }]
    notifications = [{ name = "slack", type = "slack", slack = { webhookUrl = "env:SLACK_WEBHOOK_URL" } }]
    extra_schedules = {
      monthly-full = { schedule = "0 3 1 * *", command = ["backup", "--full"] }
    }
  }

  assert {
    condition     = length(aws_ecs_service.this) == 0 && length(aws_lb.this) == 0 && length(aws_db_instance.this) == 0
    error_message = "Nothing must run between scheduled tasks."
  }
  assert {
    condition     = aws_scheduler_schedule.job["backup"].schedule_expression == "cron(30 1 ? * MON-FRI *)"
    error_message = "Wrong expression for days of the week."
  }
  assert {
    condition     = aws_scheduler_schedule.job["monthly-full"].schedule_expression == "cron(0 3 1 * ? *)"
    error_message = "Wrong expression for days of the month."
  }
  assert {
    condition     = length(yamldecode(output.bilge_pump_config_yaml).destinations) == 2
    error_message = "The copy is missing."
  }
  assert {
    condition     = alltrue([for d in yamldecode(output.bilge_pump_config_yaml).destinations : d.immutability.mode == "governance" && d.immutability.period == "30d"])
    error_message = "Backups must be locked for 30 days by default."
  }
  assert {
    condition     = yamldecode(output.bilge_pump_config_yaml).policies[0].notifications == ["aws-alerts", "slack"]
    error_message = "The policy must use all notifiers."
  }
}

run "sharded" {
  command = apply

  variables {
    mode   = "scheduled"
    shards = 3
  }

  assert {
    condition     = length(aws_scheduler_schedule.job) == 5 # 3 shards, verify and drill
    error_message = "Every shard needs a schedule."
  }
  assert {
    condition     = jsondecode(aws_scheduler_schedule.job["backup-2"].target[0].input).containerOverrides[0].command == ["backup", "--policy", "nightly", "--shard", "2/3"]
    error_message = "Wrong command for a shard."
  }
  assert {
    condition     = length(aws_cloudwatch_metric_alarm.missed_backup) == 3 && strcontains(aws_cloudwatch_log_metric_filter.backups["2"].pattern, "$.shard = \"2/3\"")
    error_message = "Every shard needs its own alarm for missed backups."
  }
}

run "console_with_sources" {
  command = apply

  variables {
    certificate_arn   = "arn:aws:acm:us-east-1:111111111111:certificate/00000000-0000-0000-0000-000000000000"
    public_subnet_ids = ["subnet-cccc", "subnet-dddd"]
    immutability_mode = "none"
  }

  assert {
    condition     = length(aws_ecs_service.this) == 1 && length(aws_scheduler_schedule.job) == 0
    error_message = "The server runs the schedule itself."
  }
  assert {
    condition     = yamldecode(output.bilge_pump_config_yaml).server.configMode == "file" && yamldecode(output.bilge_pump_config_yaml).policies[0].schedule.cron == "0 2 * * *"
    error_message = "The server needs the policy schedule."
  }
  assert {
    condition     = !strcontains(aws_db_instance.this[0].db_name, "-") && !strcontains(aws_db_instance.this[0].username, "-")
    error_message = "RDS for PostgreSQL doesn't accept hyphens in these names."
  }
}

run "console_without_sources" {
  command = apply

  variables {
    sources           = []
    certificate_arn   = "arn:aws:acm:us-east-1:111111111111:certificate/00000000-0000-0000-0000-000000000000"
    public_subnet_ids = ["subnet-cccc", "subnet-dddd"]
  }

  assert {
    condition     = yamldecode(output.bilge_pump_config_yaml).server.configMode == "database" && length(aws_kms_key.backup) == 0 && length(aws_sns_topic.alerts) == 0
    error_message = "Sources configured in the console need no resources for a generated policy."
  }
}

run "console_needs_a_certificate" {
  command         = plan
  expect_failures = [aws_lb.this]
}

run "numbered_weekdays" {
  command = plan
  variables {
    mode     = "scheduled"
    schedule = "0 2 * * 1"
  }
  expect_failures = [var.schedule]
}
