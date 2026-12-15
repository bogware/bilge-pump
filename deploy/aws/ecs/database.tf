resource "aws_security_group" "db" {
  count       = local.create_rds ? 1 : 0
  name        = "${var.name}-db"
  description = "bilge-pump PostgreSQL"
  vpc_id      = var.vpc_id
  tags        = local.tags
}

resource "aws_vpc_security_group_ingress_rule" "db_from_task" {
  count                        = local.create_rds ? 1 : 0
  security_group_id            = aws_security_group.db[0].id
  description                  = "PostgreSQL from bilge-pump tasks"
  referenced_security_group_id = aws_security_group.task.id
  from_port                    = 5432
  to_port                      = 5432
  ip_protocol                  = "tcp"
}

resource "aws_db_subnet_group" "this" {
  count      = local.create_rds ? 1 : 0
  name       = var.name
  subnet_ids = var.private_subnet_ids
  tags       = local.tags
}

resource "aws_db_parameter_group" "this" {
  count  = local.create_rds ? 1 : 0
  name   = "${var.name}-pg${var.db_engine_version}"
  family = "postgres${var.db_engine_version}"

  parameter {
    name  = "rds.force_ssl"
    value = "1"
    # What RDS reports; with "immediate" every plan shows a change.
    apply_method = "pending-reboot"
  }

  tags = local.tags
}

# The snapshot outlives the database. A fixed name would be taken when a
# deployment with the same name is created and deleted again.
resource "random_id" "final_snapshot" {
  count       = local.create_rds ? 1 : 0
  byte_length = 4
}

resource "random_password" "db" {
  count   = local.create_rds ? 1 : 0
  length  = 40
  special = false
}

resource "aws_db_instance" "this" {
  count                               = local.create_rds ? 1 : 0
  identifier                          = var.name
  engine                              = "postgres"
  engine_version                      = var.db_engine_version
  instance_class                      = var.db_instance_class
  allocated_storage                   = var.db_allocated_storage
  max_allocated_storage               = var.db_allocated_storage * 5
  storage_type                        = "gp3"
  storage_encrypted                   = true
  db_name                             = "bilge_pump"
  username                            = "bilge_pump"
  password                            = random_password.db[0].result
  db_subnet_group_name                = aws_db_subnet_group.this[0].name
  parameter_group_name                = aws_db_parameter_group.this[0].name
  vpc_security_group_ids              = [aws_security_group.db[0].id]
  multi_az                            = var.db_multi_az
  publicly_accessible                 = false
  backup_retention_period             = var.db_backup_retention_days
  deletion_protection                 = var.db_deletion_protection
  skip_final_snapshot                 = false
  final_snapshot_identifier           = "${var.name}-final-${random_id.final_snapshot[0].hex}"
  copy_tags_to_snapshot               = true
  auto_minor_version_upgrade          = true
  iam_database_authentication_enabled = false
  performance_insights_enabled        = true
  enabled_cloudwatch_logs_exports     = ["postgresql"]
  tags                                = local.tags
}

resource "aws_secretsmanager_secret" "database_url" {
  count                   = local.create_rds ? 1 : 0
  name_prefix             = "${var.name}/database-url-"
  description             = "bilge-pump server PostgreSQL DSN"
  recovery_window_in_days = 7
  tags                    = local.tags
}

resource "aws_secretsmanager_secret_version" "database_url" {
  count     = local.create_rds ? 1 : 0
  secret_id = aws_secretsmanager_secret.database_url[0].id
  secret_string = format(
    "postgres://%s:%s@%s:%d/%s?sslmode=require",
    aws_db_instance.this[0].username,
    random_password.db[0].result,
    aws_db_instance.this[0].address,
    aws_db_instance.this[0].port,
    aws_db_instance.this[0].db_name,
  )
}
