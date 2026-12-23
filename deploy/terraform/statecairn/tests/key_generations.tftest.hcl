# 鍵の世代と、鍵の入れ替えのジョブのロールを、AWS につながずに確かめる。ポリシーの文書の中身は模擬の
# プロバイダでは作られないので、権限そのものは実機で確かめる（§10）。

mock_provider "aws" {
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
  }
  # apply では、ARN を検査する属性（Pod Identity の対応づけの role_arn）に
  # 模擬の値が入るので、ARN の形にする。
  mock_resource "aws_iam_role" {
    defaults = { arn = "arn:aws:iam::111122223333:role/mock" }
  }
  mock_resource "aws_kms_key" {
    defaults = { arn = "arn:aws:kms:ap-northeast-1:111122223333:key/00000000-0000-0000-0000-000000000000" }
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
  cluster_name     = "example-cluster"
  break_glass_arns = ["arn:aws:iam::111122223333:role/statecairn-break-glass"]
}

run "one_generation_by_default" {
  command = apply

  assert {
    condition     = toset(keys(aws_kms_key.this)) == toset(["state-1", "secrets-1"])
    error_message = "既定では鍵ごとに 1 世代"
  }
  assert {
    condition     = aws_kms_alias.this["state"].target_key_id == aws_kms_key.this["state-1"].key_id
    error_message = "別名は current の世代を指す"
  }
  assert {
    condition     = length(aws_iam_role.rewrap) == 0 && output.rewrap == null
    error_message = "rewrap_job がなければジョブのロールを作らない"
  }
}

run "new_generation_and_job" {
  command = apply

  variables {
    key_generations = {
      state   = { "1" = "old", "2" = "current" }
      secrets = { "1" = "current" }
    }
    rewrap_job = { key = "state", from = "1", to = "2" }
  }

  assert {
    condition     = aws_kms_alias.this["state"].target_key_id == aws_kms_key.this["state-2"].key_id
    error_message = "別名は新しい世代を指す"
  }
  assert {
    condition     = aws_kms_key.this["state-1"].is_enabled && aws_kms_key.this["state-2"].is_enabled
    error_message = "付け替えの間、古い世代は有効のまま"
  }
  assert {
    condition     = length(aws_iam_role.rewrap) == 1 && length(aws_eks_pod_identity_association.rewrap) == 1
    error_message = "EKS ではジョブのロールと Pod Identity の対応づけを作る"
  }
  assert {
    condition     = aws_eks_pod_identity_association.rewrap[0].service_account == "statecairn-rewrap"
    error_message = "ジョブの ServiceAccount に対応づける"
  }
  assert {
    condition     = output.rewrap.from_key_arn == aws_kms_key.this["state-1"].arn && output.rewrap.to_key_arn == aws_kms_key.this["state-2"].arn
    error_message = "出力 rewrap は古い鍵と新しい鍵の ARN"
  }
  assert {
    condition     = length(output.kms_key_arns) == 3
    error_message = "kms_key_arns は全世代の鍵（ランナーのロールで全部を拒否する）"
  }
}

run "old_generation_disabled" {
  command = apply

  variables {
    key_generations = {
      state   = { "1" = "disabled", "2" = "current" }
      secrets = { "1" = "current" }
    }
  }

  assert {
    condition     = !aws_kms_key.this["state-1"].is_enabled && aws_kms_key.this["state-2"].is_enabled
    error_message = "disabled の世代は無効にする"
  }
}

run "job_on_k3s" {
  command = plan

  variables {
    kubernetes_auth = "oidc"
    key_generations = {
      state   = { "1" = "current" }
      secrets = { "1" = "old", "2" = "current" }
    }
    rewrap_job = { key = "secrets", from = "1", to = "2" }
  }

  assert {
    condition     = length(aws_iam_role.rewrap) == 1 && length(aws_eks_pod_identity_association.rewrap) == 0
    error_message = "k3s ではジョブのロールを web identity で引き受ける（Pod Identity の対応づけは作らない）"
  }
}

run "two_current_generations" {
  command = plan

  variables {
    key_generations = {
      state   = { "1" = "current", "2" = "current" }
      secrets = { "1" = "current" }
    }
  }

  expect_failures = [var.key_generations]
}

run "unknown_status" {
  command = plan

  variables {
    key_generations = {
      state   = { "1" = "retired", "2" = "current" }
      secrets = { "1" = "current" }
    }
  }

  expect_failures = [var.key_generations]
}

run "job_from_the_current_key" {
  command = plan

  variables {
    key_generations = {
      state   = { "1" = "old", "2" = "current" }
      secrets = { "1" = "current" }
    }
    rewrap_job = { key = "state", from = "2", to = "1" }
  }

  expect_failures = [var.rewrap_job]
}

run "job_from_a_disabled_key" {
  command = plan

  variables {
    key_generations = {
      state   = { "1" = "disabled", "2" = "current" }
      secrets = { "1" = "current" }
    }
    rewrap_job = { key = "state", from = "1", to = "2" }
  }

  expect_failures = [var.rewrap_job]
}

run "deleted_generation" {
  command = apply

  variables {
    key_generations = {
      state   = { "1" = "deleted", "2" = "current" }
      secrets = { "1" = "current" }
    }
  }

  assert {
    condition     = toset(keys(aws_kms_key.this)) == toset(["state-2", "secrets-1"])
    error_message = "deleted の世代は鍵を持たない（削除が予約される）"
  }
}

# 世代を一覧から外すと鍵が消えるので、外せない。
run "generation_left_out" {
  command = plan

  variables {
    key_generations = {
      state   = { "2" = "current" }
      secrets = { "1" = "current" }
    }
  }

  expect_failures = [var.key_generations]
}

run "generation_misspelt" {
  command = plan

  variables {
    key_generations = {
      state   = { "01" = "old", "2" = "current" }
      secrets = { "1" = "current" }
    }
  }

  expect_failures = [var.key_generations]
}

run "current_is_not_the_newest" {
  command = plan

  variables {
    key_generations = {
      state   = { "1" = "current", "2" = "old" }
      secrets = { "1" = "current" }
    }
  }

  expect_failures = [var.key_generations]
}

# API の ServiceAccount では、API の Pod がジョブのロールを引き受けられる。
run "job_with_the_api_service_account" {
  command = plan

  variables {
    rewrap_service_account = "statecairn-api"
  }

  expect_failures = [var.rewrap_service_account]
}

# API のロールは、current と old の世代以外の鍵での暗号と復号を拒否する。
# 文書の中身は模擬なので、拒否の対象と
# アクションの元になる値を確かめる。
run "api_denies_other_keys" {
  command = plan

  variables {
    key_generations = {
      state   = { "1" = "disabled", "2" = "old", "3" = "current" }
      secrets = { "1" = "deleted", "2" = "current" }
    }
  }

  assert {
    condition     = join(",", local.api_kms_keys) == "secrets-2,state-2,state-3"
    error_message = "使える鍵は current と old の世代だけ（disabled と deleted は拒否）"
  }
  assert {
    condition     = !contains(local.api_denied_kms_actions, "kms:Sign") && !contains(local.api_denied_kms_actions, "kms:GetPublicKey")
    error_message = "Run のトークンの鍵の署名は拒否しない"
  }
  assert {
    condition     = contains(local.api_denied_kms_actions, "kms:Decrypt") && contains(local.api_denied_kms_actions, "kms:GenerateDataKey*")
    error_message = "API が使う Decrypt と GenerateDataKey を拒否の対象にする"
  }
}
