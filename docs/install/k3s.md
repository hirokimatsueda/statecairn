# 運用手順書: k3s

EKS の手順は [kubernetes.md](kubernetes.md) で、ここには k3s での違いだけを書く。

> **前提: Run を作れるのは信頼できる人だけにする。** k3s ではノードを 1 つにし、ランナーのフェーズごとのノードの分離を外している。plan で動く利用者のコードがコンテナから抜け出すと、同じマシンの ServiceAccount の署名鍵、API（State を復号できるロール）、apply の Pod に手が届く（threat-model RR-23）。statecairn のチームと、対応づけたリポジトリの write 権限を仲間に限り、フォークからの PR の拒否（既定）を外さない。不特定の人に PR の plan をさせる使い方には使わない。

## 1. 用意するもの

- 自宅のマシン 1 台（k3s のサーバー兼ノード）。**ディスクを暗号化する。** k3s とホストの OS を更新し続ける。
- AWS のアカウント（KMS と S3 を使う。EKS は要らない）。アカウントで S3 の Block Public Access を有効にしていないこと（発行者の情報を公開できない）。
- k3s のマシンの外から届く入口は作らない（CLI と UI は LAN から）。

## 2. k3s

k3s の設定ファイル（`/etc/rancher/k3s/config.yaml`）に次を書く（k3s「server」CLI、「CIS Hardening Guide」）。

```yaml
secrets-encryption: true          # Secret（DB のパスワード、App の秘密）を保存時に暗号化
disable:
  - traefik                       # 使わない（API は NodePort）
  - servicelb
kube-apiserver-arg:               # 発行者（§3 の 1. の terraform の出力 oidc）
  - service-account-issuer=<出力 oidc.issuer>
  - service-account-jwks-uri=<出力 oidc.jwks_uri>
```

**k3s を入れる前に §3 の 1. を行い、発行者をこの設定に書いておく。** 発行者は AWS のアカウント・Region・接頭辞だけで決まるので、k3s より先に分かる。最初から書いておけば、k3s の再起動や kube-system の Pod の入れ替え（§3 の最後）が要らない。

- NetworkPolicy のコントローラは既定で有効（`--disable-network-policy` を付けない）。
- k3s が `service-account-issuer` と `service-account-jwks-uri` を上書きしないこと、既定の flannel で NetworkPolicy の外向きの拒否が効くこと、CoreDNS の Pod に `k8s-app: kube-dns` のラベルがあること（ランナーの NetworkPolicy の前提）は、k3s v1.37.2+k3s1 で確かめた。
- Windows の手元から操作する場合: kubeconfig（`/etc/rancher/k3s/k3s.yaml`）を手元に写し、`server:` の `127.0.0.1` をノードの LAN の IP に書き換える。Git Bash では `kubectl get --raw /…` のパスが Windows のパスに変換されて NotFound になるので、`MSYS_NO_PATHCONV=1` を付ける（付けたままだと `terraform -chdir=…` が壊れるので、そのコマンドだけに付ける）。

## 3. AWS

`deploy/terraform/example-k3s` を自分の場所に写し、値（`break_glass_arns`、ランナーの権限）を書き換える。**この構成を apply する主体を `break_glass_arns` に入れる**（発行者の置き場への書き込みは、その主体に限られる）。

1. **k3s を入れる前に** apply して、発行者を得る。公開鍵（JWKS）はまだ渡さない（鍵のない JWKS が置かれ、どのトークンも STS に受け付けられない）。出力 `oidc.issuer` と `oidc.jwks_uri` を §2 の設定に書いてから k3s を入れる。

   ```sh
   terraform init
   terraform apply
   terraform output oidc
   ```

2. k3s を入れた後で、公開鍵（ServiceAccount の署名鍵の公開部分）を渡して apply し直す。

   ```sh
   terraform apply -var oidc_jwks="$(kubectl get --raw /openid/v1/jwks)"
   ```

