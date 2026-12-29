# Run に AWS と Google Cloud の権限を与える

ランナーが plan と apply で使う権限を、Project か Workspace ごとに用意する手順。静的なアクセスキーは使わない。

- AWS（§1）は EKS の Pod Identity を例に書く。k3s での作り方は [k3s.md](../install/k3s.md) §5（`runner-setup`）で、ServiceAccount の名前の決まり方と、ロールに付ける拒否は同じ。
- `statecairn-api` のコマンドは、DB に届く端末で動かす（k3s では `deploy/k3s/admin.sh` を前に付ける）。

## 1. AWS（ランナーの ServiceAccount と IAM ロール）

**IAM ロールの組と Pod Identity の対応づけは、Terraform のモジュール `deploy/terraform/runner-roles` で作れる**（ServiceAccount の名前と権限のポリシーを渡す）。ServiceAccount 自体は Kubernetes で作る。

- ServiceAccount の名前は ID から決まる。Workspace ごとの名前は、DB に届く端末で確かめる。

```sh
statecairn-api runner-service-accounts -workspace ws-…
# ws-… plan  sc-p-<16進>-plan
# ws-… apply sc-p-<16進>-apply
```

- 既定は Project 単位（`sc-p-…`）。Workspace 単位にするときは `statecairn-api set-runner-scope -workspace ws-… -scope workspace`（監査ログに残る）。
- **全部の Workspace の名前を一度に出す**: `statecairn-api runner-service-accounts -organization 名前` は、Workspace ごとに上と同じ行を出す。`-json` を付けると、ServiceAccount の組（plan と apply）ごとの JSON を出す。読むだけのコマンドで、監査ログには残らない。

```sh
statecairn-api runner-service-accounts -organization example-org -json > runner-service-accounts.json
```

```json
{
  "sc-p-<16進>": {
    "project": "team-a",
    "scope": "project",
    "plan": "sc-p-<16進>-plan",
    "apply": "sc-p-<16進>-apply",
    "workspaces": ["app", "network"]
  }
}
```

  - Workspace が 1 つもない Project は出ない。Run を作る Workspace ができてから、ロールが要る。
  - 出力を IaC のリポジトリにコミットし、`runner-roles` の `for_each` に渡す（下の例）。名前と ID のほかに秘密は含まない。
  - 新しい Project を足したら、コマンドを実行し直してから `terraform plan` を見る。ポリシーを書いていない Project があれば plan が失敗するので、漏れが分かる。

```hcl
locals {
  runner_service_accounts = jsondecode(file("${path.module}/runner-service-accounts.json"))
  # Project の名前 → そのランナーの権限。Workspace 単位の組（scope が workspace）に
  # 別の権限を与えるときは、キーを each.key にした別の map を作る。
  runner_policies = {
    "team-a" = {
      plan  = data.aws_iam_policy_document.team_a_plan.json
      apply = data.aws_iam_policy_document.team_a_apply.json
    }
  }
}

module "runner" {
  source   = "../runner-roles"
  for_each = local.runner_service_accounts

  name                  = "statecairn-${each.key}" # ロールは statecairn-<each.key>-plan と -apply
  cluster_name          = "example-cluster"
  cluster_arn           = module.statecairn.cluster_arn
  plan_service_account  = each.value.plan
  apply_service_account = each.value.apply
  plan_policy_json      = local.runner_policies[each.value.project].plan
  apply_policy_json     = local.runner_policies[each.value.project].apply

  statecairn_kms_key_arns = values(module.statecairn.kms_key_arns)
  statecairn_bucket_arns  = values(module.statecairn.bucket_arns)
}
```

  - Project の名前を変えたら、`runner_policies` のキーも変える（ServiceAccount の名前は ID から決まるので変わらない）。
  - Project ごとに書いた `module` のブロック（`deploy/terraform/example` の `runner_team_a` の形）から移すときは、ロールを作り直さないように `moved { from = module.runner_team_a  to = module.runner["sc-p-<16進>"] }` を書く。ロールの名前（`name`）が変わる場合は作り直しになる。その間、その Project の Run は失敗する。
  - k3s（`kubernetes_auth = "oidc"`）では、`name`・`cluster_name`・`cluster_arn` の代わりに `kubernetes_auth`・`role_name_prefix`・`oidc` を渡す（[k3s.md](../install/k3s.md) §5）。
  - ServiceAccount（Kubernetes のオブジェクト）も、同じ一覧の `plan` と `apply` の名前で作る。
- 運用者が IaC で作るもの（statecairn はこれらの権限を持たない）:
  - namespace `statecairn-runners` の ServiceAccount（上の名前）
  - IAM ロール: plan 用は原則として読み取りだけ、apply 用は変更の権限
  - Pod Identity の対応づけ。信頼ポリシーには `aws:RequestTag/kubernetes-namespace`、`kubernetes-service-account`、`eks-cluster-arn` の条件を付ける
  - 推奨: クラスタの外からの利用を拒否する条件（[threat-model.md](../about/threat-model.md) §6.2。条件の組み合わせは検証環境で確かめる）
