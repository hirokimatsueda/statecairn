# AWS の結合テスト（internal/awsapi の -tags awsint）用のリソース。
# 手順は docs/contributing/aws-integration-test.md。テストが終わったら destroy する。
#
# 作るもの:
#   - KMS の対称鍵1つとエイリアス
#   - S3 バケット1つ（パブリックアクセスはすべてブロック、TLS 以外を拒否、
#     テスト用のプレフィックスは1日で自動削除）
#
# IAM のロールや Identity Center の権限セットは変更しない。テストを実行する
# ロールに付ける最小権限のポリシーを、出力 test_permissions_policy に出す。
# 例外: -var kind_role=true のときだけ、kind の検証環境の API 用のロールを
# 作る（deploy/verify/kind）。

terraform {
  required_version = ">= 1.10"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
  }
}

variable "region" {
  description = "リソースを作る Region（テストの STATECAIRN_TEST_AWS_REGION と同じにする）"
  type        = string
  default     = "ap-northeast-1"
}

variable "name_prefix" {
  description = "リソース名の接頭辞。バケット名に使うので、英小文字・数字・ハイフンだけにする"
  type        = string
  default     = "statecairn-int"

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{2,20}$", var.name_prefix))
    error_message = "name_prefix は英小文字・数字・ハイフンで 3〜21 文字にする。"
  }
}

provider "aws" {
  region = var.region

  default_tags {
    tags = {
      Project = "statecairn"
      Purpose = "integration-test"
    }
  }
}

data "aws_caller_identity" "current" {}
data "aws_partition" "current" {}

locals {
  account_id = data.aws_caller_identity.current.account_id
  # internal/awsapi はドットを含むバケット名を拒否する。アカウント ID と Region
  # を入れて、全世界で一意にする（63 文字以内）。
  bucket_name = "${var.name_prefix}-${local.account_id}-${var.region}"
  # awsint_test.go が使うキーの接頭辞。
  test_prefix = "statecairn-int/"
}

# ---- KMS ----

data "aws_iam_policy_document" "key" {
  # 既定の鍵ポリシーと同じ形: このアカウントの IAM ポリシーで権限を与えられる
  # ようにする。鍵ポリシーで個別の主体に直接は許可しない。
  statement {
    sid       = "EnableIAMPolicies"
    actions   = ["kms:*"]
    resources = ["*"]
    principals {
      type        = "AWS"
      identifiers = ["arn:${data.aws_partition.current.partition}:iam::${local.account_id}:root"]
    }
  }
}

resource "aws_kms_key" "test" {
  description             = "statecairn integration test (internal/awsapi)"
  key_usage               = "ENCRYPT_DECRYPT"
  enable_key_rotation     = true
  deletion_window_in_days = 7 # 最短。削除待ちの間は課金されない
  policy                  = data.aws_iam_policy_document.key.json
}

resource "aws_kms_alias" "test" {
  name          = "alias/${var.name_prefix}"
  target_key_id = aws_kms_key.test.key_id
}

# ---- S3 ----

