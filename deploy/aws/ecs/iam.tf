data "aws_iam_policy_document" "ecs_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ecs-tasks.amazonaws.com"]
    }
    condition {
      test     = "ArnLike"
      variable = "aws:SourceArn"
      values   = ["arn:${data.aws_partition.current.partition}:ecs:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:*"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

# --- Execution role: pull image, write logs, inject secrets -----------------

resource "aws_iam_role" "execution" {
  name               = "${var.name}-execution"
  assume_role_policy = data.aws_iam_policy_document.ecs_assume.json
  tags               = local.tags
}

resource "aws_iam_role_policy_attachment" "execution_managed" {
  role       = aws_iam_role.execution.name
  policy_arn = "arn:${data.aws_partition.current.partition}:iam::aws:policy/service-role/AmazonECSTaskExecutionRolePolicy"
}

locals {
  # Strip ":json-key:version-stage:version-id" suffixes from secret references.
  injected_secret_arns = distinct([for v in values(local.secrets) : join(":", slice(split(":", v), 0, min(length(split(":", v)), 7)))])
  injected_sm_arns     = [for a in local.injected_secret_arns : a if strcontains(a, ":secretsmanager:")]
  injected_ssm_arns    = [for a in local.injected_secret_arns : a if strcontains(a, ":ssm:")]
}

data "aws_iam_policy_document" "execution" {
  dynamic "statement" {
    for_each = length(local.injected_sm_arns) > 0 ? [1] : []
    content {
      sid       = "InjectSecrets"
      actions   = ["secretsmanager:GetSecretValue"]
      resources = [for a in local.injected_sm_arns : "${a}*"]
    }
  }
  dynamic "statement" {
    for_each = length(local.injected_ssm_arns) > 0 ? [1] : []
    content {
      sid       = "InjectParameters"
      actions   = ["ssm:GetParameters"]
      resources = local.injected_ssm_arns
    }
  }
  dynamic "statement" {
    for_each = length(var.kms_key_arns) > 0 ? [1] : []
    content {
      sid       = "DecryptInjectedSecrets"
      actions   = ["kms:Decrypt"]
      resources = var.kms_key_arns
    }
  }
  # Always valid placeholder statement so the document is never empty.
  statement {
    sid       = "DescribeLogGroup"
    actions   = ["logs:DescribeLogGroups"]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "execution" {
  name   = "${var.name}-execution"
  role   = aws_iam_role.execution.id
  policy = data.aws_iam_policy_document.execution.json
}

# --- Task role: what bilge-pump itself can do ------------------------------------

resource "aws_iam_role" "task" {
  name               = "${var.name}-task"
  assume_role_policy = data.aws_iam_policy_document.ecs_assume.json
  tags               = local.tags
}

data "aws_iam_policy_document" "task" {
  statement {
    sid = "BackupBucket"
    actions = [
      "s3:ListBucket",
      "s3:ListBucketVersions",
      "s3:GetBucketLocation",
      "s3:GetBucketVersioning",
      "s3:GetBucketObjectLockConfiguration",
      "s3:ListBucketMultipartUploads",
    ]
    resources = local.bucket_arns
  }

  statement {
    sid = "BackupObjects"
    actions = [
      "s3:GetObject",
      "s3:GetObjectVersion",
      "s3:PutObject",
      "s3:DeleteObject",
      "s3:GetObjectRetention",
      "s3:PutObjectRetention",
      "s3:GetObjectLegalHold",
      "s3:PutObjectLegalHold",
      "s3:AbortMultipartUpload",
      "s3:ListMultipartUploadParts",
    ]
    # Deliberately NOT granted: s3:BypassGovernanceRetention,
    # s3:DeleteObjectVersion, s3:PutBucketObjectLockConfiguration.
    resources = [for a in local.bucket_arns : "${a}/*"]
  }

  dynamic "statement" {
    for_each = length(var.kms_key_arns) > 0 ? [1] : []
    content {
      sid       = "KeyringAndSSE"
      actions   = ["kms:Encrypt", "kms:Decrypt", "kms:GenerateDataKey", "kms:DescribeKey"]
      resources = var.kms_key_arns
    }
  }

  dynamic "statement" {
    for_each = local.managed ? [1] : []
    content {
      sid       = "BackupKeyring"
      actions   = ["kms:Encrypt", "kms:Decrypt", "kms:GenerateDataKey", "kms:DescribeKey"]
      resources = [local.encryption_key_arn]
    }
  }

  dynamic "statement" {
    for_each = length(local.copy_key_arns) > 0 ? [1] : []
    content {
      sid       = "CopyBucketSSE"
      actions   = ["kms:Decrypt", "kms:GenerateDataKey"]
      resources = local.copy_key_arns
    }
  }

  dynamic "statement" {
    for_each = local.create_alerts ? [1] : []
    content {
      sid       = "PublishAlerts"
      actions   = ["sns:Publish"]
      resources = [aws_sns_topic.alerts[0].arn]
    }
  }

  dynamic "statement" {
    for_each = length(var.runtime_secret_arns) > 0 ? [1] : []
    content {
      sid       = "RuntimeSecrets"
      actions   = ["secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"]
      resources = var.runtime_secret_arns
    }
  }

  dynamic "statement" {
    for_each = length(var.runtime_ssm_parameter_arns) > 0 ? [1] : []
    content {
      sid       = "RuntimeParameters"
      actions   = ["ssm:GetParameter"]
      resources = var.runtime_ssm_parameter_arns
    }
  }

  dynamic "statement" {
    for_each = var.cache_storage == "efs" ? [1] : []
    content {
      sid       = "CacheFileSystem"
      actions   = ["elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite"]
      resources = [aws_efs_file_system.cache[0].arn]
      condition {
        test     = "StringEquals"
        variable = "elasticfilesystem:AccessPointArn"
        values   = [aws_efs_access_point.cache[0].arn]
      }
    }
  }

  dynamic "statement" {
    for_each = var.enable_execute_command ? [1] : []
    content {
      sid = "ECSExec"
      actions = [
        "ssmmessages:CreateControlChannel",
        "ssmmessages:CreateDataChannel",
        "ssmmessages:OpenControlChannel",
        "ssmmessages:OpenDataChannel",
      ]
      resources = ["*"]
    }
  }
}

resource "aws_iam_role_policy" "task" {
  name   = "${var.name}-task"
  role   = aws_iam_role.task.id
  policy = data.aws_iam_policy_document.task.json
}
