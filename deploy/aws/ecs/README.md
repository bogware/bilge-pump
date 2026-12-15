# bilge-pump on AWS ECS Fargate (Terraform module)

This module runs bilge-pump on Fargate in one of two modes:

| `mode` | What runs | Use it when |
|--------|-----------|-------------|
| `"console"` (default) | `bilge-pump server` (web console, API, scheduler and job workers) as a service behind an Application Load Balancer | People browse snapshots, start restores and read reports in the browser |
| `"scheduled"` | Nothing between runs. EventBridge Scheduler starts one task for each backup, verification and restore drill | You want the smallest footprint and manage everything in Terraform |

## Scheduled backups

```hcl
module "bilge-pump" {
  source = "github.com/bogware/bilge-pump//deploy/aws/ecs?ref=v0.6.0"

  mode               = "scheduled"
  vpc_id             = "vpc-0123456789abcdef0"
  private_subnet_ids = ["subnet-aaaa", "subnet-bbbb"]

  sources = [
    {
      name = "github"
      type = "github"
      github = {
        auth          = { method = "app", appId = 123456, privateKey = "env:GITHUB_APP_KEY" }
        organizations = ["example-org", "example-labs"]
      }
    },
    {
      name = "azure-devops"
      type = "azuredevops"
      azuredevops = {
        auth          = { method = "pat", token = "env:ADO_PAT" }
        organizations = ["contoso", "fabrikam"]
      }
    },
  ]
  secrets = {
    GITHUB_APP_KEY = "arn:aws:secretsmanager:us-east-1:111111111111:secret:bilge-pump/github-app-AbCdEf"
    ADO_PAT        = "arn:aws:secretsmanager:us-east-1:111111111111:secret:bilge-pump/ado-pat-AbCdEf"
  }

  schedule            = "0 2 * * *"
  schedule_timezone   = "America/Chicago"
  backup_bucket_name  = "example-bilge-pump-backups"
  recovery_recipients = ["age1..."]
  alert_emails        = ["scm-admins@example.com"]
}
```

[examples/scheduled](examples/scheduled/main.tf) is a complete stack with a
second copy in another region.

`sources` uses the format of the
[configuration file](../../../docs/reference/configuration.md), so every
authentication method and scope filter works. It also works with
`mode = "console"`; the console is then read-only for configuration.

### Protection of the backups

- `immutability_mode`: `governance` (default), `compliance` or `none`, for
  `immutability_days` (30).
- `copies`: more buckets that get their own copy of every backup. Create them
  with the [bucket module](../bucket), in another region or account. For
  another account, pass it this module's `task_role_arn` output as
  `writer_role_arns`.