resource "aws_s3_bucket" "test" {
  bucket = local.bucket_name
  # テストが失敗してオブジェクトが残っていても destroy できるようにする。
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "test" {
  bucket                  = aws_s3_bucket.test.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "test" {
  bucket = aws_s3_bucket.test.id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "test" {
  bucket = aws_s3_bucket.test.id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "test" {
  bucket = aws_s3_bucket.test.id
  rule {
    id     = "expire-test-objects"
    status = "Enabled"
    filter {
      prefix = local.test_prefix
    }
    expiration {
      days = 1
    }
  }
}

data "aws_iam_policy_document" "bucket" {
  statement {
    sid     = "DenyInsecureTransport"
    effect  = "Deny"
    actions = ["s3:*"]
    resources = [
      aws_s3_bucket.test.arn,
      "${aws_s3_bucket.test.arn}/*",
    ]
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
}

resource "aws_s3_bucket_policy" "test" {
  bucket = aws_s3_bucket.test.id
  policy = data.aws_iam_policy_document.bucket.json
  # パブリックアクセスのブロックを先に設定する。
  depends_on = [aws_s3_bucket_public_access_block.test]
}

# ---- 監査ログの書き出し先（Object Lock。既定では作らない） ----
#
# コンプライアンスモードの保持期間（1日）の間は、書いたオブジェクトをだれも
# 消せない。そのため、このバケットの destroy は、テストの翌日以降でないと
# 成功しない（手順は docs/contributing/aws-integration-test.md）。

variable "audit_bucket" {
  description = "監査ログの書き出し先（Object Lock）のバケットも作るか"
  type        = bool
  default     = false
}

resource "aws_s3_bucket" "audit" {
  count               = var.audit_bucket ? 1 : 0
  bucket              = "${var.name_prefix}-audit-${local.account_id}-${var.region}"
  object_lock_enabled = true
  force_destroy       = true # 保持期間が過ぎた版だけが消せる
}

resource "aws_s3_bucket_versioning" "audit" {
  count  = var.audit_bucket ? 1 : 0
  bucket = aws_s3_bucket.audit[0].id
  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_object_lock_configuration" "audit" {
  count  = var.audit_bucket ? 1 : 0
  bucket = aws_s3_bucket.audit[0].id
  rule {
    default_retention {
      mode = "COMPLIANCE"
      days = 1
    }
  }
  depends_on = [aws_s3_bucket_versioning.audit]
}

resource "aws_s3_bucket_public_access_block" "audit" {
  count                   = var.audit_bucket ? 1 : 0
  bucket                  = aws_s3_bucket.audit[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "audit" {
  count  = var.audit_bucket ? 1 : 0
  bucket = aws_s3_bucket.audit[0].id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "audit" {
  count  = var.audit_bucket ? 1 : 0
  bucket = aws_s3_bucket.audit[0].id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

# ---- テストを実行するロールに付ける最小権限 ----

data "aws_iam_policy_document" "test_permissions" {
  statement {
    sid       = "KMSDataKeys"
    actions   = ["kms:GenerateDataKey", "kms:Decrypt"]
    resources = [aws_kms_key.test.arn]
  }
  statement {
    sid       = "S3Objects"
    actions   = ["s3:PutObject", "s3:GetObject", "s3:DeleteObject"]
    resources = ["${aws_s3_bucket.test.arn}/${local.test_prefix}*"]
  }
  statement {
    # 削除した後の Get が 404 になることを確かめるために要る（ないと 403）。
    # GetObject の判定に s3:prefix の条件が効くかは確かめていないので、条件は
    # 付けない（テスト専用のバケットに限る）。
    sid       = "S3List"
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.test.arn]
  }
  dynamic "statement" {
    # 監査ログのバケット: 書けて、読めて、版の削除も IAM では許す（それでも
    # Object Lock が拒否することを確かめるため）。
    for_each = var.audit_bucket ? [1] : []
    content {
      sid       = "AuditBucket"
      actions   = ["s3:PutObject", "s3:GetObject", "s3:GetObjectVersion", "s3:DeleteObject", "s3:DeleteObjectVersion"]
      resources = ["${aws_s3_bucket.audit[0].arn}/audit/statecairn-int-*"]
    }
  }
  dynamic "statement" {
    # 書き出しの前に Object Lock の設定を確かめる。
    for_each = var.audit_bucket ? [1] : []
    content {
      sid       = "AuditBucketLockConfig"
      actions   = ["s3:GetBucketObjectLockConfiguration"]
      resources = [aws_s3_bucket.audit[0].arn]
    }
  }
}

# ---- kind の検証環境の API 用のロール（既定では作らない） ----
#
# kind の API には、このロールを aws sts assume-role した一時的な認証情報だけを
# 渡す。権限は本番の API のロール（deploy/terraform/statecairn の
# api_role.tf）と同じ形にし、State 用と秘密用を1つの鍵で兼ねる。

variable "kind_role" {
  description = "kind の検証環境の API 用のロールも作るか"
  type        = bool
  default     = false
}

data "aws_iam_policy_document" "kind_trust" {
  # このアカウントの主体で、IAM ポリシーで sts:AssumeRole を許された者だけが
  # 引き受けられる（Identity Center の管理者の権限セットなど）。
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "AWS"
      identifiers = ["arn:${data.aws_partition.current.partition}:iam::${local.account_id}:root"]
    }
  }
}

resource "aws_iam_role" "kind_api" {
  count                = var.kind_role ? 1 : 0
  name                 = "${var.name_prefix}-kind-api"
  assume_role_policy   = data.aws_iam_policy_document.kind_trust.json
  max_session_duration = 3600
}

data "aws_iam_policy_document" "kind_api" {
  statement {
    sid       = "KMS"
    actions   = ["kms:GenerateDataKey", "kms:Decrypt"]
    resources = [aws_kms_key.test.arn]
    condition {
      test     = "StringEquals"
      variable = "kms:EncryptionContext:sc-kind"
      values   = ["state", "state-json", "output", "plan-file", "plan-json", "config", "variable", "run-variables", "run-env"]
    }
    condition {
      test     = "ForAllValues:StringEquals"
      variable = "kms:EncryptionContextKeys"
      values   = ["sc-org", "sc-ws", "sc-obj", "sc-kind"]
    }
  }
  statement {
    sid     = "StateObjects"
    actions = ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"]
    resources = [
      "${aws_s3_bucket.test.arn}/state/*",
      "${aws_s3_bucket.test.arn}/config/*",
      "${aws_s3_bucket.test.arn}/plan/*",
    ]
  }
}

resource "aws_iam_role_policy" "kind_api" {
  count  = var.kind_role ? 1 : 0
  name   = "statecairn-kind-api"
  role   = aws_iam_role.kind_api[0].id
  policy = data.aws_iam_policy_document.kind_api.json
}

# ---- 出力 ----

output "env" {
  description = "テストに渡す環境変数（認証情報は含まない）"
  value       = <<-EOT
    export STATECAIRN_TEST_AWS_REGION=${var.region}
    export STATECAIRN_TEST_KMS_KEY_ID=${aws_kms_alias.test.name}
    export STATECAIRN_TEST_S3_BUCKET=${aws_s3_bucket.test.id}
    %{if var.audit_bucket}export STATECAIRN_TEST_AUDIT_BUCKET=${aws_s3_bucket.audit[0].id}%{endif}
  EOT
}

output "kind_config_env" {
  description = "kind の検証環境の API の設定（deploy/verify/kind/prepare.sh が読む）。kind_role = true のときだけ"
  value = var.kind_role ? join("\n", [
    "STATECAIRN_AWS_REGION=${var.region}",
    "STATECAIRN_STATE_BUCKET=${aws_s3_bucket.test.id}",
    "STATECAIRN_STATE_KMS_KEY_ID=${aws_kms_key.test.arn}",
    "STATECAIRN_SECRETS_KMS_KEY_ID=${aws_kms_key.test.arn}",
  ]) : ""
}

output "kind_role_arn" {
  description = "kind の検証環境で assume-role するロール（deploy/verify/kind/refresh-credentials.sh が使う）"
  value       = var.kind_role ? aws_iam_role.kind_api[0].arn : ""
}

output "test_permissions_policy" {
  description = "管理者以外のロールでテストする場合に、そのロール（Identity Center なら権限セットのインラインポリシー）に付ける最小権限"
  value       = data.aws_iam_policy_document.test_permissions.json
}
