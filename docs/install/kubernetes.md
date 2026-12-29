# 運用手順: EKS へのデプロイ

statecairn を AWS EKS に置き、リモート実行（plan・apply）を動かすまでの手順と、検証環境で確かめる項目をまとめる。

- 対象: 運用者（AWS アカウントとクラスタの管理者）
- 前提: EKS 1.30 以上（ValidatingAdmissionPolicy が GA）。Linux の EC2 ノード（Pod Identity は Fargate では使えない）。
- 雛形: `deploy/base`（`kubectl apply -k`）。値はオーバーレイで置き換える（§6）。
- 自宅などの k3s で動かす場合は [k3s.md](k3s.md)（ここからの違いだけを書いている）。

---

## 1. 全体の構成

| 置き場所 | もの |
|---|---|
| namespace `statecairn` | API の Deployment（2 レプリカ）、Service `statecairn`（CLI 用、8080）と `statecairn-runner-api`（ランナー API、8443、TLS）、`migrate` と `sync-tool-versions` の Job |
| namespace `statecairn-runners` | ランナーの Job（Run のフェーズごとに使い捨て）、ランナーの ServiceAccount（`sc-…`） |
| AWS | RDS Postgres、S3（State 用と監査ログ用）、KMS の鍵2つ（State 用と秘密用）、IAM ロール（API 用と、ランナーの plan 用・apply 用） |
| 外部 | releases.hashicorp.com（またはミラー。`sync-tool-versions` とランナーが使う） |

---

## 2. AWS の準備

**この章の KMS・S3・API のロールは、Terraform のモジュール `deploy/terraform/statecairn` で作れる**（`deploy/terraform/example` が呼び出し方の例）。モジュールの出力 `config` を ConfigMap `statecairn-config` に書く。以下は、モジュールが作るものの説明と、手で作る場合の手順を兼ねる。

### 2.1 KMS の鍵

- **State 用**（例 `alias/statecairn-state`）と**秘密用**（例 `alias/statecairn-secrets`）の2つを作る。設定にはどちらも鍵か別名の **ARN** を書く（`alias/…` だけは起動時に拒否される）。
- 鍵ポリシーと API のロールの条件は、モジュール `deploy/terraform/statecairn` が作るものを雛形にする。
  - State 用: `sc-kind` は `state`、`state-json`、`output`、`plan-file`、`plan-json`、`config`
  - 秘密用: `sc-kind` は `variable`、`run-variables`
  - どちらも `kms:EncryptionContextKeys` を `sc-org`、`sc-ws`、`sc-obj`、`sc-kind` に限る。API のロールの IAM ポリシーと、鍵ポリシー（すべての主体）の両方で限る
- ランナーのロールには KMS の権限を与えない（復号は API が行う）。
- **鍵ポリシーで、暗号の操作（`Encrypt`、`Decrypt`、`ReEncrypt*`、`GenerateDataKey*`）を API のロール以外に拒否する**。IAM の権限を誤って広く与えても（apply 用ロールの `kms:*` など）、State と秘密は復号できない。モジュールでは、障害時の復旧に使う主体を `break_glass_arns` で足せる。最小限にし、その主体の利用を CloudTrail で監視する。管理の操作は拒否しないので、鍵の管理者は鍵ポリシーを直せる。
- **監視**: KMS の要求数の上限とスロットリング（`ThrottlingException`）を CloudWatch で監視する。Run と State の書き込みが多い時間帯は、State 1 回の書き込みで GenerateDataKey が3回、ランナーの読み取りで Decrypt が呼ばれる（threat-model RR-12）。statecairn 専用の AWS アカウントに置くことを推奨する。

### 2.2 S3

- **State 用バケット**: 次のプレフィックスに暗号化済みのオブジェクトが置かれる。API のロールに、このプレフィックスだけの `s3:GetObject`、`s3:PutObject`、`s3:DeleteObject` を与える。
  - `state/`（State と JSON State）、`config/`（構成の tar.gz）、`plan/`（プランファイルと JSON プラン。プランファイルは Run が終わると消える）
  - バージョニングを使う場合は、古い版の期限（`NoncurrentVersionExpiration`）を設定する。statecairn が消したオブジェクトが古い版として残り続けないようにするため。
  - **バケットポリシーで、オブジェクトの読み書き（`s3:GetObject*`、`s3:PutObject*`、`s3:DeleteObject*`、`s3:RestoreObject`）を API のロール以外に拒否する**。古い版からの復旧は `break_glass_arns` の主体で行う。この拒否のため、アカウントの管理者でもオブジェクトを読めず、空でないバケットは break-glass の主体なしでは消せない。
