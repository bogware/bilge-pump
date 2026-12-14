# AWS ECS (Fargate)

`deploy/aws/ecs` is a Terraform module that runs `bilge-pump server` on Fargate
behind an HTTPS Application Load Balancer. It uses EFS for the persistent
cache, RDS PostgreSQL for state, Secrets Manager for secrets, and an
Object Lock-enabled S3 bucket for backups. Every part is optional and
configurable.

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
| > 5,000 | 4 vCPU / 16 GiB, 2+ tasks with PostgreSQL | EFS |
