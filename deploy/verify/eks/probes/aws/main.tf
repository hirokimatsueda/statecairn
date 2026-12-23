# Pod Identity でフェーズごとのロールが使えること（運用手順書 §9 の
# 「Pod Identity と automountServiceAccountToken: false の両立」）。
# plan では plan 用ロール、apply では apply 用ロールの ARN が出る。
terraform {
  cloud {
    organization = "verify"
    workspaces {
      name = "probe-aws"
    }
  }

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
  }
}

variable "region" {
  type    = string
  default = "ap-northeast-1"
}

variable "probe_bucket" {
  description = "infra の出力 probe_bucket"
  type        = string
}

provider "aws" {
  region = var.region
}

# plan のときに読む（plan 用ロール）。
data "aws_caller_identity" "plan" {}

data "aws_s3_objects" "plan" {
  bucket = var.probe_bucket
}

resource "aws_s3_object" "probe" {
  bucket  = var.probe_bucket
  key     = "probe/${terraform.workspace}"
  content = "statecairn eks-verify"
}

# 変更のあるリソースに depends_on するデータソースは、apply のときに読む
# （apply 用ロール）。
data "aws_caller_identity" "apply" {
  depends_on = [aws_s3_object.probe]
}

output "plan_caller_arn" {
  value = data.aws_caller_identity.plan.arn
}

output "apply_caller_arn" {
  value = data.aws_caller_identity.apply.arn
}

output "objects_seen_in_plan" {
  value = length(data.aws_s3_objects.plan.keys)
}