- **監査ログ用バケット**: Object Lock を**コンプライアンスモード**で有効にし、既定の保持期間を設定する。API のロールには `s3:PutObject` と `s3:GetBucketObjectLockConfiguration` だけを与える（起動時に設定を確かめる）。書き出したログを読むときは `id` で重複を除く。

### 2.3 API のロール（Pod Identity）

- namespace `statecairn` の ServiceAccount `statecairn-api` に Pod Identity で対応づける。
- 権限は §2.1 の KMS（`Resource` は2つの鍵の ARN に固定し、`*` にしない）と §2.2 の S3 だけ。EC2、IAM、EKS の権限は与えない（API の Pod には AWS の実行権限を持たせない）。

### 2.4 RDS Postgres

- マイグレーション用のロールと、ログインできないロール `statecairn_app` を作り、API がつなぐユーザーを `statecairn_app` のメンバーにする。
- ログインできないロール `statecairn_toolsync` を作り、`sync-tool-versions` がつなぐユーザー（API と別のユーザー）をそのメンバーにする。terraform の版の登録（`tool_versions`）を書けるのは、このロールだけ。アプリのロールは読むだけなので、API が侵害されても、ランナーに別の terraform を動かさせられない（threat-model RR-3）。

```sql
-- RDS のマスターユーザーで。パスワードは psql の \password などで、履歴に残らないように設定する。
CREATE ROLE statecairn_toolsync NOLOGIN;
CREATE ROLE statecairn_tools LOGIN IN ROLE statecairn_toolsync;
```

- 接続文字列は Secret `statecairn-database`（namespace `statecairn`）に入れる。
  - `app-url`: アプリのユーザー（API）
  - `toolsync-url`: 版の登録のユーザー（`sync-tool-versions` の Job だけ）
  - `migrate-url`: マイグレーション用のユーザー（`migrate` の Job だけ）

```sh
kubectl -n statecairn create secret generic statecairn-database \
  --from-literal=app-url='postgres://…' --from-literal=toolsync-url='postgres://…' \
  --from-literal=migrate-url='postgres://…'
```

  （値はシェルの履歴に残らない方法で渡す。例: ファイルから `--from-file`）

- **自動バックアップは必須**。RDS は statecairn の Terraform のモジュールの外なので、運用者が設定する。
  - 自動バックアップを有効にし、保持期間を決める。保持期間を 0 にすると、自動バックアップが無効になる。
  - ストレージの暗号化を有効にする。
  - DB にしかないものがある。Workspace、利用者、チームと役割、トークンのハッシュ、KMS で暗号化した変数、監査ログ、State の版の一覧、ロック。
  - State の本体は S3 にあり、DB には版の一覧がある。DB を戻すと、2 つの時点がずれる。
    - 戻した時点より後に作った版の本体は、S3 に残るが、DB からは見えなくなる。
    - 戻した時点より後に消したもの（Workspace の削除などで消した本体）は、DB には一覧があるのに、S3 では現在の版でなくなっている。バケットのバージョニングで、`state_noncurrent_days` の間は前の版として残る。
  - スナップショットを読める主体は、変数の暗号文と監査ログを読める。スナップショットの共有とコピーの権限を、運用者に限る。
  - 戻した後の食い違いの直し方は [db-restore.md](../operate/db-restore.md) §4（k3s と共通）。RDS から戻すときの順番は同 §4.3。

---

## 3. EKS のノード

| ノードグループ | ラベルと taint | 置くもの |
|---|---|---|
| API 用 | （なし） | API、`migrate`、`sync-tool-versions` |
| plan 用 | `statecairn.hirokimatsueda.github.io/node-pool=runner-plan`（ラベル）、同じ値の taint（`NoSchedule`） | ランナーの plan |
| apply 用 | `statecairn.hirokimatsueda.github.io/node-pool=runner-apply`（同上） | ランナーの apply |

