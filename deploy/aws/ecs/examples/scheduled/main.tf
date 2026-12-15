# Nightly backups of several GitHub and Azure DevOps organizations to a locked
# S3 bucket, with a second copy in another region. Nothing runs between backups.

terraform {
  required_version = ">= 1.6.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 6.0.0, < 7.0.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

provider "aws" {
  alias  = "copy"
  region = "us-west-2"
}

variable "vpc_id" {
  type = string
}

variable "subnet_ids" {
  description = "Private subnets with a route to the internet."
  type        = list(string)
}

variable "bucket_name" {
  type = string
}

variable "secret_arns" {
  description = "Secrets Manager ARNs for GITHUB_APP_KEY (the PEM file) and ADO_CLIENT_SECRET."
  type        = map(string)
}

variable "alert_emails" {
  type    = list(string)
  default = []
}

variable "recovery_recipients" {
  description = "age public keys; keep their private keys outside AWS."
  type        = list(string)
}

module "copy" {
  source    = "../../../bucket"
  providers = { aws = aws.copy }
  name      = "${var.bucket_name}-copy"
}

module "bilge_pump" {
  source = "../.."

  mode               = "scheduled"
  vpc_id             = var.vpc_id
  private_subnet_ids = var.subnet_ids

  sources = [
    {
      name = "github"
      type = "github"
      github = {
        # One App, installed in every organization.
        auth          = { method = "app", appId = 123456, privateKey = "env:GITHUB_APP_KEY" }
        organizations = ["example-org", "example-labs"]
      }
    },
    {
      name = "azure-devops"
      type = "azuredevops"
      azuredevops = {
        auth = {
          method       = "service-principal"
          tenantId     = "00000000-0000-0000-0000-000000000000"
          clientId     = "00000000-0000-0000-0000-000000000000"
          clientSecret = "env:ADO_CLIENT_SECRET"
        }
        organizations = ["contoso", "fabrikam"]
      }
    },
  ]
  secrets = var.secret_arns

  schedule          = "0 2 * * *"
  schedule_timezone = "America/Chicago"

  backup_bucket_name  = var.bucket_name
  immutability_mode   = "governance"
  immutability_days   = 30
  recovery_recipients = var.recovery_recipients
  copies              = [{ name = "us-west-2", bucket = module.copy.bucket, region = "us-west-2" }]

  alert_emails = var.alert_emails
}

output "alerts_topic_arn" {
  value = module.bilge_pump.alerts_topic_arn
}

output "bilge_pump_config_yaml" {
  value = module.bilge_pump.bilge_pump_config_yaml
}