3. 発行者の URL の発見ドキュメントと公開鍵が読めることを確かめる: `curl -fsS "$(terraform output -json oidc | jq -r .issuer)/.well-known/openid-configuration"` と `…/keys.json`（ブラウザで開いてもよい。`keys.json` が `kubectl get --raw /openid/v1/jwks` と同じこと）。
   - **[要確認]** 鍵のない JWKS を置いていた発行者に、後から鍵を置いたとき、STS がすぐに新しい鍵でトークンを受け付けるか（実機で確かめる）。受け付けられなければ、時間をおいて試し直す。

ServiceAccount の署名鍵を入れ替えたら、2. の `apply` をやり直して JWKS を置き直す（置き直すまで、新しい鍵のトークンは STS に拒否される）。

**k3s を先に入れていた場合**（発行者を後から変える場合）: 出力 `oidc.issuer` と `oidc.jwks_uri` を §2 の `kube-apiserver-arg` に書き、k3s を再起動する。発行者を変えると、それまでに発行した ServiceAccount のトークンが受け付けられなくなる。変える前から動いている Pod（kube-system の CoreDNS など）は、API サーバーに `Unauthorized` で拒否されるので、`kubectl -n kube-system rollout restart deploy` で入れ替える（k3s v1.37.2 で観測した）。statecairn を入れた後に変える場合は、`statecairn` と `statecairn-db` の Pod も同じく入れ替える。

## 4. イメージ

**statecairn はイメージを配布しない**（about/image-licenses.md）。リリースのタグのコミットから `deploy/release/build.sh` で各自ビルドし、OCI のアーカイブ（1 つのファイル）にして、k3s のノードに直接取り込む。レジストリも、pull 用の認証情報も要らない。ビルドの前提（必要なもの、更新、ビルドしたものを残すこと）は kubernetes.md §5 と同じ。

1. Docker のある端末で、リポジトリの最上位でビルドする（ノードに Docker は要らない）。`OCI_NAME` は、アーカイブに書くイメージの名前。k3s は名前のないアーカイブを取り込まない（下の観測）。

   ```sh
   git fetch --tags
   git merge-base --is-ancestor v0.3.0 origin/main && echo ok   # タグのコミットが main の履歴にあること
   export SOURCE_URL=https://github.com/hirokimatsueda/statecairn
   OCI_NAME=statecairn.local/statecairn-api:v0.3.0    deploy/release/build.sh api    v0.3.0 oci statecairn-api-v0.3.0.tar    v0.3.0
   OCI_NAME=statecairn.local/statecairn-runner:v0.3.0 deploy/release/build.sh runner v0.3.0 oci statecairn-runner-v0.3.0.tar v0.3.0
   # それぞれ、最後の行がダイジェスト（sha256:…）
   ```

2. ノードに写し、k3s のイメージのディレクトリに置く。k3s は、動いている間に置いたファイルも取り込む（k3s のドキュメント「Image Import」）。

   ```sh
   scp statecairn-*-v0.3.0.tar <ノード>:
   ssh <ノード> 'sudo mkdir -p /var/lib/rancher/k3s/agent/images && sudo install -m 600 statecairn-*-v0.3.0.tar /var/lib/rancher/k3s/agent/images/ && rm statecairn-*-v0.3.0.tar'
   ```

3. 取り込まれたことを確かめる。`statecairn.local/statecairn-runner@sha256:<1. のダイジェスト>` の行があり、ラベルに `io.cri-containerd.pinned=pinned` があること（kubelet のイメージの掃除で消されない）。

   ```sh
   ssh <ノード> 'sudo k3s ctr -n k8s.io images ls | grep statecairn'
   ```

4. `prepare.sh`（§5）には `statecairn.local/statecairn-api@sha256:<ダイジェスト>` と `statecairn.local/statecairn-runner@sha256:<ダイジェスト>` を渡す。ノードにあるので pull しない（`statecairn.local` は名前だけで、取りに行く先ではない）。

