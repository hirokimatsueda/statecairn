# ランナーのロールの 2 つの形を、AWS に
# つながずに plan で確かめる。信頼ポリシーの条件は実機で確かめる。

mock_provider "aws" {
  # 模擬の文書は中身を作らないので、検査を通る空の JSON にする。
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
  }
}

variables {
  plan_service_account    = "sc-p-0123456789abcdef0123456789abcdef-plan"
  apply_service_account   = "sc-p-0123456789abcdef0123456789abcdef-apply"
  plan_policy_json        = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
  apply_policy_json       = "{\"Version\":\"2012-10-17\",\"Statement\":[]}"
  statecairn_kms_key_arns = ["arn:aws:kms:ap-northeast-1:111122223333:key/00000000-0000-0000-0000-000000000000"]
  statecairn_bucket_arns  = ["arn:aws:s3:::statecairn-state-111122223333-ap-northeast-1"]
}

run "pod_identity" {
  command = plan

  variables {
    name         = "statecairn-team-a"
    cluster_name = "example-cluster"
    cluster_arn  = "arn:aws:eks:ap-northeast-1:111122223333:cluster/example-cluster"
  }

  assert {
    condition     = aws_iam_role.this["plan"].name == "statecairn-team-a-plan" && aws_iam_role.this["apply"].name == "statecairn-team-a-apply"
    error_message = "EKS ではロールは <name>-<フェーズ>"
  }
  assert {
    condition     = length(aws_eks_pod_identity_association.this) == 2
    error_message = "EKS では Pod Identity の対応づけを作る"
  }
}

run "pod_identity_needs_the_cluster" {
  command = plan

  expect_failures = [aws_iam_role.this["plan"], aws_iam_role.this["apply"]]
}

run "oidc" {
  command = plan

  variables {
    kubernetes_auth  = "oidc"
    role_name_prefix = "sc-runner-"
    oidc = {
      provider_arn = "arn:aws:iam::111122223333:oidc-provider/statecairn-oidc-111122223333-ap-northeast-1.s3.ap-northeast-1.amazonaws.com"
      issuer_host  = "statecairn-oidc-111122223333-ap-northeast-1.s3.ap-northeast-1.amazonaws.com"
    }
  }

  assert {
    condition     = aws_iam_role.this["plan"].name == "sc-runner-sc-p-0123456789abcdef0123456789abcdef-plan"
    error_message = "k3s ではロールは <role_name_prefix><ServiceAccount 名>"
  }
  assert {
    condition     = length(aws_iam_role.this["apply"].name) <= 64
    error_message = "ロール名は 64 文字まで"
  }
  assert {
    condition     = length(aws_eks_pod_identity_association.this) == 0
    error_message = "k3s では Pod Identity の対応づけを作らない"
  }
}

run "role_name_prefix_is_short" {
  command = plan

  variables {
    kubernetes_auth  = "oidc"
    role_name_prefix = "a-role-name-prefix-of-22"
    oidc = {
      provider_arn = "arn:aws:iam::111122223333:oidc-provider/example.com"
      issuer_host  = "example.com"
    }
  }

  expect_failures = [var.role_name_prefix]
}
