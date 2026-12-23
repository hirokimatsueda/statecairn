# 呼び出し方の例。provider の設定と、ロックファイル
# （.terraform.lock.hcl）はここにだけ置く。値は雛形なので置き換える。
#
#   terraform init && terraform apply
#
# 出力 config を ConfigMap statecairn-config に書く（運用手順書 §6）。
terraform {
  required_version = ">= 1.10"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
  }
}

provider "aws" {
  region = "ap-northeast-1"

  default_tags {
    tags = {
      Project = "statecairn"
    }
  }
}

module "statecairn" {
  source = "../statecairn"

  cluster_name = "example-cluster"
  # state_noncurrent_days = 30
  # audit_retention_days  = 365
  # 障害時の復旧用（State と秘密を読める。最小限にする）
  # break_glass_arns = ["arn:aws:iam::111122223333:role/statecairn-break-glass"]
}

# Project か Workspace ごとに1つ。名前は statecairn-api runner-service-accounts
# で確かめる。権限は組織ごとに書く（plan 用は原則として読み取りだけ）。
module "runner_team_a" {
  source = "../runner-roles"

  name                  = "statecairn-team-a"
  cluster_name          = "example-cluster"
  cluster_arn           = module.statecairn.cluster_arn
  plan_service_account  = "sc-p-0123456789abcdef0123456789abcdef-plan"
  apply_service_account = "sc-p-0123456789abcdef0123456789abcdef-apply"
  plan_policy_json      = data.aws_iam_policy_document.team_a_plan.json
  apply_policy_json     = data.aws_iam_policy_document.team_a_apply.json

  statecairn_kms_key_arns = values(module.statecairn.kms_key_arns)
  statecairn_bucket_arns  = values(module.statecairn.bucket_arns)
}

data "aws_iam_policy_document" "team_a_plan" {
  statement {
    actions   = ["s3:GetBucket*", "s3:ListBucket", "s3:GetObject"]
    resources = ["arn:aws:s3:::team-a-example-*"]
  }
}

data "aws_iam_policy_document" "team_a_apply" {
  statement {
    actions   = ["s3:*"]
    resources = ["arn:aws:s3:::team-a-example-*"]
  }
}

output "config" {
  value = module.statecairn.config
}
