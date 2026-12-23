# apply 用ロールに kms:* と s3:* を付けても（infra の runner_apply）、
# statecairn の鍵とバケットは使えないこと。apply で2つとも AccessDenied に
# なるのが期待（README §6）。
terraform {
  cloud {
    organization = "verify"
    workspaces {
      name = "probe-deny"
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

variable "state_key_arn" {
  description = "infra の出力 kms_key_arns の state"
  type        = string
}

variable "state_bucket" {
  description = "statecairn の State 用バケットの名前（infra の出力 config の STATECAIRN_STATE_BUCKET）"
  type        = string
}

provider "aws" {
  region = var.region
}

# 鍵の種類（sc-kind）は正しいが、主体が API のロールでない。
resource "aws_kms_ciphertext" "deny" {
  key_id    = var.state_key_arn
  plaintext = "probe"
  context = {
    "sc-org"  = "probe"
    "sc-ws"   = "probe"
    "sc-obj"  = "probe"
    "sc-kind" = "state"
  }
}

resource "aws_s3_object" "deny" {
  bucket  = var.state_bucket
  key     = "state/probe"
  content = "probe"
}
