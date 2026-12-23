# statecairn の AWS の準備。本番と同じモジュールを
# 使う。

module "statecairn" {
  source = "../../../terraform/statecairn"

  name_prefix  = var.name
  cluster_name = aws_eks_cluster.this.name
  # 監査ログ用バケットは Object Lock の保持が過ぎるまで消せないので最短にする
  # （destroy は2段階。README §4）。
  audit_retention_days = 1
  break_glass_arns     = var.break_glass_arns
}

# イメージ（運用手順書 §5）。ダイジェストで指定するので、タグの上書きは禁止。
resource "aws_ecr_repository" "this" {
  for_each = toset(["statecairn-api", "statecairn-runner"])

  name                 = "${var.name}/${each.value}"
  image_tag_mutability = "IMMUTABLE"
  force_delete         = true
}

# probesが読み書きする検証用のバケット。statecairn の
# バケットとは別。
resource "aws_s3_bucket" "probe" {
  bucket        = "${var.name}-probe-${data.aws_caller_identity.current.account_id}-${var.region}"
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "probe" {
  bucket                  = aws_s3_bucket.probe.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

# ランナーのロール（runner-roles）。ServiceAccount の名前は Project の ID から
# 決まるので、当日 Project を作った後に変数で渡して2回目の apply をする。
locals {
  runner_roles = var.plan_service_account != "" && var.apply_service_account != ""
}

data "aws_iam_policy_document" "runner_plan" {
  statement {
    actions   = ["s3:ListBucket"]
    resources = [aws_s3_bucket.probe.arn]
  }
  statement {
    actions   = ["s3:GetObject", "s3:GetObjectTagging"]
    resources = ["${aws_s3_bucket.probe.arn}/*"]
  }
}

# の確認のため、わざと広い権限を付ける。statecairn の鍵とバケットは、
# 鍵ポリシー・バケットポリシー・runner-roles の拒否で守られるはず。
data "aws_iam_policy_document" "runner_apply" {
  statement {
    actions   = ["kms:*", "s3:*"]
    resources = ["*"]
  }
}

module "runner_roles" {
  source = "../../../terraform/runner-roles"
  count  = local.runner_roles ? 1 : 0

  name                  = "${var.name}-runner"
  cluster_name          = aws_eks_cluster.this.name
  cluster_arn           = module.statecairn.cluster_arn
  plan_service_account  = var.plan_service_account
  apply_service_account = var.apply_service_account
  plan_policy_json      = data.aws_iam_policy_document.runner_plan.json
  apply_policy_json     = data.aws_iam_policy_document.runner_apply.json

  statecairn_kms_key_arns = values(module.statecairn.kms_key_arns)
  statecairn_bucket_arns  = values(module.statecairn.bucket_arns)
}
