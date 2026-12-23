# KMS の鍵2つ。statecairn は、鍵ごとに
# 決まった種類（暗号化コンテキストの sc-kind）のデータだけを暗号化する。

locals {
  keys = {
    state = {
      description = "statecairn: State, JSON State, outputs, configuration archives and plan artifacts"
      kinds       = ["state", "state-json", "output", "plan-file", "plan-json", "config"]
    }
    secrets = {
      description = "statecairn: variables, run variables and the environment a run planned with"
      kinds       = ["variable", "run-variables", "run-env"]
    }
  }
}

data "aws_iam_policy_document" "key" {
  for_each = local.keys

  # 既定の鍵ポリシーと同じ: このアカウントの IAM ポリシーで権限を与えられる
  # ようにする（閉め出されないため）。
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
        "kms:ScheduleKeyDeletion", "kms:CancelKeyDeletion", "kms:RotateKeyOnDemand",
      ]
      resources = ["*"]
      principals {
        type        = "AWS"
        identifiers = var.key_admin_arns
      }
    }
  }

  # 決まった種類のデータ以外の暗号の操作を、すべての主体で拒否する。
  # 暗号化コンテキストのない要求も、条件キーがないので拒否される
  # （否定の演算子は、キーがないと真になる）。IAM の権限を誤って広く与えても、
  # 鍵の取り違えは起きない。管理の操作にはかけない（閉め出しを避ける）。
  statement {
    sid       = "DenyOtherKinds"
    effect    = "Deny"
    actions   = local.crypto_actions
    resources = ["*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "StringNotEquals"
      variable = "kms:EncryptionContext:sc-kind"
      values   = local.key_policy_kinds[each.key]
    }
  }

  # 暗号化コンテキストに statecairn の 4 つ以外のキーがある暗号の操作を、
  # すべての主体で拒否する。API のロールの IAM
  # ポリシーにも同じ限定（ForAllValues:StringEquals）があるが、鍵ポリシーに
  # 置けば break-glass にも効き、手元から確かめられる。ForAnyValue は
  # コンテキストのない要求では成り立たないが、その要求は DenyOtherKinds で
  # 拒否される。
  # 否定の演算子と ForAnyValue の組み合わせを、キーが複数ある要求でどう評価
  # するかは公式ドキュメントに例がない。2026-12-02 の EKS 検証環境で、余分な
  # キーがあれば拒否され、4 つのキーだけなら通ることを確かめた。
  statement {
    sid       = "DenyOtherContextKeys"
    effect    = "Deny"
    actions   = local.crypto_actions
    resources = ["*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "ForAnyValue:StringNotEquals"
      variable = "kms:EncryptionContextKeys"
      values   = local.context_keys
    }
  }

  # 暗号の操作は API のロール（と break_glass_arns）だけ。
  # ランナーの apply 用ロールなどに広い KMS の権限（kms:* など）を
  # 付けても、State と秘密は復号できない。管理の操作にはかけない（鍵の
  # 管理者が鍵ポリシーを直せるように）。
  statement {
    sid       = "DenyOtherPrincipals"
    effect    = "Deny"
    actions   = local.crypto_actions
    resources = ["*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "ArnNotLike"
      variable = "aws:PrincipalArn"
      values   = concat(local.data_principal_arns, local.backup_principal_arns)
    }
  }
}

locals {
  # GenerateDataKey* は GenerateDataKeyPair* と WithoutPlaintext も含む。
  crypto_actions = ["kms:Encrypt", "kms:Decrypt", "kms:ReEncrypt*", "kms:GenerateDataKey*"]
  # statecairn が暗号化コンテキストに使うキー（internal/envelope）。API の
  # ロールの IAM ポリシーと鍵ポリシーで同じ一覧を使う。
  context_keys = ["sc-org", "sc-ws", "sc-obj", "sc-kind"]
  # 鍵ポリシーで暗号の操作を許す種類。k3s では State の鍵に DB のバックアップ
  # （backup.tf）を足す。API のロールの IAM ポリシーは local.keys の種類だけ
  # なので、API はバックアップを開けない。
  key_policy_kinds = {
    for k, v in local.keys : k => concat(v.kinds, k == "state" && local.backup ? [local.backup_kind] : [])
  }
}

# 鍵の世代。"state-1" のように、鍵の種類と世代で
# 1 つの鍵になる。deleted の世代は鍵を持たない（鍵を destroy すると、削除が
# 予約される）。
locals {
  key_generations = merge([
    for k, gens in var.key_generations : {
      for g, s in gens : "${k}-${g}" => { key = k, generation = g, status = s } if s != "deleted"
    }
  ]...)
  # 鍵の種類ごとの、current の鍵と、API が復号できる鍵（current と old）。
  current_keys = {
    for id, g in local.key_generations : g.key => id if g.status == "current"
  }
  decrypt_keys = {
    for k in keys(local.keys) : k => [
      for id, g in local.key_generations : id if g.key == k && g.status != "disabled"
    ]
  }
  # API のロールが使える鍵（それ以外は拒否する）
  # と、拒否するアクション。
  api_kms_keys           = sort(flatten(values(local.decrypt_keys)))
  api_denied_kms_actions = ["kms:Decrypt", "kms:Encrypt", "kms:GenerateDataKey*", "kms:ReEncrypt*"]
}

resource "aws_kms_key" "this" {
  for_each = local.key_generations

  description             = "${local.keys[each.value.key].description} (generation ${each.value.generation})"
  key_usage               = "ENCRYPT_DECRYPT"
  enable_key_rotation     = true
  is_enabled              = each.value.status != "disabled"
  deletion_window_in_days = 30
  policy                  = data.aws_iam_policy_document.key[each.value.key].json
}

# 世代を入れる前の鍵は 1 世代め（作り直さない）。
moved {
  from = aws_kms_key.this["state"]
  to   = aws_kms_key.this["state-1"]
}

moved {
  from = aws_kms_key.this["secrets"]
  to   = aws_kms_key.this["secrets-1"]
}

resource "aws_kms_alias" "this" {
  for_each = local.keys

  name          = "alias/${var.name_prefix}-${each.key}"
  target_key_id = aws_kms_key.this[local.current_keys[each.key]].key_id

  # API のロールの GenerateDataKey を新しい鍵に移してから、別名を切り替える。
  # IAM の変更が行き渡るまでの窓は残る（incident-response.md §4.8 の
  # [要確認]）。
  depends_on = [aws_iam_role_policy.api, aws_iam_role_policy.backup]
}
