# k3s の Postgres のバックアップ。
# kubernetes_auth が oidc（k3s）のときだけ作る。EKS は RDS の自動バックアップを
# 使う（kubernetes.md §2.4）。
#
# - バックアップ用バケット: State 用バケットとは別。API のロールは State 用
#   バケットで DeleteObject を持つので、同じところに置くと API を乗っ取られた
#   ときにバックアップを消される（§3.1）。
# - バックアップのロール（CronJob。statecairn-api backup-db）: バケットへの
#   PutObject と、db-backup の種類に限った GenerateDataKey だけ。一覧、読み、
#   消す権限は持たない。
# - 戻す用のロール（statecairn-api restore-db-fetch）: db_restore を true に
#  したときだけ作り、作業が終わったら false に戻して消す（rewrap と同じ
#   形）。
#
# API のロールは db-backup を復号できない（api_role.tf の条件は local.keys の
# 種類だけ）。鍵ポリシーには db-backup を足す（kms.tf）。

locals {
  backup  = local.oidc
  restore = local.backup && var.db_restore
  # バックアップの暗号化コンテキスト（cmd/statecairn-api/backup.go）。
  backup_kind        = "db-backup"
  backup_scope       = "instance"
  backup_bucket_name = "${var.name_prefix}-backup-${local.account_id}-${local.region}"
  # 鍵ポリシーで暗号の操作を許す主体（kms.tf）。State 用バケットの主体
  # （local.data_principal_arns）には入れない。
  backup_principal_arns = concat(aws_iam_role.backup[*].arn, aws_iam_role.restore[*].arn)
}

resource "aws_s3_bucket" "backup" {
  count = local.backup ? 1 : 0

  bucket = local.backup_bucket_name
}

