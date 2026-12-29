# kind の検証環境

statecairn を手元の kind で動かし、`terraform plan` と `apply`、State の保管、変数、UI まで確かめるための環境。AWS に置くのは KMS の鍵と S3 のバケットだけで、ほかは kind の中で動かす。

- **できること**: リモート実行（plan・apply、ログ、確定、承認）、State の保管（KMS で暗号化して S3 へ）、変数、UI、GitHub でのログイン（§8）、GitHub の webhook（PR で plan、merge で apply。Cloudflare Tunnel を使う。§11）
- **できないこと**: ランナーから AWS を使う構成（ランナーには AWS の権限を渡さない。試す構成は `terraform_data` や `random` だけにする）
- **位置づけ**: 動作の確認用。セキュリティ要件（NetworkPolicy の強制、Pod Identity、IMDS）の確認と、フェーズの完了確認は、今までどおり EKS の検証環境（[../eks/README.md](../eks/README.md)）で行う

| ファイル | 中身 |
|---|---|
| `create-cluster.sh`、`cluster.yaml` | kind のクラスタとローカルのレジストリ（`localhost:5001`） |
| `build-images.sh` | API・ランナー・credbridge のイメージを作って push し、ダイジェストを `overlay/local/images.env` に書く |
| `overlay/` | `deploy/base` のオーバーレイ。`prepare.sh` が `overlay/local/`（コミットしない）に値を作る |
| `overlay-github/` | GitHub でのログインを足すオーバーレイ（任意。§8） |
| `overlay-webhook/` | GitHub の webhook を Cloudflare Tunnel で届けるオーバーレイ（任意。§11） |
| `deploy.sh` | 順序（Postgres → migrate → sync → API）を守って適用する |
| `refresh-credentials.sh` | API に渡す AWS の一時的な認証情報を作り直す（1時間ごと） |
| `admin.sh` | `statecairn-api` の管理コマンドを API の Pod の中で実行する |
| `credbridge/` | API の Pod に認証情報を渡すサイドカー |

## 1. 用意するもの

- Docker（Docker Desktop など）、kind v0.33.0、kubectl、openssl（3.x）、AWS CLI v2、terraform
- AWS の認証（IAM Identity Center など）。`aws-int` を作り、kind 用のロールを引き受けられること
- **作業する端末**: スクリプトは POSIX の `sh`。Linux（WSL2 を含む）と Windows の Git Bash で動く（Git Bash でのパスの変換はスクリプトの中で止めている）。
- **terraform の CLI は Linux（WSL2 など）で動かす。** API の CA を `SSL_CERT_FILE` で信頼させるため（Windows の terraform は `SSL_CERT_FILE` を読まない。EKS の検証環境と同じ）。2026-11-27 に、WSL2 の Ubuntu から Windows の Docker Desktop の kind（`127.0.0.1:18443`）に届くことを確かめた。
- CLI の版は、サーバーに登録する版（既定 1.17.1。`STATECAIRN_TERRAFORM_VERSIONS`）にそろえるのがよい。違う版でも `init` はできるが、Workspace の版を変える要求は 422 で断られる。

以下、コマンドはリポジトリの最上位から実行する。kind のコマンドが `PATH` にないときは `KIND=<kind のパス>` を付ける。

## 2. AWS のリソース

```sh
cd deploy/verify/aws-int
terraform init
terraform apply -var kind_role=true    # 既定の Region は ap-northeast-1
cd ../../..
```

- 作るもの: KMS の鍵1つ、S3 のバケット1つ（[docs/contributing/aws-integration-test.md](../../../docs/contributing/aws-integration-test.md) と同じ）と、kind の API 用のロール `statecairn-int-kind-api`（鍵とバケットの `state/`・`config/`・`plan/` だけを使える。設計 §4）。
- 費用: 1日なら数セント（aws-integration-test.md §1）。**使い終わったら §10 で消す。**

## 3. クラスタとイメージ

```sh
deploy/verify/kind/create-cluster.sh     # クラスタ kind-statecairn とレジストリ kind-registry
deploy/verify/kind/build-images.sh       # 3つのイメージを push し、ダイジェストを書く
```

