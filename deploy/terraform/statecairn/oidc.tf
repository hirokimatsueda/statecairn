# k3s（kubernetes_auth = oidc）で、ServiceAccount のトークンを AWS に信頼
# させる。k3s の API サーバーは外から届かない
# ので、STS が読む発見ドキュメントと公開鍵（JWKS）を、この専用のバケットの
# 2 つのオブジェクトとして公開する。発行者の URL はこのバケットの
# URL で、k3s の --service-account-issuer に同じ値を渡す（出力 oidc_issuer）。
#
# アカウントで S3 の Block Public Access を有効にしていると、公開の
# バケットポリシーを置けずに apply が失敗する。その場合は
# （CloudFront）が要る（このモジュールは扱わない）。

locals {
  oidc        = var.kubernetes_auth == "oidc"
  oidc_bucket = "${var.name_prefix}-oidc-${local.account_id}-${local.region}"
  # 発行者の URL（https://、ポートなし。IAM ユーザーガイド「Create an
  # OpenID Connect (OIDC) identity provider in IAM」）と、IAM の条件キーの
  # 接頭辞（https:// を除いたもの）。
  oidc_issuer      = "https://${local.oidc_bucket}.s3.${local.region}.amazonaws.com"
  oidc_issuer_host = trimprefix(local.oidc_issuer, "https://")
  # ServiceAccount のトークンの audience（kubeexec.AWSTokenAudience）。
  oidc_audience = "sts.amazonaws.com"
}

resource "aws_s3_bucket" "oidc" {
  count = local.oidc ? 1 : 0

  bucket = local.oidc_bucket
}

# 公開するのはバケットポリシーで許す 2 つのオブジェクトだけ。ACL は使わない。
resource "aws_s3_bucket_public_access_block" "oidc" {
  count = local.oidc ? 1 : 0

  bucket                  = aws_s3_bucket.oidc[0].id
  block_public_acls       = true
  ignore_public_acls      = true
  block_public_policy     = false
  restrict_public_buckets = false
}

resource "aws_s3_bucket_ownership_controls" "oidc" {
  count = local.oidc ? 1 : 0

  bucket = aws_s3_bucket.oidc[0].id
  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

data "aws_iam_policy_document" "oidc_bucket" {
  count = local.oidc ? 1 : 0

  statement {
    sid     = "PublicDiscovery"
    actions = ["s3:GetObject"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    resources = [
      "${aws_s3_bucket.oidc[0].arn}/.well-known/openid-configuration",
      "${aws_s3_bucket.oidc[0].arn}/keys.json",
    ]
  }

  statement {
    sid     = "DenyInsecureTransport"
    effect  = "Deny"
    actions = ["s3:*"]
    principals {
      type        = "*"
      identifiers = ["*"]
    }
    resources = [aws_s3_bucket.oidc[0].arn, "${aws_s3_bucket.oidc[0].arn}/*"]
    condition {
      test     = "Bool"
      variable = "aws:SecureTransport"
      values   = ["false"]
    }
  }

  # ここに自分の鍵を足せる者は、任意のロールのトークンを作れる（k3s.md §8）。
  # オブジェクトの書き込みは break_glass_arns の主体に限る（この構成を
  # apply する主体も break_glass_arns に入れる）。
  dynamic "statement" {
    for_each = length(var.break_glass_arns) > 0 ? [1] : []
    content {
      sid     = "DenyOtherWriters"
      effect  = "Deny"
      actions = ["s3:PutObject", "s3:DeleteObject", "s3:DeleteObjectVersion"]
      principals {
        type        = "*"
        identifiers = ["*"]
      }
      resources = ["${aws_s3_bucket.oidc[0].arn}/*"]
      condition {
        test     = "ArnNotLike"
        variable = "aws:PrincipalArn"
        values   = var.break_glass_arns
      }
    }
  }
}

resource "aws_s3_bucket_policy" "oidc" {
  count = local.oidc ? 1 : 0

  bucket = aws_s3_bucket.oidc[0].id
  policy = data.aws_iam_policy_document.oidc_bucket[0].json

  depends_on = [aws_s3_bucket_public_access_block.oidc]
}

# 発見ドキュメント（IAM ユーザーガイドの必須の項目）。トークンの署名は
# Kubernetes の ServiceAccount の鍵（RSA）による RS256。
resource "aws_s3_object" "oidc_discovery" {
  count = local.oidc ? 1 : 0

  bucket       = aws_s3_bucket.oidc[0].id
  key          = ".well-known/openid-configuration"
  content_type = "application/json"
  content = jsonencode({
    issuer                                = local.oidc_issuer
    jwks_uri                              = "${local.oidc_issuer}/keys.json"
    response_types_supported              = ["id_token"]
    subject_types_supported               = ["public"]
    id_token_signing_alg_values_supported = ["RS256"]
    claims_supported                      = ["sub", "aud", "iat", "exp", "iss"]
  })

  depends_on = [aws_s3_bucket_policy.oidc]
}

resource "aws_s3_object" "oidc_jwks" {
  count = local.oidc ? 1 : 0

  bucket       = aws_s3_bucket.oidc[0].id
  key          = "keys.json"
  content_type = "application/json"
  # oidc_jwks を渡す前（k3s を入れる前の 1 回目の apply）は
  # 鍵のない JWKS を置く。どのトークンも検証に通らない。
  content = var.oidc_jwks != "" ? var.oidc_jwks : jsonencode({ keys = [] })

  depends_on = [aws_s3_bucket_policy.oidc]
}

# サムプリントは渡さない。AWS は信頼する CA で証明書を確かめる（S3 の
# 証明書。IAM ユーザーガイド）。
resource "aws_iam_openid_connect_provider" "k3s" {
  count = local.oidc ? 1 : 0

  url            = local.oidc_issuer
  client_id_list = [local.oidc_audience]

  depends_on = [aws_s3_object.oidc_discovery, aws_s3_object.oidc_jwks]
}