- **版を上げるとき**: 新しい版のアーカイブを置き、動くことを確かめてから、古い版のアーカイブを消す。k3s は起動のたびにこのディレクトリのアーカイブをすべて取り込むので、前の版に戻す可能性がある間は、古い版も残しておく。消した版のイメージは pinned のまま残るので、`sudo k3s ctr -n k8s.io images rm statecairn.local/statecairn-runner:v0.2.0 statecairn.local/statecairn-runner@sha256:<古いダイジェスト>` で消す（API も同じ）。
- **観測（コンテナの k3s `rancher/k3s:v1.37.2-k3s1`）**:
  - 名前のない OCI のアーカイブは「Imported 0 images」で取り込まれなかった。`ctr images import --index-name` で名前を付けると、アーカイブの外側の index が保存され、ダイジェストが変わった。
  - `OCI_NAME` を付けたアーカイブは、名前付きのタグと `@sha256:` の 2 行で、`build.sh` のダイジェストのまま取り込まれ、pinned になった。置いてから 20 秒以内に取り込まれた。
  - 存在しないレジストリの名前（`registry.example.com/…@sha256:…`）の Pod が、pull せずに起動した（イベント「already present on machine」）。ランナーと API のイメージで確かめた。
  - `OCI_NAME` の有無で、ダイジェストは変わらなかった（API で比べた）。
  - **[要確認]** systemd で動く実機の k3s で、再起動の後もイメージが残り、Pod が起動すること。

## 5. デプロイ

`prepare.sh` が環境変数を組み立てる。一つ一つの意味と既定は [configuration.md](../reference/configuration.md)。

```sh
TF_DIR=<§3 の構成> deploy/k3s/prepare.sh <API のイメージ@sha256:…> <ランナーのイメージ@sha256:…> <LAN のホスト名か IP>
deploy/k3s/up.sh
```

`up.sh` は、前のデプロイの Job を消して `kubectl apply -k` し、Postgres・migrate・sync-tool-versions の完了を待ってから API を入れ替える（Job が失敗したら、そのログを出して止まる）。2 回目からのデプロイ（イメージや設定の変更）も、`prepare.sh` の後に `up.sh` を実行するだけでよい。CLI は `https://<ホスト名>:30443`、UI は `https://<ホスト名>:30443/app/`（`/` は 404）、CA は `deploy/k3s/local/ca.crt`（`SSL_CERT_FILE`）。

- **`up.sh` と `admin.sh` は kubectl のいまのコンテキストを使う。** 始める前にコンテキスト名とノードを表示し、ノードが 1 つでなければ（EKS など別のクラスタ、または届かないとき）止まる。`kubectl config use-context <k3s>` か `KUBECONFIG` で k3s に向けてから実行する。
- **§3 の構成のディレクトリが手元にないとき**（別のマシンで apply した、など）: 前回の `prepare.sh` が出力 `config_env` を `local/config.env` の先頭に写しているので、そこから作り直せる。`CONFIG_ENV` は絶対パスで渡す（`prepare.sh` は自分のディレクトリに移ってから読む）。ただし、ランナーのロールを足すときや JWKS を置き直すときは、構成と state が要る。

  ```sh
  grep -v -e '^STATECAIRN_PUBLIC_URL=' -e '^STATECAIRN_RUNNER_IMAGE=' deploy/k3s/local/config.env >deploy/k3s/local/aws.env
  CONFIG_ENV=$PWD/deploy/k3s/local/aws.env deploy/k3s/prepare.sh <API のイメージ@sha256:…> <ランナーのイメージ@sha256:…> "$(cat deploy/k3s/local/host)"
  ```

- **管理コマンドは `deploy/k3s/admin.sh <コマンド> [引数…]` で動かす。** DB への port-forward（手元の 15432。`STATECAIRN_ADMIN_DB_PORT` で変えられる）を裏で張り、`local/database.env` の接続文字列をそこへ向けて `statecairn-api` を動かし、終わったら閉じる。`statecairn-api` はリポジトリから `go build` する（Go が要る。ビルドしたバイナリを `STATECAIRN_API` で渡してもよい）。Postgres は LAN に出さない。
- 最初の Organization とトークン（[organization.md](../admin/organization.md) §1）: トークンを画面に出さず、CLI の設定ファイルに書く。ファイルがすでにあれば何もしない（上書きしない）。

  ```sh
  deploy/k3s/admin.sh bootstrap -organization <名前> -tfrc ~/.statecairn.tfrc    # -hostname を省くと <prepare.sh のホスト名>:30443
  export TF_CLI_CONFIG_FILE=~/.statecairn.tfrc SSL_CERT_FILE=$PWD/deploy/k3s/local/ca.crt
  ```

