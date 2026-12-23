# kubernetes_auth の 2 つの形を、AWS に
# つながずに plan で確かめる。ポリシーの文書（aws_iam_policy_document）は
# 模擬のプロバイダでは中身が作られないので、信頼ポリシーの条件は実機で
# 確かめる（k3s の検証の手順）。

mock_provider "aws" {
  # 模擬の文書は中身を作らないので、検査を通る空の JSON にする。
  mock_data "aws_iam_policy_document" {
    defaults = { json = "{}" }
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

run "pod_identity_is_the_default" {
  command = plan

  variables {
    cluster_name = "example-cluster"
  }

  assert {
    condition     = length(aws_eks_pod_identity_association.api) == 1
    error_message = "EKS では API の Pod Identity の対応づけを作る"
  }
  assert {
    condition     = length(aws_s3_bucket.oidc) == 0 && length(aws_iam_openid_connect_provider.k3s) == 0
    error_message = "EKS では発行者の置き場と OIDC プロバイダを作らない"
  }
  assert {
    condition     = output.oidc == null
    error_message = "EKS では出力 oidc は null"
  }
}

run "pod_identity_needs_the_cluster" {
  command = plan

  expect_failures = [aws_iam_role.api]
}

run "oidc" {
  command = plan

  variables {
    kubernetes_auth = "oidc"
    oidc_jwks       = "{\"keys\":[{\"kty\":\"RSA\",\"kid\":\"k\",\"n\":\"AQAB\",\"e\":\"AQAB\"}]}"
  }

  assert {
    condition     = length(aws_eks_pod_identity_association.api) == 0
    error_message = "k3s では Pod Identity の対応づけを作らない"
  }
  assert {
    condition     = aws_s3_bucket.oidc[0].bucket == "statecairn-oidc-111122223333-ap-northeast-1"
    error_message = "発行者の置き場のバケットの名前"
  }
  assert {
    condition = (aws_s3_bucket_public_access_block.oidc[0].block_public_acls && aws_s3_bucket_public_access_block.oidc[0].ignore_public_acls &&
    !aws_s3_bucket_public_access_block.oidc[0].block_public_policy)
    error_message = "公開はバケットポリシーだけで、ACL は使わない"
  }
  assert {
    condition     = aws_iam_openid_connect_provider.k3s[0].url == "https://statecairn-oidc-111122223333-ap-northeast-1.s3.ap-northeast-1.amazonaws.com"
    error_message = "OIDC プロバイダの URL はバケットの URL（https、ポートなし）"
  }
  assert {
    condition     = aws_iam_openid_connect_provider.k3s[0].client_id_list == toset(["sts.amazonaws.com"])
    error_message = "audience は sts.amazonaws.com"
  }
  assert {
    condition = (jsondecode(aws_s3_object.oidc_discovery[0].content).issuer == aws_iam_openid_connect_provider.k3s[0].url &&
      jsondecode(aws_s3_object.oidc_discovery[0].content).jwks_uri == "${aws_iam_openid_connect_provider.k3s[0].url}/keys.json" &&
      aws_s3_object.oidc_discovery[0].key == ".well-known/openid-configuration" &&
    jsondecode(aws_s3_object.oidc_discovery[0].content).id_token_signing_alg_values_supported == ["RS256"])
    error_message = "発見ドキュメントの issuer と jwks_uri と置き場所"
  }
  assert {
    condition     = aws_s3_object.oidc_jwks[0].key == "keys.json" && aws_s3_object.oidc_jwks[0].content == var.oidc_jwks
    error_message = "JWKS はそのまま keys.json に置く"
  }
  assert {
    condition     = output.oidc.issuer_host == "statecairn-oidc-111122223333-ap-northeast-1.s3.ap-northeast-1.amazonaws.com" && output.cluster_arn == null
    error_message = "出力 oidc.issuer_host は https:// を除いた URL"
  }
}

# k3s を入れる前の 1 回目の apply: 鍵のない JWKS を
# 置き、発行者の URL は JWKS を渡したときと同じ。
run "oidc_before_k3s" {
  command = plan

  variables {
    kubernetes_auth = "oidc"
  }

  assert {
    condition     = jsondecode(aws_s3_object.oidc_jwks[0].content) == { keys = [] }
    error_message = "JWKS を渡す前は、鍵のない JWKS を置く"
  }
  assert {
    condition     = output.oidc.issuer == "https://statecairn-oidc-111122223333-ap-northeast-1.s3.ap-northeast-1.amazonaws.com"
    error_message = "発行者の URL は JWKS に依らない"
  }
}

run "oidc_jwks_must_be_a_jwks" {
  command = plan

  variables {
    kubernetes_auth = "oidc"
    oidc_jwks       = "{\"not\":\"a jwks\"}"
  }

  expect_failures = [var.oidc_jwks]
}