- `recovery_recipients`: [age](https://age-encryption.org) public keys that
  can open the backups without AWS KMS. Without one, losing the KMS key means
  losing every copy.

### Thousands of repositories

`shards = 4` splits each backup across four tasks that start at the same time.
Every repository belongs to one of them. The tasks share the API rate limits of
the credentials. A GitHub App has a separate limit for every organization it is
installed in, which helps more than many shards.

### Alerts

The module creates an SNS topic and subscribes `alert_emails`. It receives:

- bilge-pump's own notifications: failed backups and drills, and suspicious
  changes in the sources;
- an alarm when no backup finished for `missed_backup_hours` (30). A new stack
  raises it until the first backup is done. With `shards`, each has its own;
- a message when a scheduled task fails or can't start.

Add Slack, Teams, webhooks or PagerDuty with `notifications`.

### Running something by hand

Override the command of the task definition with the arguments of bilge-pump:

```sh
aws ecs run-task --cluster bilge-pump --launch-type FARGATE \
  --task-definition bilge-pump-job \
  --network-configuration 'awsvpcConfiguration={subnets=[subnet-aaaa],securityGroups=[sg-aaaa]}' \
  --overrides '{"containerOverrides":[{"name":"bilge-pump","command":["backup","--full"]}]}'
```

## What it creates

The service, load balancer and database exist only with `mode = "console"`.

| Resource | Purpose |
|----------|---------|
| ECS cluster, task definition and service | Runs `bilge-pump server` as a non-root task with a read-only root filesystem |
| Application Load Balancer | HTTPS (TLS 1.2+/1.3 policy), HTTP→HTTPS redirect, `/healthz` health checks, 300 s idle timeout for live logs |
| Security groups | ALB → task:8080 only; task → RDS:5432 and EFS:2049 only |
| EFS file system and access point | *(optional)* Persistent cache for git mirrors and metadata. Encrypted, TLS-only, uid 65532 |
| RDS PostgreSQL | *(optional)* Server state. Encrypted, `rds.force_ssl`, Multi-AZ, deletion protection |
| Secrets Manager secret | PostgreSQL DSN, injected as `BILGE_PUMP_DATABASE_URL` |
| S3 backup bucket | *(optional)* Versioning, Object Lock, public access block, TLS-only policy, lifecycle rules |
| IAM roles | Execution role (logs, secret injection) and a least-privilege task role (see below) |
| CloudWatch log group | JSON logs, 365-day retention by default |
| EventBridge schedules | *(scheduled mode)* One per backup, verification and drill |
| SNS topic and alarms | *(scheduled mode or with `sources`)* See [Alerts](#alerts) |
| KMS key | *(with `sources`, unless you pass one)* Protects the backup encryption keys |

## Console

```hcl
module "bilge-pump" {
  source = "github.com/bogware/bilge-pump//deploy/aws/ecs?ref=v0.6.0"

  name               = "bilge-pump"
  vpc_id             = "vpc-0123456789abcdef0"
  private_subnet_ids = ["subnet-aaaa", "subnet-bbbb"]
  public_subnet_ids  = ["subnet-cccc", "subnet-dddd"]

  internal_load_balancer = true
  allowed_ingress_cidrs  = ["10.0.0.0/8"]
  certificate_arn        = "arn:aws:acm:us-east-1:111111111111:certificate/00000000-0000-0000-0000-000000000000"
  public_url             = "https://bilge-pump.example.com"

  image = "ghcr.io/bogware/bilge-pump:0.6.0"

  backup_bucket_name = "example-bilge-pump-backups"
  kms_key_arns       = ["arn:aws:kms:us-east-1:111111111111:key/00000000-0000-0000-0000-000000000000"]

  # Secrets injected as environment variables (referenced as env:NAME in config).
  secrets = {
    BILGE_PUMP_ADMIN_PASSWORD = "arn:aws:secretsmanager:us-east-1:111111111111:secret:bilge-pump/admin-AbCdEf"
    GITHUB_APP_KEY       = "arn:aws:secretsmanager:us-east-1:111111111111:secret:bilge-pump/github-app-AbCdEf"
  }

  # Secrets the application reads at runtime with aws-sm: references.
  runtime_secret_arns = [
    "arn:aws:secretsmanager:us-east-1:111111111111:secret:bilge-pump/ado-pat-AbCdEf",
  ]
}
```

Describe what to back up with `sources`, or pass a complete configuration as
`bilge_pump_config_yaml`. If you leave both empty, a minimal database-mode configuration is generated, and you configure
sources, destinations and policies in the web console. The configuration must
only contain secret *references*.

The ECS task reads its AWS credentials from the task role. Configure S3
destinations without access keys, and use `aws-kms` key wrappers with the key
ARNs you list in `kms_key_arns`.

## Task role permissions

The task role can list, read, write and delete objects in the backup bucket,
and can set and read Object Lock retention and legal holds. It is
deliberately **not** granted `s3:BypassGovernanceRetention`,
`s3:DeleteObjectVersion` or bucket-configuration changes. As a result, a
compromised task cannot shorten locks or destroy prior object versions.

## Choosing cache storage

- `cache_storage = "efs"` (default): git mirrors persist, so later runs are
  incremental fetches. Recommended.
- `cache_storage = "ephemeral"`: up to 200 GiB of Fargate ephemeral
  storage. The cache is lost whenever the task is replaced, so the first run
  after a replacement re-clones everything.

## Scaling

With SQLite (no `create_rds` and no external DSN) the service runs exactly
one task, and deployments stop the old task before starting the new one.
`desired_count > 1` requires PostgreSQL. Job leasing in the database keeps
tasks from running the same job twice.

## Inputs and outputs

See [variables.tf](variables.tf) and [outputs.tf](outputs.tf).
