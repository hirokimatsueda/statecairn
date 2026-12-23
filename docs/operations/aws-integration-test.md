# AWS の結合テスト（KMS と S3）の実行手順

`internal/awsapi` が実際の KMS と S3 を呼べることを、手元の一時的な認証情報で確かめる。

- EKS は使わない。CI でも動かさない（CI に AWS の権限を持たせないため）。
- テストは `-tags awsint` のときだけコンパイルされる。
- リソースは `deploy/verify/aws-int/`（Terraform）で作り、テストが終わったら壊す。

## 1. 料金（2026-11-23 に AWS の公式ページで確認）

| もの | 料金 | 出典 |
|---|---|---|
| KMS の鍵 | 1つ月 $1。時間単位で日割り（1日なら約 $0.03）。**削除待ちの間は課金されない** | KMS pricing |
| KMS の要求 | 全 Region の合計で月 20,000 件まで無料。テストの要求は数件 | KMS pricing |
| S3 | テストは 100 KiB を書いてすぐ消す。保存と要求の料金は無視できる大きさ（GET は 1,000 件あたり $0.0004。DELETE は無料） | S3 pricing |
| IAM Identity Center | 追加料金なし（"offered at no extra charge"） | IAM Identity Center FAQ |

**テストの日に作って、その日のうちに `terraform destroy` すれば、数セント程度で済む。** 鍵は destroy すると7日間の削除待ちになるが、その間は課金されない。

## 2. 一時的な認証情報の用意

テストは、セッショントークンのない長期のアクセスキーでは失敗する。次のどちらかで一時的な認証情報を得る。Terraform の実行（リソースの作成）にも同じ認証情報を使える。

### (a) すでに IAM ユーザーのアクセスキーで AWS CLI を使っている場合（追加の準備なし）

STS の `GetSessionToken` で、1時間有効な一時的な認証情報に替える。

```
read -r AK SK ST <<< "$(aws sts get-session-token --duration-seconds 3600 \
  --query 'Credentials.[AccessKeyId,SecretAccessKey,SessionToken]' --output text)"
export AWS_ACCESS_KEY_ID="$AK" AWS_SECRET_ACCESS_KEY="$SK" AWS_SESSION_TOKEN="$ST"
unset AK SK ST
```

### (b) IAM Identity Center を使う場合（長期のアクセスキーを手元に置かない。推奨）

1. AWS のコンソールで IAM Identity Center を有効にし、自分のユーザーを作る。
   - FAQ によると、アカウントへのアクセスを Identity Center で管理するには AWS Organizations（すべての機能）が要る。初めての場合は、コンソールの案内に従う。
2. 権限セット（例: `AdministratorAccess`）を作り、自分のユーザーとアカウントに割り当てる。
3. 手元で `aws configure sso` を実行してプロファイルを作り、`aws sso login --profile <名前>` でログインする。
4. 環境変数に書き出す: `eval "$(aws configure export-credentials --profile <名前> --format env)"`
   - FAQ によると、CLI 用の認証情報は 60 分有効。期限が切れたら 3. と 4. をやり直す。

管理者以外の権限セットでテストする場合は、Terraform の出力 `test_permissions_policy`（最小権限の JSON）を、その権限セットのインラインポリシーに付ける。リソースの作成と削除には、KMS と S3 の管理権限が別に要る。

## 3. リソースの作成

```
cd deploy/verify/aws-int
terraform init
terraform apply          # 既定の Region は ap-northeast-1。-var region=... で変えられる
eval "$(terraform output -raw env)"
cd ../../..
```

作るもの:
- KMS の対称鍵1つ（`alias/statecairn-int`、自動ローテーションあり）
- S3 バケット1つ。名前は `statecairn-int-<アカウント ID>-<Region>`。設定は次のとおり。
  - パブリックアクセスをすべてブロックする
  - TLS 以外を拒否する
  - SSE-S3 で暗号化する
  - `statecairn-int/` を1日で自動削除する

IAM のロールや権限セットは変更しない。State（アカウント ID を含む）は手元にだけ置き、コミットしない（`.gitignore` 済み）。

### 3.1 監査ログの書き出し先（Object Lock）も確かめる場合

`terraform apply -var audit_bucket=true` で、次のバケットも作る。

- 名前は `statecairn-int-audit-<アカウント ID>-<Region>`。
- Object Lock を有効にし（バージョニングも有効）、既定の保持をコンプライアンスモードで **1日** にする。
- パブリックアクセスのブロックと SSE-S3 は、上のバケットと同じ。

**注意**: コンプライアンスモードでは、保持期間中の版を root を含めだれも消せない（S3 ユーザーガイド「Locking objects with Object Lock」）。

- テストで書いたオブジェクト（数十バイト）が1日残る。
- その間、このバケットの `terraform destroy` は失敗する。翌日以降にもう一度 `terraform destroy -var audit_bucket=true` を実行する。
- 料金は保存の分だけで、無視できる大きさ。

## 4. 実行

```
go test -tags awsint -count=1 -v -run Integration ./internal/awsapi/
```

## 5. 確かめること

| テスト | 内容 |
|---|---|
| `TestIntegrationKMS` | データキーを作り、同じ暗号化コンテキストで復号すると同じ鍵に戻る。別のオブジェクトの暗号化コンテキストでは `InvalidCiphertextException` で失敗する（threat-model T-3） |
| `TestIntegrationS3` | 100 KiB の乱数を Put し、Get で同じものが返る。Delete した後の Get が `ErrNotFound` になる（`s3:ListBucket` がないと 403 になる。S3 API リファレンス「GetObject」） |
| `TestIntegrationAuditBucketObjectLock`（3.1 のバケットがある場合だけ。`STATECAIRN_TEST_AUDIT_BUCKET`） | `CheckComplianceLock` がバケットの設定を受け入れる。Put が Object Lock のバケットに受け付けられ（`Content-MD5` 付き）、コンプライアンスモードの保持が付く。版を指定した削除が 403 で拒否される（threat-model T5） |

## 6. 後片付けと記録

```
cd deploy/verify/aws-int && terraform destroy
```

- 実行した日、Go と SDK の版、結果（PASS / FAIL）を PR に書く。
- 鍵の ARN、バケット名、アカウント ID はリポジトリに書かない。ログを貼る場合は `<ACCOUNT>`、`<BUCKET>`、`<KEY>` に置き換える。