- ノードは3台（control-plane と、ランナーの plan 用・apply 用のワーカー）。ランナーの Pod はラベルの付いたワーカーにしか置かれない。
- CLI 用の API は手元の `127.0.0.1:18443` に出る。ほかで使っているときは、以降のスクリプトすべてに `HOST_PORT=<ポート>` を付ける。
- ランナーの Job は、VAP が許すダイジェストのイメージでしか作れない。`kind load` で入れたイメージはダイジェストで指定できないので（2026-11-27 に確かめた）、レジストリに push する（設計 §5.2）。

## 4. 適用

```sh
deploy/verify/kind/overlay/prepare.sh    # overlay/local/ を作る（aws-int の出力を読む）
deploy/verify/kind/deploy.sh             # Postgres → migrate → sync → API の順に適用して待つ
```

- API の Pod は2つ（API と credbridge のコンテナ）。この時点では認証情報がまだないので、State と Run は使えない（次の §5）。
- CA と証明書の期限は7日。`prepare.sh` は、残っている CA か証明書の期限が1日を切っていると止まる。そのときは `overlay/local/` の `ca.*`、`api.*`、`runner-api.*` だけを消して `prepare.sh` と `deploy.sh` をやり直し、CLI の `SSL_CERT_FILE` は新しい `ca.crt` を指したままにする（パスワードのファイルは消さない）。

## 5. API に渡す認証情報

```sh
aws sso login --profile <名前>          # IAM Identity Center の場合。AWS_PROFILE も設定しておく
deploy/verify/kind/refresh-credentials.sh
```

- kind 用のロールを `aws sts assume-role` した認証情報（1時間有効）を、Secret `statecairn-kind-aws` に入れる。認証情報は端末に出さない。
- credbridge は要求のたびに Secret を読み直すので、API の再起動は要らない（Secret の反映に1分ほどかかる。**更新の直後に plan すると、反映前の要求が `unavailable` で拒否されて失敗する**ので、1分ほど待つ）。
- **1時間たったら、もう一度実行する。** 期限が切れると、API のログに KMS や S3 のエラーが、`kubectl -n statecairn logs deploy/statecairn-api -c credbridge` に `refused a credentials request`（`outcome: unavailable`）が出る。
- 自分の SSO のセッション（管理者の権限）は kind に渡さない。

## 6. Organization、CLI、ランナーの ServiceAccount

```sh
# 所有者チームのトークン（標準出力の最初の行）をファイルにだけ残す
(umask 077; deploy/verify/kind/admin.sh bootstrap -organization demo > ~/.statecairn-kind-bootstrap)
```

terraform の CLI の設定（Linux の端末で）:

```sh
# credentials "localhost:18443" { token = "<上のトークン>" } を書く（シェルの履歴に残さない）
export TF_CLI_CONFIG_FILE=$HOME/.statecairn-kind.tfrc
export SSL_CERT_FILE=<リポジトリ>/deploy/verify/kind/overlay/local/ca.crt
```

試す構成（AWS を使わないもの）:

```hcl
terraform {
  cloud {
    hostname     = "localhost:18443"
    organization = "demo"
    workspaces {
      name = "kind-verify"
    }
  }
}

resource "terraform_data" "example" {
  input = "hello"
}
```

`terraform init` で Workspace ができたら、ランナーの ServiceAccount を作る（[runner-credentials.md](../../../docs/admin/runner-credentials.md) §1。IAM ロールとの対応づけはしない）。

```sh
ws=$(kubectl --context kind-statecairn -n statecairn-db exec statefulset/postgres -- \
  psql -U postgres -d statecairn -tAc "SELECT w.id FROM workspaces w JOIN organizations o ON o.id = w.organization_id WHERE o.name = 'demo' AND w.name = 'kind-verify'")
deploy/verify/kind/admin.sh runner-service-accounts -workspace "$ws"
# ws-… plan  sc-p-…-plan
# ws-… apply sc-p-…-apply
kubectl --context kind-statecairn -n statecairn-runners create serviceaccount sc-p-…-plan
kubectl --context kind-statecairn -n statecairn-runners create serviceaccount sc-p-…-apply
```

