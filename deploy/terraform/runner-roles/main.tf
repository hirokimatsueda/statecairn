# ランナーの plan 用と apply 用のロールの組。Project か
# Workspace ごとに呼ぶ。ServiceAccount の名前は statecairn-api
# runner-service-accounts で確かめる。ServiceAccount 自体（Kubernetes の
# オブジェクト）は作らない。EKS では Pod Identity で、k3s では web identity
# （kubernetes_auth = oidc）で ServiceAccount に
# 対応づける。
terraform {
  required_version = ">= 1.10"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
  }
}

variable "kubernetes_auth" {
  description = "pod_identity（EKS）か oidc（k3s）。statecairn モジュールと同じ値にする"
  type        = string
  default     = "pod_identity"

  validation {
    condition     = contains(["pod_identity", "oidc"], var.kubernetes_auth)
    error_message = "kubernetes_auth は pod_identity か oidc にする。"
  }
}

variable "name" {
  description = "pod_identity: ロールの名前の接頭辞（例 statecairn-team-a）。<name>-plan と <name>-apply を作る"
  type        = string
  default     = ""
}

variable "cluster_name" {
  description = "pod_identity: 既存の EKS クラスタの名前"
  type        = string
  default     = ""
}

variable "cluster_arn" {
  description = "pod_identity: そのクラスタの ARN（statecairn モジュールの出力 cluster_arn）"
  type        = string
  default     = ""
}

variable "role_name_prefix" {
  description = "oidc: ロールの名前の接頭辞。ロールは <role_name_prefix><ServiceAccount 名> になる。API の STATECAIRN_RUNNER_ROLE_ARN_PREFIX の最後の部分と同じ値にする。ServiceAccount 名は最長 43 文字で、ロール名は 64 文字までなので 21 文字まで"
  type        = string
  default     = ""

  validation {
    condition     = can(regex("^[\\w+=,.@-]{0,21}$", var.role_name_prefix))
    error_message = "role_name_prefix は IAM のロール名に使える文字で 21 文字までにする。"
  }
}

variable "oidc" {
  description = "oidc: statecairn モジュールの出力 oidc（provider_arn と issuer_host を使う）"
  type = object({
    provider_arn = string
    issuer_host  = string
  })
  default = null
}

variable "namespace" {
  description = "ランナーの namespace"
  type        = string
  default     = "statecairn-runners"
}

variable "plan_service_account" {
  description = "plan 用の ServiceAccount の名前（sc-p-…-plan か sc-w-…-plan）"
  type        = string

  validation {
    condition     = can(regex("^sc-[pw]-[0-9a-f]+-plan$", var.plan_service_account))
    error_message = "plan_service_account は statecairn-api runner-service-accounts が出す plan の名前にする。"
  }
}

variable "apply_service_account" {
  description = "apply 用の ServiceAccount の名前（sc-p-…-apply か sc-w-…-apply）"
  type        = string

  validation {
    condition     = can(regex("^sc-[pw]-[0-9a-f]+-apply$", var.apply_service_account))
    error_message = "apply_service_account は statecairn-api runner-service-accounts が出す apply の名前にする。"
  }
}

variable "plan_policy_json" {
  description = "plan 用ロールの権限（原則として読み取りだけ）"
  type        = string
}

variable "apply_policy_json" {
  description = "apply 用ロールの権限"
  type        = string
}

variable "statecairn_kms_key_arns" {
  description = "statecairn の鍵の ARN（statecairn モジュールの出力 kms_key_arns の値）。両方のロールで明示的に拒否する"
  type        = list(string)

  validation {
    condition     = length(var.statecairn_kms_key_arns) > 0 && alltrue([for a in var.statecairn_kms_key_arns : can(regex("^arn:[a-z-]+:kms:", a))])
    error_message = "statecairn_kms_key_arns には statecairn の KMS の鍵の ARN を渡す。"
  }
}

variable "statecairn_bucket_arns" {
  description = "statecairn のバケットの ARN（statecairn モジュールの出力 bucket_arns の値）。両方のロールで明示的に拒否する"
  type        = list(string)

  validation {
    condition     = length(var.statecairn_bucket_arns) > 0 && alltrue([for a in var.statecairn_bucket_arns : can(regex("^arn:[a-z-]+:s3:::[^/*]+$", a))])
    error_message = "statecairn_bucket_arns には statecairn の S3 バケットの ARN を渡す。"
  }
}