- ランナーのロール（Project ごと。[runner-credentials.md](../admin/runner-credentials.md) §1）: `deploy/k3s/admin.sh runner-setup -workspace ws-…` が、ServiceAccount（plan と apply）を `statecairn-runners` に作り、§3 の構成に貼る `module` のブロックを出力する。ポリシー（`data.aws_iam_policy_document`）を書いて apply する（ロールの名前は `<role_name_prefix><ServiceAccount 名>`）。同じ Project の 2 つ目からの Workspace では、ServiceAccount とロールはもうある（既定は Project 単位）。 全部の Workspace の名前を一度に出し、`for_each` で作るときは [runner-credentials.md](../admin/runner-credentials.md) §1 の `runner-service-accounts -organization 名前 -json`（`admin.sh` を前に付ける）。

### 5.1 GitHub App（PR で plan、merge で apply。任意）

`deploy/k3s-github` を `deploy/k3s` の代わりに apply する。GitHub の webhook だけを Cloudflare Tunnel でインターネットから届け、CLI・UI・ログインは LAN のまま。

- **前提**: Cloudflare のアカウントと、Cloudflare に追加したドメインがある。冒頭の前提（対応づけるリポジトリの write 権限を仲間に限る）を守る。PR を開ける人のコードが、このマシンで plan される。
- **Cloudflare は webhook の本文（リポジトリ名、PR のタイトル、コミットメッセージ、送信者）を見られる**（TLS は Cloudflare で終わる）。

1. **Tunnel を作る**（手元。ブラウザでのログインが要る）。`cloudflared` は Cloudflare のドキュメントの「Downloads」から入手し、GitHub のリリースの本文にある SHA-256 と照合する。

   ```sh
   cloudflared tunnel login                                   # 使うドメインを選ぶ
   cloudflared tunnel create statecairn-k3s                   # Tunnel の ID（UUID）と認証情報のファイルができる
   cloudflared tunnel route dns statecairn-k3s <webhook のホスト名>
   ```

   認証情報のファイル（`~/.cloudflared/<Tunnel の ID>.json`）は秘密。持つ人はだれでも、そのホスト名で Tunnel を動かせる。次の 3. で Secret にしたら、手元の写しは消す。

2. **GitHub App を作る**（[github-app.md](github-app.md) §2。違うところだけ書く）。

   | 項目 | 値 |
   |---|---|
   | Homepage URL / Callback URL | `https://<ノードのホスト名か IP>:30443` / `https://<ノードのホスト名か IP>:30443/app/login/callback`（GitHub はブラウザを戻すだけなので、LAN の URL でよい） |
   | Webhook | **Active**。URL は `https://<webhook のホスト名>/webhooks/github`、Content type は `application/json`、Secret は 4. の後に `deploy/k3s-github/local/webhook-secret` の中身（エディタで開いて写す。改行のない 64 文字。端末に表示しない） |
   | Repository permissions | Contents: Read-only、Pull requests: Read-only、Checks: Read and write |
   | Organization permissions | Members: Read-only |
   | Subscribe to events | Pull request、Push |

   使うリポジトリにだけインストールする（「Only select repositories」）。Client ID、Client secret、秘密鍵（`.pem`）を控える。

3. **Secret を作る**（中身を表示しない）。

   ```sh
   kubectl -n statecairn create secret generic statecairn-github --from-file=client-secret=<Client secret のファイル> --from-file=private-key.pem=<秘密鍵のファイル>
   kubectl -n statecairn create secret generic statecairn-cloudflared --from-file=credentials.json=<Tunnel の認証情報のファイル>
   ```