- 同じ Project の Workspace は同じ ServiceAccount を使う（既定は Project 単位）。

## 7. 確かめる

```sh
terraform plan
terraform apply
```

- ランナーの Job（`kubectl --context kind-statecairn -n statecairn-runners get jobs`）が作られ、ログが CLI に流れ、apply が終わること
- UI（`https://localhost:18443/app/`。CA を信頼していないので、ブラウザの警告を確かめて進む。ログインは §8）で、Run、ログ、Workspace の概要が見えること
- State が S3 に置かれていること: `aws s3 ls s3://<バケット>/state/ --recursive`（中身は KMS のエンベロープ暗号化で、平文ではない）

コードを変えたときは、`build-images.sh` → `overlay/prepare.sh` → `deploy.sh` をやり直す（`prepare.sh` は証明書とパスワードを作り直さない）。

## 8. GitHub でのログイン（任意）

1. GitHub App の Callback URL に `https://localhost:18443/app/login/callback` を足す（[docs/install/github-app.md](../../../docs/install/github-app.md) の App を使う）。
2. 秘密を Secret にする（ファイルの中身を表示しない。自分で実行する）:
   ```sh
   kubectl --context kind-statecairn -n statecairn create secret generic statecairn-github \
     --from-file=client-secret=<Client secret のファイル> --from-file=private-key.pem=<秘密鍵の .pem>
   ```
3. `deploy/verify/kind/overlay-github/local/github.env` を作る（秘密ではない。コミットしない）:
   ```
   STATECAIRN_GITHUB_CLIENT_ID=<Client ID>
   STATECAIRN_GITHUB_ALLOWED_ORGS=<Organization の login>:<数値 ID>
   ```
4. `deploy/verify/kind/deploy.sh github`
5. 所有者チームを GitHub のチームに対応づける: `deploy/verify/kind/admin.sh link-team -team <team-…> -org <login>:<数値 ID> -github-team <slug>`（チームの ID は §6 の bootstrap の出力にある）

## 9. 注意

- **管理コマンドは `kubectl exec` で実行する**（`admin.sh`）。[organization.md](../../../docs/admin/organization.md) §1 は本番では exec を使わないとしているが、この環境は手元だけの検証用なので、Go を手元に入れずに済む方法を選んだ。bootstrap のトークンは標準出力に出るので、ファイルにだけ残す。
- `sync-tool-versions` が終わる前は、Workspace を作れない（503 が返り、CLI は黙って再試行を続ける）。`deploy.sh` はこの順序を守る。
- kind の既定の CNI が NetworkPolicy を強制するかは確かめていない。この環境で NetworkPolicy の確認はしない。
- Windows の Git Bash で curl を使うと、`localhost` への TLS が失敗することがある。`C:/Windows/System32/curl.exe` を使う。

## 10. 片付け

```sh
rm -rf deploy/verify/kind/overlay/local deploy/verify/kind/overlay-github/local deploy/verify/kind/overlay-webhook/local ~/.statecairn-kind-bootstrap ~/.statecairn-kind.tfrc
kind delete cluster --name statecairn    # kind が PATH にないときはフルパスで（例: /c/kind/kind.exe）
docker rm -f kind-registry
cd deploy/verify/aws-int && terraform destroy -var kind_role=true
```

- KMS の鍵は destroy すると7日間の削除待ちになる（その間は課金されない）。
- `rm -rf` を先にするのは、最後の `cd` の後だとリポジトリの最上位からの相対パスが合わなくなるため。
- §11 の webhook を使った場合は、§11.6 の片付けもする。

## 11. GitHub の webhook（任意）

GitHub の webhook を、Cloudflare Tunnel（名前付き、設定ファイル）で kind の API に届ける。Tunnel は `/webhooks/github` だけを API に転送し、ほかのパスとホスト名は 404 にする。

