# 運用者向け: 環境変数の一覧

statecairn が読む `STATECAIRN_*` の環境変数の一覧。設定の仕方は [kubernetes.md](../install/kubernetes.md)（EKS）と [k3s.md](../install/k3s.md)。

- この一覧とコードで名前が揃っていることは、テスト（`internal/envcheck`）で確かめている。コードに変数を足したら、ここにも足す。
- 秘密（パスワード、鍵、webhook の URL）は、値でなくファイルの場所で渡す（Kubernetes の Secret をマウントする）。例外は `STATECAIRN_DATABASE_URL` で、Secret から環境変数に入れる。
- 「一組」とある変数は、全部を設定するか、全部を空にする。一部だけだと起動時に止まる。
- 既定の欄が「なし」のものは、設定しないとその機能が使えない。そのときの挙動は「意味」の欄に書いた。

<!-- environment variables begin -->

## 1. API サーバー（`statecairn-api serve`）の基本

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_DATABASE_URL` | なし（必須） | Postgres の接続文字列。`serve` と管理コマンドはアプリケーションのロールで、`migrate` はマイグレーション用のロールで、`sync-tool-versions` は `statecairn_toolsync` のメンバーでつなぐ。`serve` は Pod ごとに最大 16 本でつなぐ（CPU が 16 より多ければその数。`pool_max_conns` で増やせるが、16 より減らせない） |
| `STATECAIRN_PUBLIC_URL` | なし（必須） | 利用者が開く URL（`https://…`）。UI は、この origin からの変更の要求だけを受ける |
| `STATECAIRN_LISTEN_ADDR` | `:8080` | API が待ち受けるアドレス |
| `STATECAIRN_TLS_CERT_FILE` | なし | API の TLS の証明書。鍵と一組。なければ平文の HTTP で待ち受ける（TLS はロードバランサで終える） |
| `STATECAIRN_TLS_KEY_FILE` | なし | API の TLS の秘密鍵。証明書と一組 |
| `STATECAIRN_TRUSTED_PROXY_CIDRS` | なし | 信頼するプロキシのアドレス範囲（CIDR のカンマ区切り）。接続元がこの範囲にあるときだけ `X-Forwarded-For` を読む。全体を含む範囲（`0.0.0.0/0`）は受け付けない |

## 2. GitHub でのサインイン（一組）

4 つとも設定するか、どれも設定しない。なければ UI にサインインできない。

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_GITHUB_CLIENT_ID` | なし | GitHub App の Client ID |
| `STATECAIRN_GITHUB_CLIENT_SECRET_FILE` | なし | GitHub App の client secret のファイル |
| `STATECAIRN_GITHUB_PRIVATE_KEY_FILE` | なし | GitHub App の秘密鍵（PEM）のファイル |
| `STATECAIRN_GITHUB_ALLOWED_ORGS` | なし | サインインを許す GitHub の組織。`login:id` のカンマ区切り |

## 3. GitHub との連携（webhook）

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_GITHUB_WEBHOOK_SECRET_FILE` | なし | GitHub App の webhook secret のファイル。§2 とランナー（§7）の設定が要る。なければ `/webhooks/github` を受けない |
| `STATECAIRN_GITHUB_PROJECT_APPS_FILE` | なし | Project ごとの GitHub App（名前 → Client ID・秘密鍵・webhook secret）のファイル。webhook の設定が要る |
| `STATECAIRN_GITHUB_RUN_CREATE_PER_MINUTE` | `30` | GitHub のイベントから作る Run の、リポジトリごと 1 分あたりの上限。`0` で上限なし |

## 4. AWS（State、鍵、監査ログ）

AWS の認証情報は、EKS では Pod Identity、k3s では ServiceAccount のトークンによる web identity から得る（静的なアクセスキーは読まない）。

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_AWS_REGION` | なし | AWS のリージョン。State の保管の一組（下の 2 つと） |
| `STATECAIRN_STATE_BUCKET` | なし | State と構成ファイルを置く S3 バケット。一組。なければ State の API は 503 を返す |
| `STATECAIRN_STATE_KMS_KEY_ID` | なし | State のエンベロープ暗号化の KMS 鍵。一組 |
| `STATECAIRN_SECRETS_KMS_KEY_ID` | なし | 変数（Workspace の変数、Run の変数）を包む KMS 鍵。State の保管の設定が要る。なければ、変数の API と、変数付きの Run の作成は 503 を返す |
| `STATECAIRN_TOKEN_KMS_KEY_ID` | なし | Google Cloud の資格情報と交換するトークンに署名する、非対称の KMS 鍵。リージョンが要る。なければ、Google Cloud の設定のある Workspace の Run は失敗する |
| `STATECAIRN_AUDIT_BUCKET` | なし | 監査ログを書き出す S3 バケット（Object Lock のコンプライアンスモード）。リージョンが要る。なければ書き出さない |

## 5. 通知

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_SLACK_WEBHOOKS_FILE` | なし | Slack の incoming webhook のファイル（宛先の名前 → URL の JSON）。なければ通知を送らない |