4. **設定を作って apply する**。

   ```sh
   deploy/k3s-github/prepare.sh <Tunnel の ID> <webhook のホスト名> <Client ID> <login>:<Organization の数値 ID>
   deploy/k3s/up.sh      # deploy/k3s-github/local/ があるので、GitHub App のオーバーレイを当てる
   kubectl -n statecairn logs deploy/statecairn-cloudflared | grep -i "registered tunnel connection"
   ```

   - App の Webhook の Secret に `local/webhook-secret` を写し、「Recent Deliveries」で ping を再配信して 2xx になることを見る。401 なら、まず写し間違いを疑う。
   - Organization の数値 ID と、チームの対応づけ（`link-team`）は github-app.md §4。
   - `up.sh` は `deploy/k3s-github/local/github.env` があれば `deploy/k3s-github` を当てる。手で `kubectl apply` する場合は、`deploy/k3s` の代わりに `deploy/k3s-github` に対して行う（`deploy/k3s` を apply すると、GitHub の設定が外れる）。

5. **Workspace をリポジトリに対応づける**（管理コマンド。App の設定を渡す）。

   ```sh
   export STATECAIRN_GITHUB_CLIENT_ID=<Client ID> STATECAIRN_GITHUB_PRIVATE_KEY_FILE=<秘密鍵のファイル>
   deploy/k3s/admin.sh link-github-repo -workspace ws-… -repo <OWNER>/<NAME> -branch main
   ```

   kubernetes.md §6.1 の注意（対応づけた Workspace では CLI からは speculative な plan だけ、リポジトリの名前を変えたら対応づけ直す）も同じ。

6. **Project 用の GitHub App（任意）**。Project の admin に対応づけを任せる場合（[github-app.md](github-app.md) §7）。

   ```sh
   kubectl -n statecairn create secret generic statecairn-github-project-apps --from-file=apps.json=<App の秘密の JSON のファイル>
   PROJECT_APPS=1 deploy/k3s-github/prepare.sh <4. と同じ引数>
   deploy/k3s/up.sh
   kubectl -n statecairn logs deploy/statecairn-api | grep "project GitHub Apps"   # 読み込んだ App の名前
   ```

   - App の webhook の URL は `https://<webhook のホスト名>/webhooks/github/apps/<名前>`。Tunnel の規則（`prepare.sh` が作る）は、`/webhooks/github` とこの形のパスだけを転送する。
   - 4. の `prepare.sh` を `PROJECT_APPS=1` なしで実行し直すと、設定が外れる。
   - App を足す・外すときは、Secret を置き換えて `kubectl -n statecairn rollout restart deploy/statecairn-api`。
   - 冒頭の前提は、Project 用の App を入れたリポジトリにも当てはまる。そのリポジトリに PR を開ける人のコードが、このマシンで plan される。

## 6. 運用

| こと | どうする |
|---|---|
| 証明書の更新 | 証明書は 397 日。`prepare.sh` は期限の 30 日前から止まるので、`deploy/k3s/prepare.sh --renew-certs` → `deploy/k3s/up.sh`（API を入れ替えて新しい証明書を読ませる。Secret の名前は変わらないので、`kubectl apply` だけでは API は古い証明書を使い続ける）。`up.sh` も期限の 30 日前から注意を出す |
| CA の更新 | 10 年。入れ替えるときは CLI の利用者の `SSL_CERT_FILE` も配り直す |
| ServiceAccount の署名鍵の入れ替え | §3 の最後 |
| 新しいチーム（Project）を迎える | [onboarding.md](../admin/onboarding.md) の順番（ServiceAccount と IAM ロールは §5 の `runner-setup`） |
| Postgres のバックアップ | 毎日 UTC の 18:00 に CronJob `statecairn-backup` が取り、暗号化してバックアップ用バケットに置く。確かめ方、手で取る方法、戻し方、訓練は [db-restore.md](../operate/db-restore.md)。読み取り専用のユーザー `statecairn_backup` は `up.sh` が作る |
| プロバイダの依存ロックファイル | 既定ですべての Workspace で必須（[organization.md](../admin/organization.md) §5）。外すときは `deploy/k3s/admin.sh set-provider-lock -workspace ws-… -required false` |
| GitHub の webhook | §5.1。Tunnel の認証情報や App の秘密を作り直したら、Secret を作り直して `deploy/k3s/up.sh`（API と `statecairn-cloudflared` を入れ替える） |
| Slack への通知 | Secret `statecairn-slack` を作って `deploy/k3s/up.sh`（[notifications.md](notifications.md)）。宛先を変えたら Secret を置き換えて `up.sh` |