- plan 用と apply 用を分ける。PR の plan のコードがノードに抜け出しても、apply 用ロールの認証情報があるノードに届かないようにするため。
- ランナーのノードは **IMDSv2 を必須、hop limit を 1** にする。
- VPC CNI の**ネットワークポリシーの機能を有効にする**（有効でなければ `deploy/base` の NetworkPolicy は効かない）。
- ランナーの NetworkPolicy（`runner-egress`）は、10/8、172.16/12、192.168/16、169.254/16、100.64/10 への外向き通信を拒否する。**VPC・Pod・Service の CIDR がこれらの外にあるなら**（例: VPC に追加したパブリックの範囲の CIDR）、オーバーレイで `except` に足す。足さないと、ランナーから VPC 内の 443 番のサービスに届く。
- Job の置き場所は ValidatingAdmissionPolicy でも強制する。plan の Pod は `runner-plan`、apply の Pod は `runner-apply` のノードだけを選び、その taint だけを許容する（`nodeName` と `affinity` は拒否）。
- **arm64（Graviton）のノード**も使える（イメージは両方を含む。§5）。ただし、linux_arm64 版を出していないプロバイダは arm64 のノードで `terraform init` に失敗する。使うプロバイダを確かめてから選ぶ。

---

## 4. ランナー API の証明書

- Service `statecairn-runner-api.statecairn.svc` の名前（SAN）で証明書を発行する。発行する CA は運用者が用意する（cert-manager など）。
- 証明書と鍵を TLS の Secret `statecairn-runner-api-tls`（namespace `statecairn`、キー `tls.crt` と `tls.key`）に置く。API は更新を検知して読み直すので、更新に再起動は要らない。
- CA の証明書を ConfigMap `statecairn-runner-ca`（namespace `statecairn-runners`、キー `ca.crt`）に置く。ランナーはこの CA とシステムの CA を信頼する。

---

## 5. イメージ

- **statecairn はイメージを配布しない**（about/image-licenses.md）。リリースのタグのコミットから `deploy/release/build.sh` で各自ビルドし、ノードが pull できる自分のレジストリ（ECR など）に push する。`build.sh` は、amd64 と arm64 を 1 つのイメージ（ダイジェスト 1 つ）にまとめ、固定した BuildKit で、同じコミットから同じダイジェストを作る。
- 必要なもの: git、Docker（buildx）、レジストリに push できる認証。ビルドは、土台のイメージ（Docker Hub、gcr.io）、Alpine のパッケージ、Go のモジュールを取得するので、インターネットに出られる端末で行う。API とランナーで数分ずつかかる。
- ECR のリポジトリ（`statecairn-api`、`statecairn-runner`）は先に作っておく。タグを上書きできない設定（tag immutability）を勧める。

```sh
git clone https://github.com/hirokimatsueda/statecairn && cd statecairn
git fetch --tags
git merge-base --is-ancestor v0.3.0 origin/main && echo ok   # タグのコミットが main の履歴にあること

aws ecr get-login-password --region <リージョン> |
  docker login --username AWS --password-stdin <アカウント>.dkr.ecr.<リージョン>.amazonaws.com

export SOURCE_URL=https://github.com/hirokimatsueda/statecairn   # ラベル org.opencontainers.image.source の値
deploy/release/build.sh api    v0.3.0 push <アカウント>.dkr.ecr.<リージョン>.amazonaws.com/statecairn-api:v0.3.0    v0.3.0
deploy/release/build.sh runner v0.3.0 push <アカウント>.dkr.ecr.<リージョン>.amazonaws.com/statecairn-runner:v0.3.0 v0.3.0
# それぞれ、最後の行がダイジェスト（sha256:…）。<リポジトリ>@sha256:… の形で使う
```

- **更新**: `Dockerfile` は土台のイメージとパッケージの版を固定しているので、同じタグを再ビルドしても更新は入らない。土台やパッケージの修正は、版を上げた新しいタグで取り込む（dependencies.md「コンテナイメージ」の更新の方針）。急ぐときは、自分で `Dockerfile` の版を上げてビルドしてもよい。
- **ビルドしたイメージは消さずに残す。** Alpine のリポジトリは最新の版のパッケージしか残さないので、古いタグは日が経つと再ビルドできなくなる（そのときは apk のエラーで失敗する）。前の版に戻す（incident-response.md §4.7）にはレジストリに残したイメージを使う。
- 以降は必ず**ダイジェスト**（`…@sha256:…`）で指定する。ランナーのダイジェストは次の2か所で同じにする。
  - `statecairn-config` の `STATECAIRN_RUNNER_IMAGE`（API が Job を作るときに使う）
  - `statecairn-runner-policy` の `image`（ValidatingAdmissionPolicy が受け入れる）
