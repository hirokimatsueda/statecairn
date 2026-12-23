# API のロール。Pod Identity（EKS）か
# web identity（k3s。oidc.tf）で namespace の ServiceAccount に対応づける。
# 権限は State 用の KMS と S3 だけで、
# EC2・IAM・EKS などの実行の権限は持たない。

# 信頼ポリシーは ServiceAccount ごと（API と、作業のときの鍵の入れ替えの
# ジョブ。rewrap_role.tf）。
data "aws_iam_policy_document" "trust" {
  for_each = local.trusted_service_accounts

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
        values   = [local.cluster_arn]
      }
      condition {
        test     = "StringEquals"
        variable = "aws:RequestTag/kubernetes-namespace"
        values   = [var.api_namespace]
      }
      condition {
        test     = "StringEquals"
        variable = "aws:RequestTag/kubernetes-service-account"
        values   = [each.value]
      }
    }
  }

  # k3s: この発行者の、この namespace の、この
  # ServiceAccount の、STS 向けのトークンだけ。
  dynamic "statement" {
    for_each = local.oidc ? [1] : []
    content {
      actions = ["sts:AssumeRoleWithWebIdentity"]
      principals {
        type        = "Federated"
        identifiers = [aws_iam_openid_connect_provider.k3s[0].arn]
      }
      condition {
        test     = "StringEquals"
        variable = "${local.oidc_issuer_host}:aud"
        values   = [local.oidc_audience]
      }
      condition {
        test     = "StringEquals"
        variable = "${local.oidc_issuer_host}:sub"
        values   = ["system:serviceaccount:${var.api_namespace}:${each.value}"]
      }
    }
  }
}

resource "aws_iam_role" "api" {
  name               = "${var.name_prefix}-api"
  assume_role_policy = data.aws_iam_policy_document.trust["api"].json

  lifecycle {
    precondition {
      condition     = local.oidc || var.cluster_name != ""
      error_message = "kubernetes_auth が pod_identity のときは cluster_name を渡す。"
    }
  }
}

data "aws_iam_policy_document" "api" {
  # 鍵ごとに、その鍵の種類のデータだけ。鍵の ARN に固定する（* にしない）。
  # 暗号化は current の世代だけ、復号は current と
  # old の世代。
  dynamic "statement" {
    for_each = local.keys
    content {
      sid       = "KMS${title(statement.key)}"
      actions   = ["kms:GenerateDataKey"]
      resources = [aws_kms_key.this[local.current_keys[statement.key]].arn]
      condition {
        test     = "StringEquals"
        variable = "kms:EncryptionContext:sc-kind"
        values   = statement.value.kinds
      }
      condition {
        test     = "ForAllValues:StringEquals"
        variable = "kms:EncryptionContextKeys"
        values   = local.context_keys
      }
    }
  }

  # statecairn の鍵（current と old の世代）以外での暗号と復号を拒否する。
  # 同じアカウントの鍵は、鍵ポリシーだけで API のロールに使わせられるため。
  # 明示的な拒否は、鍵ポリシーの許可に勝つ。
  # Run のトークンの鍵の Sign・GetPublicKey は対象にしない。
  statement {
    sid           = "OnlyStatecairnKeys"
    effect        = "Deny"
    actions       = local.api_denied_kms_actions
    not_resources = [for id in local.api_kms_keys : aws_kms_key.this[id].arn]
  }

  dynamic "statement" {
    for_each = local.keys
    content {
      sid       = "KMS${title(statement.key)}Decrypt"
      actions   = ["kms:Decrypt"]
      resources = [for id in local.decrypt_keys[statement.key] : aws_kms_key.this[id].arn]
      condition {
        test     = "StringEquals"
        variable = "kms:EncryptionContext:sc-kind"
        values   = statement.value.kinds
      }
      condition {
        test     = "ForAllValues:StringEquals"
        variable = "kms:EncryptionContextKeys"
        values   = local.context_keys
      }
    }
  }

  # Run のトークンの署名。RS256 でダイジェストを
  # 署名する要求だけ。公開鍵は、起動時に署名の検査に使う鍵 ID を決めるため。
  dynamic "statement" {
    for_each = var.gcp_credentials ? [1] : []
    content {
      sid       = "TokenSign"
      actions   = ["kms:Sign"]
      resources = [aws_kms_key.token[0].arn]
      condition {
        test     = "StringEquals"
        variable = "kms:SigningAlgorithm"
        values   = ["RSASSA_PKCS1_V1_5_SHA_256"]
      }
      condition {
        test     = "StringEquals"
        variable = "kms:MessageType"
        values   = ["DIGEST"]
      }
    }
  }

  dynamic "statement" {
    for_each = var.gcp_credentials ? [1] : []
    content {
      sid       = "TokenPublicKey"
      actions   = ["kms:GetPublicKey"]
      resources = [aws_kms_key.token[0].arn]
    }
  }

  statement {
    sid     = "StateObjects"
    actions = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"]
    resources = [
      "${aws_s3_bucket.state.arn}/state/*",
      "${aws_s3_bucket.state.arn}/config/*",
      "${aws_s3_bucket.state.arn}/plan/*",
    ]
  }

  statement {
    sid       = "AuditExport"
    actions   = ["s3:PutObject"]
    resources = ["${aws_s3_bucket.audit.arn}/audit/*"]
  }

  # 起動時に Object Lock の設定を確かめる。
  statement {
    sid       = "AuditBucketLock"
    actions   = ["s3:GetBucketObjectLockConfiguration"]
    resources = [aws_s3_bucket.audit.arn]
  }
}

resource "aws_iam_role_policy" "api" {
  name   = "statecairn-api"
  role   = aws_iam_role.api.id
  policy = data.aws_iam_policy_document.api.json
}

resource "aws_eks_pod_identity_association" "api" {
  count = local.oidc ? 0 : 1

  cluster_name    = var.cluster_name
  namespace       = var.api_namespace
  service_account = var.api_service_account
  role_arn        = aws_iam_role.api.arn
}

# count を足す前の環境（EKS）で、対応づけを作り直さない。
moved {
  from = aws_eks_pod_identity_association.api
  to   = aws_eks_pod_identity_association.api[0]
}

# 鍵の暗号の操作と、State 用バケットのオブジェクトの読み書きを許す主体。
# それ以外の主体は、IAM の権限があっても、鍵
# ポリシーとバケットポリシーの拒否の文で拒否される。aws:PrincipalArn は、
# 引き受けたロールのセッションでもロールの ARN になる。
locals {
  data_principal_arns = concat([aws_iam_role.api.arn], aws_iam_role.rewrap[*].arn, var.break_glass_arns)
}