## 7. EKS との違い（まとめ）

| | EKS | k3s |
|---|---|---|
| AWS の認証情報 | Pod Identity | web identity（k3s の ServiceAccount のトークン → STS） |
| 信頼の起点 | EKS（AWS が管理） | k3s の ServiceAccount の署名鍵（自宅のマシン）と、発行者の置き場（S3） |
| ランナーのノード | plan 用・apply 用に分ける | 1 ノード（信頼できる利用者だけ） |
| DB | RDS | クラスタの中の Postgres（PVC） |
| 入口 | ALB | LAN の NodePort（30443） |

## 8. 既知の点

Ubuntu 26.04 LTS と k3s v1.37.2+k3s1（containerd v2.3.7-k3s1）で見つかったもの。

- **AppArmor でコンテナの中のシグナルが拒否される。** Ubuntu の既定（`kernel.apparmor_restrict_unprivileged_unconfined=1`）では、コンテナのプロセスのラベルが `cri-containerd.apparmor.d//&unconfined` になり、containerd の既定のプロファイルが同じコンテナの中のプロセスどうしのシグナルを拒否する（`dmesg` に `apparmor="DENIED" operation="signal"`）。Postgres は初期化の途中で止まり、`pg_isready` が応答しなくなる。containerd の修正（containerd#14487）は、同梱の containerd を更新した k3s で入る（k3s#15079）。
  - それまでの回避: k3s#15079 に載っている、既定のプロファイルに `signal (send,receive) peer=cri-containerd.apparmor.d//&unconfined,` と `ptrace (trace,tracedby,read,readby) peer=cri-containerd.apparmor.d//&unconfined,` を足したものを `/etc/apparmor.d/cri-containerd.apparmor.d` に置き、`sudo apparmor_parser -r /etc/apparmor.d/cri-containerd.apparmor.d`。同じ名前のプロファイルが読み込まれていると containerd は自分のものを読み込まないので、**修正の入った k3s に上げたら、このファイルを消す**。sysctl を 0 にする回避は、ホスト全体の防御を緩めるので使わない。
  - 途中で止まった Postgres は、データの置き場（PVC）に初期化の途中の状態を残し、作り直しても `init.sh` を飛ばす（`Skipping initialization`）。最初の導入なら、`statefulset/postgres` を 0 にして PVC `postgres-data` を消し、作り直す。
- **新しい Pod の最初の数秒は、NetworkPolicy で許した相手にも届かない。** k3s の NetworkPolicy（kube-router）は、新しい Pod の IP を許可の ipset に足すまでに数秒かかり、その間の通信を拒否する（Kubernetes のドキュメント「Network Policies」の「Pod lifecycle」が述べている振る舞い）。migrate と sync-tool-versions は、DB に届かない間は 60 秒までつなぎ直す。バックアップの Job も、`pg_dump` の前に、届くまで待つ。
- **Postgres の Pod を作り直すと、API が 2 分ほど使えなくなる。** `postgres-0` を消したところ、新しい Pod は 1 秒後に接続を受け付けられる状態になったが、API からの接続は約 2 分間 dial timeout になった（SYN に応答がない）。その間 API は `/readyz` が失敗して Service から外れ、CLI は connection refused になった。2 つの API の Pod は、どちらも何もせずに戻った。NetworkPolicy（`postgres-ingress`）は API の namespace からの接続を許している。新しい Pod の IP への許可を kube-router が反映するまでの遅れと推定しているが、ノードの iptables や ipset は見ていない（推定）。データは失われない。ノードの再起動や Postgres の更新の後は、2 分ほど待つ。