- ランナーのイメージには git とシェル（busybox）がある。git を取得元にしたモジュール（`git::https://…`、`github.com/<owner>/<repo>`、`git@github.com:…`）は、公開のリポジトリなら使える。SSH 形式の GitHub のアドレスは HTTPS に書き換えて取得する（ランナーには ssh がなく、外向きは 443 だけ）。`local-exec` など、シェルを使う機能も動く。
- **非公開の GitHub のリポジトリのモジュール**を使うには:
  1. statecairn の GitHub App に、リポジトリの権限 **Contents: Read-only** を与え、モジュールのリポジトリにインストールする（「Only select repositories」でそのリポジトリを選ぶ）。API に App の設定（`STATECAIRN_GITHUB_CLIENT_ID`、`STATECAIRN_GITHUB_PRIVATE_KEY_FILE`）があること。
  2. DB に届く端末から、Organization ごとに登録する: `statecairn-api add-module-repo -organization <名前> -repo <owner>/<repo>`（確認は `list-module-repos`、外すのは `remove-module-repo`。どれも監査ログに残る）。
  3. その Organization の Run のランナーは、登録したリポジトリだけを読める 1 時間のトークンを受け取り、git が `https://github.com/<owner>/…` を取得するときに使う（監査ログ `github.module_token`。トークンの値は残らない）。
  - **注意**: トークンは構成のコードやプロバイダから読める（Workspace の変数と同じ。threat-model RR-21）。PR の plan でも同じトークンになるので、**モジュールのリポジトリに秘密を置かない**。登録するのは、その Organization のだれが読んでもよいリポジトリだけにする。

---

## 6. デプロイ

環境変数の一覧（意味、既定、一組で設定するもの）は [configuration.md](../reference/configuration.md)。

### 6.1 オーバーレイ

`deploy/base` を土台にしたオーバーレイで、次を置き換える。

- イメージ（kustomize の `images:` でダイジェストを指定）
- `statecairn-config` の値（公開 URL、Region、バケット、鍵の ARN、ALB のサブネット、terraform の版、ランナーの設定）
- `statecairn-runner-policy` の `image`、`statecairn-runner-ca` の `ca.crt`
- GitHub でのサインインを使う場合は、その設定と Secret（[github-app.md](github-app.md)）
- GitHub の webhook を受ける場合は、App の webhook のシークレットを Secret に入れてファイルとしてマウントし、`STATECAIRN_GITHUB_WEBHOOK_SECRET_FILE` でその場所を渡す。App の webhook の URL は `https://<公開 URL のホスト>/webhooks/github`、Content type は `application/json`。CLI 用の経路と分けたい場合は、Ingress でこのパスだけを別にする
  - webhook の本文は署名の検証の前に読むので、API は同時に読む数を 4 つ、1 本を 10 秒以内に限っている（超えた配信は 503。GitHub は 10 秒で諦める）。ALB の前に WAF を置ける場合は、このパスの本文のサイズと送信元（GitHub の `GET /meta` の `hooks`）を絞る
  - 処理に失敗したイベントは、15 秒から倍々に間をあけて 8 回まで（全体で約 1 時間）繰り返す。それでも失敗したら、ログに `giving up` を出し、その push の Run は作られない。ログには配信 ID も出る（`of delivery <ID>`）。再配信するときは、DB に届く端末で `statecairn-api forget-github-delivery -delivery <ID>` を実行してから（同じ配信 ID は重複として捨てられるため）、GitHub の App の設定画面（Advanced → Recent Deliveries）から再配信する。消せるのは、処理に失敗した配信と、無視した配信（対応づけがなかったもの）だけ。処理が済んだ配信は、Run が二重にできうるので拒否する。失敗した配信は `list-github-deliveries -failed` で見られる（7 日間。本文は出ない）。どちらの操作も監査ログ `github.delivery_forget` に残る
- **Project 用の GitHub App**（Project の admin に対応づけを任せる場合。[github-app.md](github-app.md) §7）:
  - App の秘密の JSON を Secret（例: `statecairn-github-project-apps`、キー `apps.json`）に入れる。
  - API に `fsGroup: 65532`・`defaultMode: 0440` でマウントし、`STATECAIRN_GITHUB_PROJECT_APPS_FILE` でその場所を渡す。webhook のシークレットの設定も要る。
  - Ingress には `/webhooks/github` に加えて、前方一致の `/webhooks/github/apps/`（`pathType: Prefix` の `/webhooks/github/apps`）を通す。API は、ファイルにない名前とさらに深いパスに、本文を読まずに 404 を返す。
  - App を足す・外すときは、Secret を置き換えて API を入れ替える。
