# AWS ECS (Fargate)

`deploy/aws/ecs` is a Terraform module that runs bilge-pump on Fargate, in one
of two modes:

- **`scheduled`**: EventBridge Scheduler starts a task for every backup,
  verification and restore drill. Nothing runs in between.
- **`console`** (default): `bilge-pump server` runs all the time behind an
  HTTPS load balancer, with RDS PostgreSQL for its state, and follows the
  schedules itself.

Both use EFS for the persistent cache, Secrets Manager for secrets, and an S3
bucket with Object Lock for backups.

## Scheduled backups of many organizations

```hcl
module "bilge-pump" {
  source             = "github.com/bogware/bilge-pump//deploy/aws/ecs?ref=v0.5.0"
  mode               = "scheduled"
  vpc_id             = "vpc-0123456789abcdef0"
  private_subnet_ids = ["subnet-aaaa", "subnet-bbbb"]

  sources = [
    { name = "github", type = "github", github = {
      auth          = { method = "app", appId = 123456, privateKey = "env:GITHUB_APP_KEY" }
      organizations = ["example-org", "example-labs"]
    } },
    { name = "azure-devops", type = "azuredevops", azuredevops = {
      auth          = { method = "pat", token = "env:ADO_PAT" }
      organizations = ["contoso", "fabrikam"]
    } },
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

Backups are locked for 30 days by default (`immutability_mode`,
`immutability_days`), and `copies` adds buckets in other regions or accounts.
An SNS topic receives bilge-pump's notifications, an alarm when no backup
finished for 30 hours, and a message when a task fails.

With thousands of repositories, set `shards = 4` to split each backup across
four tasks that start together. Each has its own alarm for missed backups.

Keep the private key of a `recovery_recipients` entry outside AWS. Without one,
the backups can only be opened with the stack's KMS key.

## Always-on console

```hcl
module "bilge-pump" {
  source             = "github.com/bogware/bilge-pump//deploy/aws/ecs?ref=v0.5.0"
  vpc_id             = "vpc-0123456789abcdef0"
  private_subnet_ids = ["subnet-aaaa", "subnet-bbbb"]
  public_subnet_ids  = ["subnet-cccc", "subnet-dddd"]
  certificate_arn    = "arn:aws:acm:us-east-1:111111111111:certificate/..."
  backup_bucket_name = "example-bilge-pump-backups"
  public_url         = "https://bilge-pump.example.com"
}
```

See the [module README](https://github.com/bogware/bilge-pump/tree/main/deploy/aws/ecs)
for every input.

## How configuration reaches the task

The task writes `bilge_pump_config_yaml` (passed in the `BILGE_PUMP_CONFIG_YAML`
environment variable) to `/tmp/bilge-pump.yaml` and starts
`bilge-pump server --config /tmp/bilge-pump.yaml`. By default this is a minimal
database-mode configuration: you then add sources, destinations and
policies in the console. The configuration contains only secret
references. Secret values are either injected by ECS (`secrets` input) or
fetched at runtime with `aws-sm:` / `aws-ssm:` (`runtime_secret_arns`).

## Credentials

The task role is the identity bilge-pump uses. Configure S3 destinations without
keys, and `aws-kms` wrappers with key ARNs listed in `kms_key_arns`. The
role can't bypass governance locks or delete object versions.

## Without Terraform

`deploy/aws/ecs/task-definition.example.json` shows an equivalent task
definition you can adapt for the console, CloudFormation or CDK.

## Sizing

| Estate | Task size | Cache |
|--------|-----------|-------|
| < 500 repositories | 1 vCPU / 4 GiB | EFS (elastic throughput) |
| 500 – 5,000 | 2 vCPU / 8 GiB, `workers: 4` | EFS |
| > 5,000 | Scheduled: 2 vCPU / 8 GiB with `shards = 4`. Console: 4 vCPU / 16 GiB, 2+ tasks with PostgreSQL | EFS |
