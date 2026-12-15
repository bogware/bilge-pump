locals {
  create_alerts    = var.create_alerts != null ? var.create_alerts : (local.scheduled || local.managed)
  metric_namespace = "BilgePump/${var.name}"
}

resource "aws_sns_topic" "alerts" {
  count = local.create_alerts ? 1 : 0
  name  = "${var.name}-alerts"
  tags  = local.tags
}

data "aws_iam_policy_document" "alerts" {
  count = local.create_alerts ? 1 : 0

  # EventBridge doesn't support conditions in topic policies.
  statement {
    sid       = "EventBridge"
    actions   = ["sns:Publish"]
    resources = [aws_sns_topic.alerts[0].arn]
    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
  }

  statement {
    sid       = "CloudWatchAlarms"
    actions   = ["sns:Publish"]
    resources = [aws_sns_topic.alerts[0].arn]
    principals {
      type        = "Service"
      identifiers = ["cloudwatch.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

resource "aws_sns_topic_policy" "alerts" {
  count  = local.create_alerts ? 1 : 0
  arn    = aws_sns_topic.alerts[0].arn
  policy = data.aws_iam_policy_document.alerts[0].json
}

resource "aws_sns_topic_subscription" "email" {
  for_each  = local.create_alerts ? toset(var.alert_emails) : toset([])
  topic_arn = aws_sns_topic.alerts[0].arn
  protocol  = "email"
  endpoint  = each.value
}

# --- No backup finished -----------------------------------------------------

locals {
  # One alarm per shard: the others finishing must not hide one that doesn't.
  backup_alarms = { for s in(local.create_alerts ? local.shards : []) : (s == "" ? "all" : split("/", s)[0]) => s }
}

resource "aws_cloudwatch_log_metric_filter" "backups" {
  for_each       = local.backup_alarms
  name           = "${var.name}-backups-finished${each.value == "" ? "" : "-${each.key}"}"
  log_group_name = aws_cloudwatch_log_group.this.name
  pattern        = "{ ($.msg = \"job finished\") && ($.type = \"backup\") && (($.status = \"success\") || ($.status = \"partial\"))${each.value == "" ? "" : " && ($.shard = \"${each.value}\")"} }"

  metric_transformation {
    namespace = local.metric_namespace
    name      = "BackupsFinished${each.value == "" ? "" : "-${each.key}"}"
    value     = "1"
  }
}

# Whatever the reason (a disabled schedule, missing permissions, a run that
# hangs), it shows as hours without a finished backup. A new stack is in this
# state until its first backup.
resource "aws_cloudwatch_metric_alarm" "missed_backup" {
  for_each            = local.backup_alarms
  alarm_name          = "${var.name}-missed-backup${each.value == "" ? "" : "-${each.key}"}"
  alarm_description   = "No bilge-pump backup${each.value == "" ? "" : " of shard ${each.value}"} finished in the last ${var.missed_backup_hours} hours. See the log group ${aws_cloudwatch_log_group.this.name}."
  namespace           = local.metric_namespace
  metric_name         = aws_cloudwatch_log_metric_filter.backups[each.key].metric_transformation[0].name
  statistic           = "Sum"
  period              = 3600
  evaluation_periods  = var.missed_backup_hours
  datapoints_to_alarm = var.missed_backup_hours
  comparison_operator = "LessThanThreshold"
  threshold           = 1
  treat_missing_data  = "breaching"
  alarm_actions       = [aws_sns_topic.alerts[0].arn]
  ok_actions          = [aws_sns_topic.alerts[0].arn]
  tags                = local.tags
}

# --- A scheduled task failed ------------------------------------------------
# bilge-pump reports failed backups itself. This also covers tasks that never
# got that far: an image that can't be pulled, a missing secret, no memory.

resource "aws_cloudwatch_event_rule" "task_failed" {
  count       = local.create_alerts && local.scheduled ? 1 : 0
  name        = "${var.name}-task-failed"
  description = "A scheduled bilge-pump task failed or could not start"
  event_pattern = jsonencode({
    source      = ["aws.ecs"]
    detail-type = ["ECS Task State Change"]
    detail = {
      clusterArn = [aws_ecs_cluster.this.arn]
      group      = ["family:${aws_ecs_task_definition.job[0].family}"]
      lastStatus = ["STOPPED"]
      "$or" = [
        # 3 = some repositories failed; bilge-pump has reported them.
        # 4 = skipped, the previous run is still going.
        { containers = { exitCode = [{ anything-but = [0, 3, 4] }] } },
        { stopCode = ["TaskFailedToStart"] },
      ]
    }
  })
  tags = local.tags
}

resource "aws_cloudwatch_event_target" "task_failed" {
  count = length(aws_cloudwatch_event_rule.task_failed)
  rule  = aws_cloudwatch_event_rule.task_failed[0].name
  arn   = aws_sns_topic.alerts[0].arn

  input_transformer {
    input_paths = {
      task   = "$.detail.taskArn"
      reason = "$.detail.stoppedReason"
      time   = "$.time"
    }
    input_template = "\"A bilge-pump task failed at <time>: <reason>. Task: <task>. Log group: ${aws_cloudwatch_log_group.this.name}\""
  }
}