- リポジトリの名前を変えたら、`link-github-repo` をもう一度実行して名前を更新する。statecairn は対応づけのときに GitHub から読んだ名前で API を呼ぶ（webhook の本文の名前は使わない）
- 本番の Workspace（GitHub と対応づけたもの）には**承認ポリシーを置く**。ポリシーがあれば merge の後も承認を待つので、webhook のシークレットが漏れて push した人を偽られても、承認なしには apply されない（threat-model RR-16）。あわせて、追跡するブランチに GitHub のブランチ保護（PR のレビューを必須にする）を設定する。自己承認の禁止は push した人（merge のボタンを押した人）にだけ効き、PR の作成者には効かないため（RR-17）
- **公開リポジトリ**を対応づけると、check run に載るリソースのアドレス（`for_each` のキーを含む）と Workspace 名が、だれにでも見える（RR-18）。アドレスに秘密を含めない構成にするか、非公開のリポジトリに限る
- Workspace を GitHub のリポジトリに対応づけるには、App の設定（`STATECAIRN_GITHUB_CLIENT_ID`、`STATECAIRN_GITHUB_PRIVATE_KEY_FILE`）を渡した同じ端末から `statecairn-api link-github-repo -workspace ws-… -repo OWNER/NAME -branch main [-working-directory DIR] [-trigger-prefix PATH]... [-no-pr-plans] [-no-apply-on-merge]` を実行する（確認は `list-github-repos -organization 名前`、解除は `unlink-github-repo`。どれも監査ログに残る）。App がそのリポジトリにインストールされていないと失敗する。対応づけた Workspace では、CLI からは speculative な plan しかできない
- 対応づけた Workspace の**ドリフトの確認**（追跡ブランチへの最新の push を、決まった間隔で plan だけ実行する）は、`statecairn-api set-drift-check -workspace ws-… -interval 24h` で設定する（1h〜720h。止めるのは `-off`、確認は `list-drift-checks -organization 名前`。監査ログに残る）。確認ごとに plan のランナーが 1 つ動き、plan のロールで実際の環境を読むので、間隔は費用と合わせて決める。結果は Workspace の概要の画面に出て、変更が見つかった Workspace は一覧に「Drift」と出る。対応づけを解除すると設定も消える。確認を作るのは GitHub の連携（`STATECAIRN_GITHUB_*`）を設定した `serve` だけなので、設定がなければ何も起きない
- Slack への通知を使う場合は、宛先の Secret を作り、部品 `deploy/components/slack` をオーバーレイの `components:` に足す（[notifications.md](notifications.md)）
- CLI 用 API を公開する Ingress（ALB）。雛形には含めない

### 6.2 順序

1. Namespace、ConfigMap、Secret（§2.4、§4）を用意する
2. `migrate` の Job を走らせ、完了を待つ
3. `sync-tool-versions` の Job を走らせ、完了を待つ（失敗したら何も変わらない。ログで理由を見る）
4. API の Deployment を適用する

- **初めてのデプロイ**では、`kubectl apply -k` で2つの Job が同時に作られる。`sync-tool-versions` は、`migrate` が表を作り、版の登録用のロールに権限を与えるまで 60 秒まで待つ（表がない間と、権限がない間だけ）。`migrate` がそれより長くかかって `sync-tool-versions` が失敗したら、`migrate` の完了を待ってから、`sync-tool-versions` の Job を消して apply し直す。2回目からは表があるので順序は問わない。
- Job は作り直せない（同じ名前のまま中身を変えられない）。デプロイのたびに、前の Job を消してから適用するか、オーバーレイで名前に版を付ける。

```sh
kubectl -n statecairn delete job statecairn-migrate statecairn-sync-tool-versions --ignore-not-found
kubectl apply -k <overlay>
kubectl -n statecairn wait --for=condition=complete job/statecairn-migrate --timeout=5m
kubectl -n statecairn wait --for=condition=complete job/statecairn-sync-tool-versions --timeout=5m
```

### 6.3 最初の Organization

API が動いたら、DB に届く端末から `statecairn-api bootstrap` で最初の Organization と所有者チームのトークンを作る（[organization.md](../admin/organization.md) §1）。チームごとの Project は [onboarding.md](../admin/onboarding.md) の順番で足す。