- **前提**: §1〜§8 が済んでいる（GitHub でのログインまで）。Cloudflare のアカウントと、Cloudflare に追加したドメインがある。
- **Cloudflare は webhook の本文（リポジトリ名、PR のタイトル、コミットメッセージなど）を見られる。** 検証用のリポジトリにだけ App をインストールする。
- webhook の経路はインターネットに公開される。守りは statecairn の署名の検証、配信 ID の重複除去、受信の上限（送信元の IP は絞らない）。

### 11.1 Tunnel を作る（手元で。ブラウザでのログインが要る）

`cloudflared` は Cloudflare のドキュメントの「Downloads」から入手し、GitHub のリリースの本文にある SHA-256 と照合する。

```sh
cloudflared tunnel login                                  # ブラウザで、使うドメインを選ぶ
cloudflared tunnel create statecairn-kind                 # Tunnel の ID（UUID）と認証情報のファイルができる
cloudflared tunnel route dns statecairn-kind <ホスト名>    # 例 webhook-kind.<ドメイン>
```

- 認証情報のファイル（`~/.cloudflared/<Tunnel の ID>.json`）は秘密。持つ人はだれでも、そのホスト名で Tunnel を動かせる。表示したりコミットしたりしない。

### 11.2 Secret と設定

```sh
# 認証情報のファイルを Secret にする（中身を表示しない）
kubectl --context kind-statecairn -n statecairn create secret generic statecairn-cloudflared \
  --from-file=credentials.json=<認証情報のファイル>
deploy/verify/kind/overlay-webhook/prepare.sh <Tunnel の ID> <ホスト名>
```

- `prepare.sh` は、Tunnel の設定（`local/config.yml`）と、webhook のシークレット（`local/webhook-secret`。なければ乱数で作る）を作る。

### 11.3 GitHub App

[docs/install/github-app.md](../../../docs/install/github-app.md) の App の設定を、EKS の検証環境（[../eks/README.md](../eks/README.md) §7.4）と同じに変える。

- Webhook を **Active** にし、URL は `https://<ホスト名>/webhooks/github`、Content type は `application/json`、Secret は `overlay-webhook/local/webhook-secret` の中身（エディタで開いて写す。端末に表示しない）
- 権限に Contents（read）、Pull requests（read）、Checks（read and write）を足し、イベントの `Pull request` と `Push` を購読する
- 確認用のリポジトリにだけインストールする

### 11.4 適用と確認

```sh
deploy/verify/kind/deploy.sh webhook
kubectl --context kind-statecairn -n statecairn logs deploy/statecairn-cloudflared | grep -i "registered tunnel connection"
```

- App の設定画面の「Recent Deliveries」で、ping が 2xx になること。**statecairn は本文のバイト列で署名を確かめるので、2xx なら本文とヘッダが Tunnel を通って変わらずに届いている**。401 なら、まずシークレットの写し間違いを疑う（2026-11-28 の確認では、これが原因だった）。Secret の欄は空のままだと前の値が残るので、必ず上書きする。`local/webhook-secret` は改行のない 64 文字なので、末尾に改行や空白を含めずに写す。再配信は「Recent Deliveries」の「Redeliver」。

### 11.5 PR で plan、merge で apply

1. 確認用のリポジトリに、AWS を使わない構成（§6 の `terraform_data` など。`cloud` ブロックは書かない）を置く。
2. Workspace を作り（§6 の `terraform init` でよい）、リポジトリに対応づける: `deploy/verify/kind/admin.sh link-github-repo -workspace ws-… -repo <OWNER>/<NAME> -branch main`
3. PR を作る人が statecairn の利用者（UI に一度ログインした人）で、その Workspace に plan の役割を持つこと（§8 の `link-team` で owners に入っていればよい）。
4. PR を開くと speculative な plan が走り、PR に check run（`statecairn/<Workspace>`）が付く。merge すると apply が走る。
- check run の Run へのリンクは `https://localhost:18443/…` なので、手元でだけ開ける。

### 11.6 片付け

```sh
cloudflared tunnel delete statecairn-kind     # Cloudflare の DNS のレコードも消す（ダッシュボード）
```

- GitHub App の Webhook を Active から外す。
