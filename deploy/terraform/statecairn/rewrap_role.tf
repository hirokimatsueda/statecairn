# 鍵の入れ替えのジョブ（statecairn-api rewrap-keys）のロール。rewrap_job を渡したとき
# だけ作り、作業が終わったら null に戻して消す。
#
# KMS の中でデータキーを移す権限（ReEncryptFrom・ReEncryptTo）だけで、
# Decrypt と GenerateDataKey は持たない。ジョブは平文に触れない。
# State 用バケットには一覧・読み・書きだけで、消す権限は持たない。

locals {
  rewrap = var.rewrap_job != null
  # 信頼ポリシーを作る ServiceAccount（api_role.tf）。
  trusted_service_accounts = merge(
    { api = var.api_service_account },
    local.rewrap ? { rewrap = var.rewrap_service_account } : {},
    # k3s のバックアップと、戻す作業のとき（backup.tf）。
    local.backup ? { backup = var.backup_service_account } : {},
    local.restore ? { restore = var.restore_service_account } : {},
  )
}

resource "aws_iam_role" "rewrap" {
  count = local.rewrap ? 1 : 0

  name               = "${var.name_prefix}-rewrap"
  assume_role_policy = data.aws_iam_policy_document.trust["rewrap"].json
}

data "aws_iam_policy_document" "rewrap" {
  count = local.rewrap ? 1 : 0

  # 元と先の暗号化コンテキストは同じ（internal/awsapi の ReEncrypt）。条件が
  # どちらのコンテキストで評価されるかは公式ドキュメントで確かめられていない。
  # 同じなので、どちらでも通る。
  statement {
    sid       = "ReEncryptFrom"
    actions   = ["kms:ReEncryptFrom"]
    resources = [aws_kms_key.this["${var.rewrap_job.key}-${var.rewrap_job.from}"].arn]
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-kind"
      values   = local.keys[var.rewrap_job.key].kinds
    }
    condition {
      test     = "ForAllValues:StringEquals"
      variable = "kms:EncryptionContextKeys"
      values   = local.context_keys
    }
  }

  statement {
    sid       = "ReEncryptTo"
    actions   = ["kms:ReEncryptTo"]
    resources = [aws_kms_key.this["${var.rewrap_job.key}-${var.rewrap_job.to}"].arn]
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-kind"
      values   = local.keys[var.rewrap_job.key].kinds
    }
    condition {
      test     = "ForAllValues:StringEquals"
      variable = "kms:EncryptionContextKeys"
      values   = local.context_keys
    }
  }

  # state の鍵だけ: オブジェクトの一覧と、If-Match つきの書き込み（読みと
  # 書きの両方の権限が要る。S3 ユーザーガイド「Conditional writes」）。
  dynamic "statement" {
    for_each = var.rewrap_job.key == "state" ? [1] : []
    content {
      sid       = "ListStateObjects"
      actions   = ["s3:ListBucket"]
      resources = [aws_s3_bucket.state.arn]
      condition {
        test     = "StringEquals"
        variable = "s3:prefix"
        values   = ["state/", "config/", "plan/"]
      }
    }
  }

  # PutObject に条件はない。If-Match つきの書き込みに限れるかは確かめてから
  # 入れる。そのため、ロールは作業の間だけ作る。
  dynamic "statement" {
    for_each = var.rewrap_job.key == "state" ? [1] : []
    content {
      sid     = "RewrapStateObjects"
      actions = ["s3:GetObject", "s3:PutObject"]
      resources = [
        "${aws_s3_bucket.state.arn}/state/*",
        "${aws_s3_bucket.state.arn}/config/*",
        "${aws_s3_bucket.state.arn}/plan/*",
      ]
    }
  }
}

resource "aws_iam_role_policy" "rewrap" {
  count = local.rewrap ? 1 : 0

  name   = "statecairn-rewrap"
  role   = aws_iam_role.rewrap[0].id
  policy = data.aws_iam_policy_document.rewrap[0].json
}

resource "aws_eks_pod_identity_association" "rewrap" {
  count = local.rewrap && !local.oidc ? 1 : 0

  cluster_name    = var.cluster_name
  namespace       = var.api_namespace
  service_account = var.rewrap_service_account
  role_arn        = aws_iam_role.rewrap[0].arn
}