---

## 7. ランナーの ServiceAccount と IAM ロール

作るまで、Run は失敗する。Project ごとに、ServiceAccount、IAM ロールの組（plan 用と apply 用）、Pod Identity の対応づけを用意する。手順は [runner-credentials.md](../admin/runner-credentials.md)（Google Cloud の認証も同じ文書の §2）。

---

## 8. 動作の確認

- `kubectl -n statecairn logs deploy/statecairn-api` に「serving the runner API」が出ていること（ランナーの設定がそろっていない場合は「running phases is not configured」の警告が出て、Run の作成は 503 になる）。
- CLI で `terraform init` → `terraform plan`（リモート実行の Workspace）→ `terraform apply` が通ること。
- ランナーの namespace に Job ができ、終わると消えること（`ttlSecondsAfterFinished` 1 時間）。

---

## 9. EKS 検証環境で確かめる項目

検証環境は、必要な日だけ `deploy/verify/` で作り、その日のうちに壊す。

| 項目 | 確かめ方 | 期待 |
|---|---|---|
| Pod Identity と `automountServiceAccountToken: false` の両立 | ランナーの Job の Pod で、AWS の認証情報が取れるか（apply が AWS のリソースを作れるか） | 取れる |
| Pod Identity の認証情報が使えるまでの時間と有効期限 | ランナーのログ、取得した認証情報の期限 | 記録する |
| NetworkPolicy の強制 | ランナーの Pod から、プライベートアドレス・IMDS（169.254.169.254）・ほかの namespace へ届かないこと、インターネットの 443 とランナー API には届くこと | 想定どおり |
| IMDS に届かない | 上と同じ（hop limit 1 と NetworkPolicy の二重） | 届かない |
| KMS の鍵ポリシーの雛形 | break-glass の主体で、コンテキストのない要求、余分なキーのある要求（`sc-kind` が正しくても）、余分なキーだけの要求、別の `sc-kind` の要求が拒否され、4 つのキーだけの要求が通ること | 拒否される／4 つのキーだけは通る |
| API のロール以外の拒否 | `kms:*` と `s3:*` を付けた apply 用ロール（と、break-glass でない管理者）で、statecairn の鍵の Decrypt・GenerateDataKey と State 用バケットの GetObject・PutObject を試す。API の動作（State の読み書き）は変わらないこと | 拒否される／API は通る |
| 信頼ポリシーの条件 | EKS の公式ドキュメントの推奨形（`aws:SourceAccount`・`aws:SourceArn` など）と `deploy/terraform` の信頼ポリシーを照らし合わせ、足す条件があれば足した形で API とランナーのロールを引き受けられること | 記録する（threat-model §6.2） |
| NetworkPolicy の除外 | ランナーの Pod から、VPC・Pod・Service の CIDR の 443 番に届かないこと | 届かない |
| plan 用ロールが読み取りだけで足りるか | 代表的な構成の plan | 記録する（プロバイダによる） |
| クラスタ外での利用を拒否する IAM 条件 | 持ち出した認証情報を外から使う | 拒否される |
| ValidatingAdmissionPolicy | 違反する Job を作る（kind の結合テストと同じ） | 拒否される |
| ランナー API の証明書の更新 | Secret を更新し、再起動せずに新しい証明書で話せること | 話せる |
| arm64 のノード（使う場合） | arm64 のノードで plan と apply | 通る |
| Google Cloud の認証（使う場合） | GCP のプロジェクトで [runner-credentials.md](../admin/runner-credentials.md) §2 の設定をし、google プロバイダの plan と apply、1 時間を超える apply、plan のサービスアカウントで apply の権限がないこと、JWKS を直接登録したプロバイダに Google が発行元の URL を取りに来ないこと（API の CLI 用の経路のログ）、Alpine のランナーで google プロバイダが動くこと | 通る／記録する |

---

## 10. 持ち越し・既知の制限

- 非公開の Git のリポジトリのモジュールは、GitHub のもので、`add-module-repo` で登録したものだけが使える（§5）。GitHub 以外の Git のホストの非公開のリポジトリと、SSH での取得は使えない。
- arm64 のノードでは、linux_arm64 版のないプロバイダは使えない（§3）。
- kind の既定の CNI が NetworkPolicy を強制するかは未確認。NetworkPolicy は §9 で確かめる。
