data "aws_region" "current" {}
data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}

locals {
  tags = merge({ "app.kubernetes.io/name" = "bilge-pump", "managed-by" = "terraform" }, var.tags)

  console   = var.mode == "console"
  scheduled = var.mode == "scheduled"

  create_rds    = var.create_rds && local.console
  use_postgres  = local.console && (var.create_rds || var.external_database_url_secret_arn != "")
  db_secret_arn = local.create_rds ? aws_secretsmanager_secret.database_url[0].arn : var.external_database_url_secret_arn

  bucket_arns = [for b in concat([var.backup_bucket_name], var.copies[*].bucket) : "arn:${data.aws_partition.current.partition}:s3:::${b}"]

  environment = merge({
    BILGE_PUMP_CACHE_DIR   = "/data"
    TMPDIR                 = "/tmp"
    AWS_REGION             = data.aws_region.current.region
    BILGE_PUMP_CONFIG_YAML = local.config_yaml
  }, var.environment)

  secrets = merge(
    local.use_postgres ? { BILGE_PUMP_DATABASE_URL = local.db_secret_arn } : {},
    var.secrets,
  )

  # Shared by the server and the scheduled tasks.
  container = {
    name                   = "bilge-pump"
    image                  = var.image
    essential              = true
    user                   = "65532:65532"
    environment            = [for k, v in local.environment : { name = k, value = v }]
    secrets                = [for k, v in local.secrets : { name = k, valueFrom = v }]
    readonlyRootFilesystem = true
    linuxParameters = {
      initProcessEnabled = true
      # Without the empty list, every plan replaces the task definition.
      capabilities = { add = [], drop = ["ALL"] }
    }
    mountPoints = [
      { sourceVolume = "data", containerPath = "/data", readOnly = false },
      { sourceVolume = "tmp", containerPath = "/tmp", readOnly = false },
    ]
    stopTimeout = 120
    logConfiguration = {
      logDriver = "awslogs"
      options = {
        awslogs-group         = aws_cloudwatch_log_group.this.name
        awslogs-region        = data.aws_region.current.region
        awslogs-stream-prefix = "bilge-pump"
      }
    }
  }
}

resource "aws_cloudwatch_log_group" "this" {
  name              = "/ecs/${var.name}"
  retention_in_days = var.log_retention_days
  kms_key_id        = var.logs_kms_key_arn
  tags              = local.tags
}

resource "aws_ecs_cluster" "this" {
  name = var.name

  setting {
    name  = "containerInsights"
    value = "enhanced"
  }

  tags = local.tags
}

resource "aws_ecs_task_definition" "this" {
  count                    = local.console ? 1 : 0
  family                   = var.name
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

  dynamic "volume" {
    for_each = var.cache_storage == "efs" ? [1] : []
    content {
      name = "data"
      efs_volume_configuration {
        file_system_id     = aws_efs_file_system.cache[0].id
        transit_encryption = "ENABLED"
        authorization_config {
          access_point_id = aws_efs_access_point.cache[0].id
          iam             = "ENABLED"
        }
      }
    }
  }

  dynamic "volume" {
    for_each = var.cache_storage == "ephemeral" ? [1] : []
    content {
      name = "data"
    }
  }

  volume {
    name = "tmp"
  }

  container_definitions = jsonencode([merge(local.container, {
    # The image is CLI-first; write the bootstrap config from the
    # environment, then exec the server.
    entryPoint = ["/bin/sh", "-c"]
    command    = ["printf '%s' \"$BILGE_PUMP_CONFIG_YAML\" > /tmp/bilge-pump.yaml && exec bilge-pump server --config /tmp/bilge-pump.yaml"]
    portMappings = [{
      containerPort = 8080
      protocol      = "tcp"
      name          = "http"
    }]
    healthCheck = {
      command     = ["CMD-SHELL", "wget -q -O /dev/null http://127.0.0.1:8080/healthz || exit 1"]
      interval    = 30
      timeout     = 5
      retries     = 3
      startPeriod = 60
    }
  })])

  tags = local.tags

  lifecycle {
    precondition {
      condition     = var.desired_count <= 1 || local.use_postgres
      error_message = "desired_count > 1 requires PostgreSQL (create_rds = true or external_database_url_secret_arn)."
    }
  }
}

resource "aws_ecs_service" "this" {
  count                  = local.console ? 1 : 0
  name                   = var.name
  cluster                = aws_ecs_cluster.this.id
  task_definition        = aws_ecs_task_definition.this[0].arn
  desired_count          = var.desired_count
  launch_type            = "FARGATE"
  platform_version       = "LATEST"
  enable_execute_command = var.enable_execute_command
  propagate_tags         = "SERVICE"

  # With SQLite / a single cache writer, never run two tasks at once.
  deployment_minimum_healthy_percent = local.use_postgres ? 100 : 0
  deployment_maximum_percent         = local.use_postgres ? 200 : 100

  deployment_circuit_breaker {
    enable   = true
    rollback = true
  }

  network_configuration {
    subnets          = var.private_subnet_ids
    security_groups  = [aws_security_group.task.id]
    assign_public_ip = var.assign_public_ip
  }

  load_balancer {
    target_group_arn = aws_lb_target_group.this[0].arn
    container_name   = "bilge-pump"
    container_port   = 8080
  }

  health_check_grace_period_seconds = 120

  # The task definition only refers to the secret, not to its value. Without
  # this, the first tasks fail until the database exists.
  depends_on = [aws_lb_listener.https, aws_secretsmanager_secret_version.database_url]
  tags       = local.tags
}