# statecairn の鍵とバケットへの明示的な拒否。
# plan_policy_json や apply_policy_json に広い権限（kms:*、s3:* など）を
# 書いても、ランナーのコードは statecairn の State・秘密・監査ログに触れない。
# 鍵ポリシーとバケットポリシーの拒否と二重にする。
data "aws_iam_policy_document" "deny_statecairn" {
  statement {
    sid       = "DenyStatecairnKeys"
    effect    = "Deny"
    actions   = ["kms:*"]
    resources = var.statecairn_kms_key_arns
  }

  statement {
    sid       = "DenyStatecairnBuckets"
    effect    = "Deny"
    actions   = ["s3:*"]
    resources = concat(var.statecairn_bucket_arns, [for b in var.statecairn_bucket_arns : "${b}/*"])
  }
}

locals {
  oidc = var.kubernetes_auth == "oidc"
  roles = {
    plan  = { service_account = var.plan_service_account, policy = var.plan_policy_json }
    apply = { service_account = var.apply_service_account, policy = var.apply_policy_json }
  }
}

# 信頼ポリシー: そのクラスタ（k3s では発行者）の、その namespace の、その
# ServiceAccount だけ。ほかの namespace の
# 同じ名前や、他方のフェーズの ServiceAccount では引き受けられない。
data "aws_iam_policy_document" "trust" {
  for_each = local.roles

  dynamic "statement" {
    for_each = local.oidc ? [] : [1]
    content {
      actions = ["sts:AssumeRole", "sts:TagSession"]
      principals {
        type        = "Service"
        identifiers = ["pods.eks.amazonaws.com"]
      }
      condition {
        test     = "StringEquals"
        variable = "aws:RequestTag/eks-cluster-arn"
        values   = [var.cluster_arn]
      }
      condition {
        test     = "StringEquals"
        variable = "aws:RequestTag/kubernetes-namespace"
        values   = [var.namespace]
      }
      condition {
        test     = "StringEquals"
        variable = "aws:RequestTag/kubernetes-service-account"
        values   = [each.value.service_account]
      }
    }
  }

  dynamic "statement" {
    for_each = local.oidc ? [1] : []
    content {
      actions = ["sts:AssumeRoleWithWebIdentity"]
      principals {
        type        = "Federated"
        identifiers = [var.oidc.provider_arn]
      }
      condition {
        test     = "StringEquals"
        variable = "${var.oidc.issuer_host}:aud"
        values   = ["sts.amazonaws.com"]
      }
      condition {
        test     = "StringEquals"
        variable = "${var.oidc.issuer_host}:sub"
        values   = ["system:serviceaccount:${var.namespace}:${each.value.service_account}"]
      }
    }
  }
}

resource "aws_iam_role" "this" {
  for_each = local.roles

  name               = local.oidc ? "${var.role_name_prefix}${each.value.service_account}" : "${var.name}-${each.key}"
  assume_role_policy = data.aws_iam_policy_document.trust[each.key].json

  lifecycle {
    precondition {
      condition     = local.oidc ? var.oidc != null : (var.name != "" && var.cluster_name != "" && var.cluster_arn != "")
      error_message = "pod_identity では name、cluster_name、cluster_arn を、oidc では oidc（statecairn モジュールの出力）を渡す。"
    }
  }
}

resource "aws_iam_role_policy" "this" {
  for_each = local.roles

  name   = "statecairn-runner-${each.key}"
  role   = aws_iam_role.this[each.key].id
  policy = each.value.policy
}

resource "aws_iam_role_policy" "deny_statecairn" {
  for_each = local.roles

  name   = "statecairn-runner-deny-statecairn"
  role   = aws_iam_role.this[each.key].id
  policy = data.aws_iam_policy_document.deny_statecairn.json
}

resource "aws_eks_pod_identity_association" "this" {
  for_each = local.oidc ? {} : local.roles

  cluster_name    = var.cluster_name
  namespace       = var.namespace
  service_account = each.value.service_account
  role_arn        = aws_iam_role.this[each.key].arn
}

output "role_arns" {
  description = "plan 用と apply 用のロールの ARN"
  value       = { for k, v in aws_iam_role.this : k => v.arn }
}
