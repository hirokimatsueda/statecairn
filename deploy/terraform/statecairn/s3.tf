# S3。オブジェクトは statecairn が封筒暗号化してから
# 置くので、バケットの暗号化は SSE-S3 でよい。

locals {
  # internal/awsapi はドットを含むバケット名を拒否する。アカウント ID と Region
  # を入れて、全世界で一意にする（63 文字以内）。
  buckets = {
    state = "${var.name_prefix}-state-${local.account_id}-${local.region}"
    audit = "${var.name_prefix}-audit-${local.account_id}-${local.region}"
  }
}

resource "aws_s3_bucket" "state" {
  bucket = local.buckets.state
}

resource "aws_s3_bucket" "audit" {
  bucket = local.buckets.audit
  # コンプライアンスモードのオブジェクトは保持期間が過ぎるまで誰も消せない。
  # 保持中のオブジェクトがあるかぎり、destroy でもこのバケットは消せない。
  object_lock_enabled = true
}

locals {
  bucket_ids = {
    state = aws_s3_bucket.state.id
    audit = aws_s3_bucket.audit.id
  }
  bucket_arns = {
    state = aws_s3_bucket.state.arn
    audit = aws_s3_bucket.audit.arn
  }
}

resource "aws_s3_bucket_public_access_block" "this" {
  for_each = local.bucket_ids

  bucket                  = each.value
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "this" {
  for_each = local.bucket_ids

  bucket = each.value
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "this" {
  for_each = local.bucket_ids

  bucket = each.value
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

# State: 誤った削除や上書きから戻せるように版を残し、古い版は
# state_noncurrent_days で消す。監査ログ: Object Lock に必要。
resource "aws_s3_bucket_versioning" "this" {
  for_each = local.bucket_ids

  bucket = each.value
  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "state" {
  bucket = aws_s3_bucket.state.id

  rule {
    id     = "expire-noncurrent-versions"
    status = "Enabled"
    filter {}
    noncurrent_version_expiration {
      noncurrent_days = var.state_noncurrent_days
    }
    expiration {
      expired_object_delete_marker = true
    }
  }

  depends_on = [aws_s3_bucket_versioning.this]
}

resource "aws_s3_bucket_object_lock_configuration" "audit" {
  bucket = aws_s3_bucket.audit.id

  rule {
    default_retention {
      mode = "COMPLIANCE"
      days = var.audit_retention_days
    }
  }

  depends_on = [aws_s3_bucket_versioning.this]
}

data "aws_iam_policy_document" "bucket" {
  for_each = local.bucket_arns

  statement {
    sid       = "DenyInsecureTransport"
    effect    = "Deny"
    actions   = ["s3:*"]
    resources = [each.value, "${each.value}/*"]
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

  # State 用バケットのオブジェクトの読み書きは API のロール（と
  # break_glass_arns）だけ。中身は封筒暗号化して
  # あるが、消す・古い版に戻すといった改ざんも防ぐ。バケットの設定の操作には
  # かけない（Terraform で管理できるように）。
  dynamic "statement" {
    for_each = each.key == "state" ? [1] : []
    content {
      sid       = "DenyOtherPrincipalsObjects"
      effect    = "Deny"
      actions   = ["s3:GetObject*", "s3:PutObject*", "s3:DeleteObject*", "s3:RestoreObject"]
      resources = ["${each.value}/*"]
      principals {
        type        = "*"
        identifiers = ["*"]
      }
      condition {
        test     = "ArnNotLike"
        variable = "aws:PrincipalArn"
        values   = local.data_principal_arns
      }
    }
  }
}

resource "aws_s3_bucket_policy" "this" {
  for_each = local.bucket_ids

  bucket = each.value
  policy = data.aws_iam_policy_document.bucket[each.key].json

  depends_on = [aws_s3_bucket_public_access_block.this]
}