- `runner-roles` は、両方のロールに statecairn の鍵（`kms:*`）とバケット（`s3:*`）への明示的な拒否を付ける。入力 `statecairn_kms_key_arns`、`statecairn_bucket_arns` に、本体のモジュールの出力 `kms_key_arns`、`bucket_arns` の値を渡す。手でロールを作る場合も同じ拒否を付ける。
- 監視: apply 用ロールの CloudTrail（API が侵害されると任意の `sc-` の ServiceAccount を指定できるため。[threat-model.md](../about/threat-model.md) RR-3）。

## 2. Google Cloud（使う場合）

Google Cloud のリソースを管理する Workspace は、サービスアカウントキーを使わず、statecairn が Run のフェーズごとに署名したトークンを Workload Identity Federation で交換する。**サービスアカウントキーの JSON を Workspace の変数や Terraform の変数に入れない**（`GOOGLE_CREDENTIALS` などの環境変数は登録できない。Terraform の変数は止められないので、レビューで見る）。

1. **署名の鍵**: `deploy/terraform/statecairn` の変数 `gcp_credentials = true` で、KMS の署名用の鍵（RSA_2048）を作る。署名は API のロールだけに許される。出力 `token_kms_key_arn`（または `alias/<接頭辞>-token` の ARN）を ConfigMap の `STATECAIRN_TOKEN_KMS_KEY_ID` に書き、API を再起動する。起動時に公開鍵を読めなければ API は起動しない。
2. **公開鍵の JWKS**: 自分の AWS の認証情報（`kms:GetPublicKey` だけ要る）で公開鍵を取り、JWKS に変換する（statecairn-api は AWS を呼ばない）。

```sh
aws kms get-public-key --key-id <token_kms_key_arn> --query PublicKey --output text > token-key.txt
statecairn-api gcp-jwks < token-key.txt > jwks.json
```

3. **Google の側**（Google Cloud のドキュメント「Configure Workload Identity Federation with other identity providers」で手順を確かめてから行う）:
   - Workload Identity プールと OIDC のプロバイダを作る。発行元（issuer）は `STATECAIRN_PUBLIC_URL`（末尾の `/` なし）。公開鍵は `--jwk-json-path jwks.json` で直接登録する（statecairn は `/.well-known` を公開しない）。
   - 属性の対応づけは少なくとも `google.subject=assertion.sub`。`sub` は `organization:<Organization ID>:project:<Project ID>:workspace:<Workspace ID>:run_phase:<plan|apply>`。ほかに `assertion.statecairn_organization_id`、`statecairn_workspace_id`、`statecairn_run_phase` などを使える。
   - **属性の条件で、必ず Organization の ID を絞る**（例: `assertion.statecairn_organization_id == 'org-…'`）。絞らないと、同じ statecairn のほかの Organization の Run も交換できる。
   - plan 用（読み取りだけ）と apply 用のサービスアカウントを分け、それぞれに、そのフェーズの `sub`（または Workspace とフェーズの属性）を主体とする `roles/iam.workloadIdentityUser` を付ける。plan 用のサービスアカウントには、PR からの plan も使うことを前提に、書き込みの権限を与えない。
4. **statecairn の設定**: DB に届く端末から、Workspace（または Project）に設定する（監査ログに残る）。

```sh
statecairn-api set-gcp-credentials -workspace ws-… \
  -provider projects/<番号>/locations/global/workloadIdentityPools/<プール>/providers/<プロバイダ> \
  -plan-service-account <plan 用>@<プロジェクト>.iam.gserviceaccount.com \
  -apply-service-account <apply 用>@<プロジェクト>.iam.gserviceaccount.com
statecairn-api list-gcp-credentials -organization 名前
```

   - プロバイダで「許可する audience」を設定した場合は `-audience` に同じ値を渡す（省略時はプロバイダのリソース名）。
   - 構成の `provider "google"` には `credentials` を書かず、`project` と `region` だけを書く。ランナーが `GOOGLE_APPLICATION_CREDENTIALS` で認証情報を渡す。
5. **鍵の入れ替え**: KMS の新しい鍵を作り、新旧の公開鍵の 2 行を `gcp-jwks` に渡して登録し直してから、`STATECAIRN_TOKEN_KMS_KEY_ID` を新しい鍵にする。動いている Run が終わったら、新しい鍵だけで登録し直す。
6. **監査**: トークンの発行は `gcp.token`（Run、フェーズ、`sub`、audience、サービスアカウント、`jti`、期限）。Google の側の監査ログ（STS とサービスアカウントの借用）と `jti` で突き合わせられる。