resource "aws_s3_bucket_public_access_block" "backup" {
  count = local.backup ? 1 : 0

  bucket                  = aws_s3_bucket.backup[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "backup" {
  count = local.backup ? 1 : 0

  bucket = aws_s3_bucket.backup[0].id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "backup" {
  count = local.backup ? 1 : 0

  bucket = aws_s3_bucket.backup[0].id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

# 同じキーに書かれても、前の版が残る（§3.1。Object Lock は使わない）。
resource "aws_s3_bucket_versioning" "backup" {
  count = local.backup ? 1 : 0

  bucket = aws_s3_bucket.backup[0].id
  versioning_configuration {
    status = "Enabled"
  }
}

# 今の版は backup_retention_days で消える（削除マーカーが付き、前の版になる）。
# 前の版は、前の版になってから backup_retention_days で消える。上書きされた
# 版も同じ日数だけ残すため。そのため、1 つのバックアップは最長で
# backup_retention_days の 2 倍残る（KMS の鍵を消す時期）。
resource "aws_s3_bucket_lifecycle_configuration" "backup" {
  count = local.backup ? 1 : 0

  bucket = aws_s3_bucket.backup[0].id

  rule {
    id     = "expire-backups"
    status = "Enabled"
    filter {}
    expiration {
      days = var.backup_retention_days
    }
    noncurrent_version_expiration {
      noncurrent_days = var.backup_retention_days
    }
  }

  # 削除マーカーだけが残ったものを、別のルールで片づける。Days と
  # ExpiredObjectDeleteMarker は同じルールに書けない（S3 ユーザーガイド
  # 「Examples of S3 Lifecycle configurations」）。
  rule {
    id     = "remove-expired-delete-markers"
    status = "Enabled"
    filter {}
    expiration {
      expired_object_delete_marker = true
    }
  }

  depends_on = [aws_s3_bucket_versioning.backup]
}

data "aws_iam_policy_document" "backup_bucket" {
  count = local.backup ? 1 : 0

  statement {
    sid       = "DenyInsecureTransport"
    effect    = "Deny"
    actions   = ["s3:*"]
    resources = [aws_s3_bucket.backup[0].arn, "${aws_s3_bucket.backup[0].arn}/*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "Bool"
      variable = "aws:SecureTransport"
      values   = ["false"]
    }
  }

  # オブジェクトの読み書きは、バックアップと戻す用のロール（と
  # break_glass_arns）だけ。IAM の権限を誤って広く与えても、API やランナーの
  # ロールはバックアップに触れない。
  statement {
    sid       = "DenyOtherPrincipalsObjects"
    effect    = "Deny"
    actions   = ["s3:GetObject*", "s3:PutObject*", "s3:RestoreObject"]
    resources = ["${aws_s3_bucket.backup[0].arn}/*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    condition {
      test     = "ArnNotLike"
      variable = "aws:PrincipalArn"
      values   = concat(local.backup_principal_arns, var.break_glass_arns)
    }
  }

  # 消すのはライフサイクルだけ。バケットポリシーの拒否は、ライフサイクルの
  # 削除を止めない（S3 ユーザーガイド「Managing the lifecycle of objects」。
  # 2026-12-14 確認）。break_glass_arns を渡していれば、その主体は消せる。
  statement {
    sid       = "DenyDeleteObjects"
    effect    = "Deny"
    actions   = ["s3:DeleteObject*"]
    resources = ["${aws_s3_bucket.backup[0].arn}/*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    dynamic "condition" {
      for_each = length(var.break_glass_arns) > 0 ? [1] : []
      content {
        test     = "ArnNotLike"
        variable = "aws:PrincipalArn"
        values   = var.break_glass_arns
      }
    }
  }
}

resource "aws_s3_bucket_policy" "backup" {
  count = local.backup ? 1 : 0

  bucket = aws_s3_bucket.backup[0].id
  policy = data.aws_iam_policy_document.backup_bucket[0].json

  depends_on = [aws_s3_bucket_public_access_block.backup]
}

# バックアップのロール。

resource "aws_iam_role" "backup" {
  count = local.backup ? 1 : 0

  name               = "${var.name_prefix}-backup"
  assume_role_policy = data.aws_iam_policy_document.trust["backup"].json
}

data "aws_iam_policy_document" "backup" {
  count = local.backup ? 1 : 0

  statement {
    sid       = "PutBackups"
    actions   = ["s3:PutObject"]
    resources = ["${aws_s3_bucket.backup[0].arn}/db/*"]
  }

  # current の世代の State の鍵で、バックアップの種類のデータキーだけを作る。
  statement {
    sid       = "BackupDataKeys"
    actions   = ["kms:GenerateDataKey"]
    resources = [aws_kms_key.this[local.current_keys["state"]].arn]
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-kind"
      values   = [local.backup_kind]
    }
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-org"
      values   = [local.backup_scope]
    }
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-ws"
      values   = [local.backup_scope]
    }
    condition {
      test     = "ForAllValues:StringEquals"
      variable = "kms:EncryptionContextKeys"
      values   = local.context_keys
    }
  }
}

resource "aws_iam_role_policy" "backup" {
  count = local.backup ? 1 : 0

  name   = "statecairn-backup"
  role   = aws_iam_role.backup[0].id
  policy = data.aws_iam_policy_document.backup[0].json
}

# 戻す用のロール（db_restore のときだけ）。

resource "aws_iam_role" "restore" {
  count = local.restore ? 1 : 0

  name               = "${var.name_prefix}-restore"
  assume_role_policy = data.aws_iam_policy_document.trust["restore"].json
}

data "aws_iam_policy_document" "restore" {
  count = local.restore ? 1 : 0

  # どのバックアップから戻すかを選ぶための一覧。
  statement {
    sid       = "ListBackups"
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.backup[0].arn]
    condition {
      test     = "StringLike"
      variable = "s3:prefix"
      values   = ["db/*"]
    }
  }

  statement {
    sid       = "GetBackups"
    actions   = ["s3:GetObject"]
    resources = ["${aws_s3_bucket.backup[0].arn}/db/*"]
  }

  # 復号できる世代（current と old）の State の鍵で、バックアップの種類だけ。
  statement {
    sid       = "OpenBackups"
    actions   = ["kms:Decrypt"]
    resources = [for id in local.decrypt_keys["state"] : aws_kms_key.this[id].arn]
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-kind"
      values   = [local.backup_kind]
    }
    condition {
      test     = "ForAllValues:StringEquals"
      variable = "kms:EncryptionContextKeys"
      values   = local.context_keys
    }
  }
}

resource "aws_iam_role_policy" "restore" {
  count = local.restore ? 1 : 0

  name   = "statecairn-restore"
  role   = aws_iam_role.restore[0].id
  policy = data.aws_iam_policy_document.restore[0].json
}
