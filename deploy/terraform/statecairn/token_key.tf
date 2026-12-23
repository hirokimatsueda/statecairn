# Run のトークンの署名用の鍵。Google Cloud の
# Workload Identity Federation に渡す JWT を、API が RS256 で署名する。
# 秘密鍵は KMS の外に出ない。署名は API のロールだけに許す。自動の
# ローテーションは使わない（公開鍵を Google に登録し直す手順で入れ替える。
# §3.4）。

data "aws_iam_policy_document" "token_key" {
  count = var.gcp_credentials ? 1 : 0

  statement {
    sid       = "EnableIAMPolicies"
    actions   = ["kms:*"]
    resources = ["*"]
    principals {
      type        = "AWS"
      identifiers = ["arn:${local.partition}:iam::${local.account_id}:root"]
    }
  }

  dynamic "statement" {
    for_each = length(var.key_admin_arns) > 0 ? [1] : []
    content {
      sid = "KeyAdministrators"
      actions = [
        "kms:Create*", "kms:Describe*", "kms:Enable*", "kms:List*", "kms:Put*", "kms:Update*",
        "kms:Revoke*", "kms:Disable*", "kms:Get*", "kms:Delete*", "kms:TagResource", "kms:UntagResource",
        "kms:ScheduleKeyDeletion", "kms:CancelKeyDeletion",
      ]
      resources = ["*"]
      principals {
        type        = "AWS"
        identifiers = var.key_admin_arns
      }
    }
  }

  # 署名は API のロールだけ。break-glass にも許さない（署名の鍵で State は
  # 戻らないので、障害時の復旧に要らない）。IAM の権限を誤って広く与えても、
  # Run のトークンを作れない。
  statement {
    sid       = "DenyOtherSigners"
    effect    = "Deny"
    actions   = ["kms:Sign"]
    resources = ["*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "ArnNotLike"
      variable = "aws:PrincipalArn"
      values   = [aws_iam_role.api.arn]
    }
  }
}

resource "aws_kms_key" "token" {
  count = var.gcp_credentials ? 1 : 0

  description              = "statecairn: signs the tokens runs exchange for Google Cloud credentials"
  key_usage                = "SIGN_VERIFY"
  customer_master_key_spec = "RSA_2048"
  deletion_window_in_days  = 30
  policy                   = data.aws_iam_policy_document.token_key[0].json
}

resource "aws_kms_alias" "token" {
  count = var.gcp_credentials ? 1 : 0

  name          = "alias/${var.name_prefix}-token"
  target_key_id = aws_kms_key.token[0].key_id
}
