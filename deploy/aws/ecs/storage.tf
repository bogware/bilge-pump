# --- EFS cache --------------------------------------------------------------

resource "aws_efs_file_system" "cache" {
  count            = var.cache_storage == "efs" ? 1 : 0
  creation_token   = "${var.name}-cache"
  encrypted        = true
  throughput_mode  = var.efs_throughput_mode
  performance_mode = "generalPurpose"

  lifecycle_policy {
    transition_to_ia = "AFTER_30_DAYS"
  }

  tags = merge(local.tags, { Name = "${var.name}-cache" })
}

resource "aws_efs_access_point" "cache" {
  count          = var.cache_storage == "efs" ? 1 : 0
  file_system_id = aws_efs_file_system.cache[0].id

  posix_user {
    uid = 65532
    gid = 65532
  }

  root_directory {
    path = "/bilge-pump"
    creation_info {
      owner_uid   = 65532
      owner_gid   = 65532
      permissions = "0750"
    }
  }

  tags = local.tags
}

resource "aws_security_group" "efs" {
  count       = var.cache_storage == "efs" ? 1 : 0
  name        = "${var.name}-efs"
  description = "bilge-pump cache file system"
  vpc_id      = var.vpc_id
  tags        = local.tags
}

resource "aws_vpc_security_group_ingress_rule" "efs_from_task" {
  count                        = var.cache_storage == "efs" ? 1 : 0
  security_group_id            = aws_security_group.efs[0].id
  description                  = "NFS from bilge-pump tasks"
  referenced_security_group_id = aws_security_group.task.id
  from_port                    = 2049
  to_port                      = 2049
  ip_protocol                  = "tcp"
}

resource "aws_efs_mount_target" "cache" {
  for_each        = var.cache_storage == "efs" ? toset(var.private_subnet_ids) : toset([])
  file_system_id  = aws_efs_file_system.cache[0].id
  subnet_id       = each.value
  security_groups = [aws_security_group.efs[0].id]
}

data "aws_iam_policy_document" "efs" {
  count = var.cache_storage == "efs" ? 1 : 0

  statement {
    sid     = "DenyInsecureTransport"
    effect  = "Deny"
    actions = ["*"]
    principals {
      type        = "AWS"
      identifiers = ["*"]
    }
    resources = [aws_efs_file_system.cache[0].arn]
    condition {
      test     = "Bool"
      variable = "aws:SecureTransport"
      values   = ["false"]
    }
  }

  statement {
    sid     = "AllowTaskRole"
    actions = ["elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite"]
    principals {
      type        = "AWS"
      identifiers = [aws_iam_role.task.arn]
    }
    resources = [aws_efs_file_system.cache[0].arn]
  }
}

resource "aws_efs_file_system_policy" "cache" {
  count          = var.cache_storage == "efs" ? 1 : 0
  file_system_id = aws_efs_file_system.cache[0].id
  policy         = data.aws_iam_policy_document.efs[0].json
}

# --- Backup bucket ----------------------------------------------------------

resource "aws_s3_bucket" "backup" {
  count               = var.create_backup_bucket ? 1 : 0
  bucket              = var.backup_bucket_name
  object_lock_enabled = var.object_lock_enabled
  tags                = local.tags

  lifecycle {
    prevent_destroy = false # set to true in production stacks
  }
}

resource "aws_s3_bucket_public_access_block" "backup" {
  count                   = var.create_backup_bucket ? 1 : 0
  bucket                  = aws_s3_bucket.backup[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "backup" {
  count  = var.create_backup_bucket ? 1 : 0
  bucket = aws_s3_bucket.backup[0].id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_versioning" "backup" {
  count  = var.create_backup_bucket ? 1 : 0
  bucket = aws_s3_bucket.backup[0].id
  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "backup" {
  count  = var.create_backup_bucket ? 1 : 0
  bucket = aws_s3_bucket.backup[0].id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm     = var.backup_bucket_kms_key_arn != "" ? "aws:kms" : "AES256"
      kms_master_key_id = var.backup_bucket_kms_key_arn != "" ? var.backup_bucket_kms_key_arn : null
    }
    bucket_key_enabled = var.backup_bucket_kms_key_arn != ""
  }
}

resource "aws_s3_bucket_object_lock_configuration" "backup" {
  count  = var.create_backup_bucket && var.object_lock_enabled && var.object_lock_default_mode != "" ? 1 : 0
  bucket = aws_s3_bucket.backup[0].id
  rule {
    default_retention {
      mode = var.object_lock_default_mode
      days = var.object_lock_default_days
    }
  }
  depends_on = [aws_s3_bucket_versioning.backup]
}

resource "aws_s3_bucket_lifecycle_configuration" "backup" {
  count  = var.create_backup_bucket ? 1 : 0
  bucket = aws_s3_bucket.backup[0].id

  rule {
    id     = "abort-incomplete-multipart"
    status = "Enabled"
    filter {}
    abort_incomplete_multipart_upload {
      days_after_initiation = 7
    }
  }

  dynamic "rule" {
    for_each = var.noncurrent_version_expiration_days > 0 ? [1] : []
    content {
      id     = "expire-noncurrent-versions"
      status = "Enabled"
      filter {}
      noncurrent_version_expiration {
        noncurrent_days = var.noncurrent_version_expiration_days
      }
    }
  }

  depends_on = [aws_s3_bucket_versioning.backup]
}

data "aws_iam_policy_document" "backup_bucket" {
  count = var.create_backup_bucket ? 1 : 0

  statement {
    sid     = "DenyInsecureTransport"
    effect  = "Deny"
    actions = ["s3:*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    resources = [aws_s3_bucket.backup[0].arn, "${aws_s3_bucket.backup[0].arn}/*"]
    condition {
      test     = "Bool"
      variable = "aws:SecureTransport"
      values   = ["false"]
    }
  }

  statement {
    sid     = "DenyOldTLS"
    effect  = "Deny"
    actions = ["s3:*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    resources = [aws_s3_bucket.backup[0].arn, "${aws_s3_bucket.backup[0].arn}/*"]
    condition {
      test     = "NumericLessThan"
      variable = "s3:TlsVersion"
      values   = ["1.2"]
    }
  }
}

resource "aws_s3_bucket_policy" "backup" {
  count      = var.create_backup_bucket ? 1 : 0
  bucket     = aws_s3_bucket.backup[0].id
  policy     = data.aws_iam_policy_document.backup_bucket[0].json
  depends_on = [aws_s3_bucket_public_access_block.backup]
}
