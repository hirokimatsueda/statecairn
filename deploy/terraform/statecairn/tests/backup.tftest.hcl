# k3s の DB のバックアップのバケットとロール
# を、AWS につながずに確かめる。ポリシーの文書の JSON は模擬の
# プロバイダでは作られないので、文書に渡す文（statement）と locals を見る。
# 権限そのものは実機で確かめる。

mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
  }
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::111122223333:role/mock" }
  }
  mock_resource "aws_kms_key" {
    defaults = { arn = "arn:aws:kms:ap-northeast-1:111122223333:key/00000000-0000-0000-0000-000000000000" }
  }
  mock_resource "aws_s3_bucket" {
    defaults = { arn = "arn:aws:s3:::mock-bucket" }
  }
  override_data {
    target = data.aws_caller_identity.current
    values = { account_id = "111122223333" }
  }
  override_data {
    target = data.aws_region.current
    values = { region = "ap-northeast-1" }
  }
  override_data {
    target = data.aws_partition.current
    values = { partition = "aws" }
  }
}

variables {
  break_glass_arns = ["arn:aws:iam::111122223333:role/statecairn-break-glass"]
}

run "no_backup_on_eks" {
  command = apply

  variables {
    cluster_name = "example-cluster"
  }

  assert {
    condition     = length(aws_s3_bucket.backup) == 0 && length(aws_iam_role.backup) == 0 && length(aws_iam_role.restore) == 0
    error_message = "EKS ではバックアップのバケットとロールを作らない（RDS のバックアップを使う）"
  }
  assert {
    condition     = output.backup == null && output.restore == null && !contains(keys(output.bucket_arns), "backup")
    error_message = "EKS では出力 backup と restore は null で、bucket_arns に backup はない"
  }
  assert {
    condition     = !contains(local.key_policy_kinds["state"], "db-backup")
    error_message = "EKS の鍵ポリシーは db-backup を許さない"
  }
}

run "db_restore_needs_k3s" {
  command = plan

  variables {
    cluster_name = "example-cluster"
    db_restore   = true
  }

  expect_failures = [var.db_restore]
}

run "backup_on_k3s" {
  command = apply

  variables {
    kubernetes_auth = "oidc"
  }

  assert {
    condition     = aws_s3_bucket.backup[0].bucket == "statecairn-backup-111122223333-ap-northeast-1"
    error_message = "バックアップ用バケットの名前"
  }
  assert {
    condition = (aws_s3_bucket_public_access_block.backup[0].block_public_acls && aws_s3_bucket_public_access_block.backup[0].block_public_policy &&
    aws_s3_bucket_public_access_block.backup[0].ignore_public_acls && aws_s3_bucket_public_access_block.backup[0].restrict_public_buckets)
    error_message = "バックアップ用バケットは公開しない"
  }
  assert {
    condition     = aws_s3_bucket_versioning.backup[0].versioning_configuration[0].status == "Enabled"
    error_message = "上書きされても前の版が残るように、バージョニングを有効にする"
  }
  assert {
    condition = (aws_s3_bucket_lifecycle_configuration.backup[0].rule[0].expiration[0].days == 35 &&
    aws_s3_bucket_lifecycle_configuration.backup[0].rule[0].noncurrent_version_expiration[0].noncurrent_days == 35)
    error_message = "保持は既定で 35 日"
  }
  assert {
    condition     = length(aws_iam_role.backup) == 1 && length(aws_iam_role.restore) == 0
    error_message = "バックアップのロールはいつもあり、戻す用のロールは db_restore のときだけ"
  }
  assert {
    condition     = local.trusted_service_accounts["backup"] == "statecairn-backup" && !contains(keys(local.trusted_service_accounts), "restore")
    error_message = "バックアップの ServiceAccount だけを信頼する"
  }
  # バックアップのロールは、書くこととデータキーを作ることだけ。
  assert {
    condition     = toset(flatten([for s in data.aws_iam_policy_document.backup[0].statement : s.actions])) == toset(["s3:PutObject", "kms:GenerateDataKey"])
    error_message = "バックアップのロールは s3:PutObject と kms:GenerateDataKey だけを持つ"
  }
  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.backup[0].statement : contains(s.actions, "kms:GenerateDataKey") ? anytrue([
        for c in s.condition : c.variable == "kms:EncryptionContext:sc-kind" && toset(c.values) == toset(["db-backup"])
      ]) : true
    ])
    error_message = "バックアップのロールのデータキーは db-backup の種類だけ"
  }
  # API はバックアップを開けない。鍵ポリシーだけが db-backup を許す。
  assert {
    condition     = contains(local.key_policy_kinds["state"], "db-backup") && !contains(local.keys["state"].kinds, "db-backup")
    error_message = "db-backup は鍵ポリシーにだけ足し、API のロールの種類には入れない"
  }
  assert {
    condition = !contains(flatten([
      for s in data.aws_iam_policy_document.api.statement : [for c in s.condition : c.values]
    ]), "db-backup")
    error_message = "API のロールのポリシーに db-backup が出てこない"
  }
  assert {
    condition     = output.backup.bucket == aws_s3_bucket.backup[0].id && output.backup.service_account == "statecairn-backup" && output.restore == null
    error_message = "出力 backup に CronJob の値が出る"
  }
  assert {
    condition     = output.bucket_arns["backup"] == aws_s3_bucket.backup[0].arn
    error_message = "ランナーのロールから拒否するように、bucket_arns に backup を入れる"
  }
}

run "restore_on_k3s" {
  command = apply

  variables {
    kubernetes_auth = "oidc"
    db_restore      = true
  }

  assert {
    condition     = length(aws_iam_role.restore) == 1 && local.trusted_service_accounts["restore"] == "statecairn-restore"
    error_message = "db_restore のときは戻す用のロールを作る"
  }
  assert {
    condition     = toset(flatten([for s in data.aws_iam_policy_document.restore[0].statement : s.actions])) == toset(["s3:ListBucket", "s3:GetObject", "kms:Decrypt"])
    error_message = "戻す用のロールは一覧、読み、復号だけを持つ"
  }
  assert {
    condition = alltrue([
      for s in data.aws_iam_policy_document.restore[0].statement : contains(s.actions, "kms:Decrypt") ? anytrue([
        for c in s.condition : c.variable == "kms:EncryptionContext:sc-kind" && toset(c.values) == toset(["db-backup"])
      ]) : true
    ])
    error_message = "戻す用のロールの復号は db-backup の種類だけ"
  }
  assert {
    condition     = output.restore.service_account == "statecairn-restore"
    error_message = "出力 restore に戻すジョブの値が出る"
  }
}

run "restore_with_the_backup_service_account" {
  command = plan

  variables {
    kubernetes_auth         = "oidc"
    db_restore              = true
    restore_service_account = "statecairn-backup"
  }

  expect_failures = [var.restore_service_account]
}

run "backup_with_the_api_service_account" {
  command = plan

  variables {
    kubernetes_auth        = "oidc"
    backup_service_account = "statecairn-api"
  }

  expect_failures = [var.backup_service_account]
}