## 6. 構成ファイルと Run の上限

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_CONFIG_MAX_COMPRESSED_BYTES` | `67108864`（64 MiB） | 上げる構成ファイル（tar.gz）の大きさの上限。64 MiB を超えられない |
| `STATECAIRN_CONFIG_MAX_UNCOMPRESSED_BYTES` | `268435456`（256 MiB） | 展開した後の大きさの上限。4 GiB を超えられない |
| `STATECAIRN_MAX_CONCURRENT_RUNS` | `10` | 同時に動かすフェーズ（Workspace を握る Run の plan と apply）の数。1〜1000 |
| `STATECAIRN_MAX_CONCURRENT_SPECULATIVE` | `5` | 同時に動かす、plan だけの Run と saved plan の Run の plan の数。1〜1000 |
| `STATECAIRN_RUN_CREATE_PER_MINUTE` | `30` | 主体ごと 1 分あたりに作れる Run の数。`0` で上限なし |
| `STATECAIRN_CONFIG_VERSION_CREATE_PER_MINUTE` | `60` | 主体ごと 1 分あたりに作れる構成ファイルの版の数。`0` で上限なし |
| `STATECAIRN_CONFIG_VERSION_RETENTION` | `720h` | 構成ファイルを S3 から消すまでの期間（Go の duration。1h 以上） |
| `STATECAIRN_CONFIG_VERSION_KEEP_APPLIED` | `10` | 期間にかかわらず残す、apply した構成ファイルの数（Workspace ごと）。`0` で残さない |

## 7. ランナー（Run を Kubernetes の Job で動かす）

最初の 5 つは一組。なければ Run を動かさず、Run の作成は 503 を返す。State の保管の設定（§4）が要る。

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_RUNNER_IMAGE` | なし | ランナーのイメージ。ダイジェストで指定する（`…@sha256:…`。タグだけでは起動時に止まる） |
| `STATECAIRN_RUNNER_API_URL` | なし | ランナーがつなぐ、ランナー用 API の URL |
| `STATECAIRN_RUNNER_API_TLS_CERT_FILE` | なし | ランナー用 API の TLS の証明書 |
| `STATECAIRN_RUNNER_API_TLS_KEY_FILE` | なし | ランナー用 API の TLS の秘密鍵 |
| `STATECAIRN_RUNNER_CA_CONFIGMAP` | なし | ランナーが信頼する CA を入れた ConfigMap の名前 |
| `STATECAIRN_RUNNER_NAMESPACE` | `statecairn-runners` | ランナーの Job を作る namespace |
| `STATECAIRN_RUNNER_API_LISTEN_ADDR` | `:8443` | ランナー用 API が待ち受けるアドレス（TLS だけ） |
| `STATECAIRN_RUNNER_ROLE_ARN_PREFIX` | なし | k3s で、ランナーのロールの ARN のうち ServiceAccount の名前の前まで。設定すると、ランナーの Pod は web identity で AWS の資格情報を得る |
| `STATECAIRN_RUNNER_SINGLE_NODE` | `false` | `true` で、フェーズごとのノードの分離なしに 1 つのノードで動かす（k3s） |

## 8. terraform の版の登録（`statecairn-api sync-tool-versions`）

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_TERRAFORM_VERSIONS` | なし（必須） | 登録する terraform の版のカンマ区切り。最初のものが新しい Workspace の既定になる |
| `STATECAIRN_TOOL_OS_ARCH` | `linux_amd64,linux_arm64` | 登録するプラットフォーム |
| `STATECAIRN_TOOL_BASE_URL` | `https://releases.hashicorp.com` | `SHA256SUMS` とその署名を取る場所 |
| `STATECAIRN_TOOL_DOWNLOAD_BASE_URL` | `STATECAIRN_TOOL_BASE_URL` と同じ | ランナーが本体をダウンロードする場所（ミラーを使うとき） |

## 9. DB のバックアップ（`statecairn-api backup-db`、`restore-db-fetch`）

`STATECAIRN_AWS_REGION` と `STATECAIRN_STATE_KMS_KEY_ID` も読む。

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_BACKUP_BUCKET` | なし（必須） | バックアップを置く S3 バケット。State のバケットとは別にする |

## 10. ランナーの Pod（API が Job に設定する）

運用者は設定しない。`statecairn-runner` が読む。

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_RUNNER_API` | なし（必須） | ランナー用 API の URL |
| `STATECAIRN_RUNNER_TOKEN_FILE` | `/var/run/secrets/statecairn/token` | ランナーが示すトークンのファイル |
| `STATECAIRN_RUNNER_CA_FILE` | なし | システムの CA に加えて信頼する証明書（PEM） |
| `STATECAIRN_RUNNER_WORK_DIR` | `/work` | 作業するディレクトリ |

## 11. テスト

| 名前 | 既定 | 意味 |
|---|---|---|
| `STATECAIRN_TEST_DATABASE_URL` | なし | DB を使うテストがつなぐ、管理者の接続文字列。なければそのテストを飛ばす（`CI` が設定されていれば失敗にする） |

<!-- environment variables end -->

## 12. statecairn の外から入る環境変数

次は Kubernetes や EKS が Pod に設定するもので、運用者は設定しない。statecairn はこれを読むだけ。

- `KUBERNETES_SERVICE_HOST`、`KUBERNETES_SERVICE_PORT_HTTPS`（`KUBERNETES_SERVICE_PORT`）: クラスタの API サーバー
- `AWS_CONTAINER_CREDENTIALS_FULL_URI`、`AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE`: EKS Pod Identity
- `AWS_ROLE_ARN`、`AWS_WEB_IDENTITY_TOKEN_FILE`、`AWS_ROLE_SESSION_NAME`: web identity（k3s）
