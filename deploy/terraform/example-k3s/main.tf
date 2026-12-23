# k3s での呼び出し方の例。値は雛形なので
# 置き換える。手順は k3s の運用手順書（K-e）で書く。
#
#   terraform init
#   terraform apply                      # k3s を入れる前。出力 oidc を得る
#   （出力 oidc.issuer を k3s の --service-account-issuer に、oidc.jwks_uri を
#    --service-account-jwks-uri に書いてから k3s を入れる）
#   terraform apply -var oidc_jwks="$(kubectl get --raw /openid/v1/jwks)"   # k3s の ServiceAccount の公開鍵
#
# 出力 config_env は deploy/k3s/prepare.sh が読む（TF_DIR にこの構成を渡す）。
terraform {
  required_version = ">= 1.10"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
  }
}

variable "oidc_jwks" {
  description = "k3s の kubectl get --raw /openid/v1/jwks の出力。k3s を入れる前の 1 回目の apply では渡さない"
  type        = string
  default     = ""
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

  kubernetes_auth = "oidc"
  oidc_jwks       = var.oidc_jwks
  # 発行者の置き場（S3）への書き込みは break_glass_arns の主体に限るので、
  # この構成を apply する主体を入れる。
  break_glass_arns = ["arn:aws:iam::111122223333:role/statecairn-break-glass"]
}

locals {
  # ランナーのロールの名前の接頭辞。
  runner_role_name_prefix = "sc-runner-"
}

data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}

# Project か Workspace ごとに1つ。ServiceAccount の名前は statecairn-api
# runner-service-accounts で確かめる。ロールの名前は
# <role_name_prefix><ServiceAccount 名> になり、API の
# STATECAIRN_RUNNER_ROLE_ARN_PREFIX は
# arn:aws:iam::<アカウント>:role/<role_name_prefix> にする。
module "runner_home" {
  source = "../runner-roles"

  kubernetes_auth       = "oidc"
  oidc                  = module.statecairn.oidc
  role_name_prefix      = local.runner_role_name_prefix
  plan_service_account  = "sc-p-0123456789abcdef0123456789abcdef-plan"
  apply_service_account = "sc-p-0123456789abcdef0123456789abcdef-apply"
  plan_policy_json      = data.aws_iam_policy_document.home_plan.json
  apply_policy_json     = data.aws_iam_policy_document.home_apply.json

  statecairn_kms_key_arns = values(module.statecairn.kms_key_arns)
  statecairn_bucket_arns  = values(module.statecairn.bucket_arns)
}

data "aws_iam_policy_document" "home_plan" {
  statement {
    actions   = ["s3:GetBucket*", "s3:ListBucket", "s3:GetObject", "s3:GetObjectTagging"]
    resources = ["arn:aws:s3:::home-example-*"]
  }
}

data "aws_iam_policy_document" "home_apply" {
  statement {
    actions   = ["s3:*"]
    resources = ["arn:aws:s3:::home-example-*"]
  }
}

output "config" {
  value = module.statecairn.config
}

output "api_role_arn" {
  value = module.statecairn.api_role_arn
}

output "oidc" {
  value = module.statecairn.oidc
}

# deploy/k3s/prepare.sh が読む、statecairn-config の値（KEY=VALUE の行）。
# 公開の URL は prepare.sh が足す。
output "config_env" {
  value = join("\n", [for k, v in merge(module.statecairn.config, {
    AWS_ROLE_ARN                      = module.statecairn.api_role_arn
    AWS_WEB_IDENTITY_TOKEN_FILE       = "/var/run/secrets/statecairn-aws/token"
    STATECAIRN_RUNNER_ROLE_ARN_PREFIX = "arn:${data.aws_partition.current.partition}:iam::${data.aws_caller_identity.current.account_id}:role/${local.runner_role_name_prefix}"
    STATECAIRN_RUNNER_SINGLE_NODE     = "true"
    STATECAIRN_TLS_CERT_FILE          = "/etc/statecairn/api-tls/tls.crt"
    STATECAIRN_TLS_KEY_FILE           = "/etc/statecairn/api-tls/tls.key"
    # 前段のプロキシはない（LAN から API に直接つなぐ）。
    STATECAIRN_TRUSTED_PROXY_CIDRS = ""
    # DB のバックアップの CronJob（deploy/k3s/backup.yaml）が読む。API は
    # 読まない。
    STATECAIRN_BACKUP_BUCKET   = module.statecairn.backup.bucket
    STATECAIRN_BACKUP_ROLE_ARN = module.statecairn.backup.role_arn
  }) : "${k}=${v}"])
}
