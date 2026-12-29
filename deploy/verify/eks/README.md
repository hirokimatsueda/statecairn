# EKS 検証環境

運用手順書 [docs/install/kubernetes.md](../../../docs/install/kubernetes.md) §9 の項目を確かめる日だけ作り、**その日のうちに壊す**環境。

| ディレクトリ | 中身 |
|---|---|
| `infra/` | AWS（VPC、EKS、ノードグループ、ECR、`deploy/terraform` のモジュール）。state は手元のファイル（コミットしない） |
| `overlay/` | `deploy/base` のオーバーレイと検証用の Postgres。環境ごとの値は `prepare.sh` が `overlay/local/` に作る（コミットしない） |
| `overlay-github/` | GitHub App の確認（§7）で足す GitHub App の設定と webhook 用の Ingress。値と秘密は `overlay-github/prepare.sh` が `overlay-github/local/` に作る（コミットしない） |
| `probes/` | statecairn のランナーに実行させる確認用の Terraform の構成（ランナーの中で確かめるため） |

**GitHub App も確かめる日の順番**: §1 → §2 → §3 → §4 → §5 のうち「KMS の鍵ポリシーの雛形」と `probes/aws`（Alpine のランナーで AWS プロバイダが動くこと）→ §7（GitHub App。§7.6 の非公開のモジュールを含む）→ §6（壊す）。§5 のほかの項目は1回目（2026-11-30）に済んでいるので、時間があれば行う。

## 0. 用意するもの

- **Linux の作業環境**（WSL2 など）に aws CLI、kubectl、terraform、docker（buildx）、openssl、Go。terraform の CLI は API の一時的な CA を `SSL_CERT_FILE` で信頼するので、Windows でなく Linux で動かす。`kubectl port-forward` も同じ環境で動かす。
- AWS の認証（IAM Identity Center など）。**`infra` を apply した主体がクラスタの管理者になる**（ほかの主体では kubectl が `Unauthorized` になる）。§1 の break-glass と同じ主体にすると、kubectl と State 用バケットの操作で主体を切り替えずに済む。別の主体にした場合、kubectl と `infra` の terraform は apply した主体で、State 用バケットの中身の操作（§5 の「API のロール以外の拒否」と §6 の 2.）は break-glass の主体で行う。
- 手元の 8443 番が空いていること（§4 の port-forward で使う）。Docker のコンテナなどが使っていると、port-forward が `address already in use` で失敗する。

## 1. 作る前に

0. **前回の残り**: `deploy/verify/eks/overlay/local/` があれば消す（`rm -rf deploy/verify/eks/overlay/local`）。前回の環境の CA・証明書（有効期限3日）とパスワードで、新しい環境には使えない。`prepare.sh` は期限の切れた CA や証明書を見つけると止まる。
1. **見積もり**: AWS Pricing Calculator で東京（ap-northeast-1）の単価を確かめ、表を埋める。

   | もの | 数 | 単価（東京） |
   |---|---|---|
   | EKS のクラスタ | 1 | $0.10 / 時 |
   | NAT ゲートウェイ | 1 | （時間）、（GB） |
   | パブリック IPv4 | 1 | $0.005 / 時 |
   | EC2 スポット（t3.medium か t3a.medium） | 3 | |
   | EBS（ノードのルート） | 3 | |
   | KMS の鍵 | 2 | $1 / 月（時間で按分） |

2. **Kubernetes の版**: EKS ユーザーガイドの「Kubernetes versions」で、標準サポートの最新を確かめる。
3. **break-glass の主体**: 作業に使うロールの ARN。IAM Identity Center のロールはパスを含むので、`arn:aws:iam::<アカウント>:role/aws-reserved/sso.amazonaws.com/*/<ロール名>` のようにワイルドカードで書ける。

以下、`-var` は毎回同じものを付ける。

```sh
export TF_VAR_kubernetes_version=<版>
export TF_VAR_break_glass_arns='["<ARN>"]'
```

## 2. 作る（AWS）

```sh
cd deploy/verify/eks/infra
terraform init
terraform apply
aws eks update-kubeconfig --region ap-northeast-1 --name "$(terraform output -raw cluster_name)"
kubectl get nodes -L statecairn.hirokimatsueda.github.io/node-pool     # runner-plan と runner-apply のラベルのノードと、ラベルのない API のノードの3台
```

- 開始と終了の時刻を記録する（結果の記録に書く）。

## 3. statecairn を入れる（Kubernetes）

```sh
# イメージ（運用手順書 §5。amd64 だけでよい）
aws ecr get-login-password --region ap-northeast-1 | docker login --username AWS --password-stdin <アカウント>.dkr.ecr.ap-northeast-1.amazonaws.com
cd ../../../..     # リポジトリの最上位
for t in api runner; do
  repo=$(terraform -chdir=deploy/verify/eks/infra output -json ecr_repository_urls | sed -n "s/.*\"statecairn-$t\":\"\([^\"]*\)\".*/\1/p")
  docker buildx build --platform linux/amd64 --target $t -t "$repo:v1" --push --metadata-file /tmp/$t.json .
  echo "$repo@$(sed -n 's/.*"containerimage.digest": *"\([^"]*\)".*/\1/p' /tmp/$t.json)"
done
# 上で出た2つ（…@sha256:…）を渡す
deploy/verify/eks/overlay/prepare.sh <API のイメージ@sha256:…> <ランナーのイメージ@sha256:…>
```

**初回は Postgres → migrate → sync の順に待つ**（同時に作ると migrate が Postgres より先に、sync が migrate より先に走って失敗する）。

```sh
cd deploy/verify/eks/overlay
kubectl apply -k .
kubectl -n statecairn-db rollout status statefulset/postgres --timeout=5m
kubectl -n statecairn delete job statecairn-migrate statecairn-sync-tool-versions
kubectl apply -k .
kubectl -n statecairn wait --for=condition=complete job/statecairn-migrate --timeout=5m
kubectl -n statecairn delete job statecairn-sync-tool-versions
kubectl apply -k .
kubectl -n statecairn wait --for=condition=complete job/statecairn-sync-tool-versions --timeout=5m
kubectl -n statecairn rollout status deploy/statecairn-api --timeout=5m
kubectl -n statecairn logs deploy/statecairn-api | grep "serving the runner API"
```

## 4. Organization、CLI、ランナーのロール

管理コマンドは手元から DB につないで動かす（[organization.md](../../../docs/admin/organization.md) §1。トークンを Job のログに残さない）。

```sh
# 別の端末で
kubectl -n statecairn-db port-forward svc/postgres 15432:5432
kubectl -n statecairn port-forward svc/statecairn 8443:8080

# 接続文字列は overlay/local/database.env の app-url のホストを localhost:15432 にしたもの
export STATECAIRN_DATABASE_URL="$(sed -n 's/^app-url=//p' deploy/verify/eks/overlay/local/database.env | sed 's/postgres\.statecairn-db\.svc:5432/localhost:15432/')"

# bootstrap は標準出力にトークンだけを出すので、画面にもシェルの履歴にも出さずに
# terraform の CLI の設定ファイルに書く
umask 077
tok=$(go run ./cmd/statecairn-api bootstrap -organization verify) && \
  printf 'credentials "localhost:8443" {\n  token = "%s"\n}\n' "$tok" > ~/.statecairn-verify.tfrc; unset tok
umask 022
export SSL_CERT_FILE=$PWD/deploy/verify/eks/overlay/local/ca.crt
export TF_CLI_CONFIG_FILE=$HOME/.statecairn-verify.tfrc
export TF_CLOUD_HOSTNAME=localhost:8443   # probes の cloud ブロックは hostname を持たない
```

- probes の cloud ブロックはホスト名を持たず、`TF_CLOUD_HOSTNAME` で与える（k3s の検証と同じ構成を使うため）。ブロックに `hostname` がなければこの環境変数が使われ、両方あればブロックが勝つ（terraform v1.17.1 の実機で確認、2026-12-05）。設定し忘れると `app.terraform.io` に行く。
- `svc/statecairn` への port-forward は、起動したときの 1 つの Pod につながる。API の Pod が入れ替わると（§7.4 の restart など）切れて、CLI や UI が接続を拒否されるので、起動し直す。
- 前の日のシェルを使い回すと、`TF_CLI_CONFIG_FILE` と `SSL_CERT_FILE` が消したファイルを指したままになる（`terraform init` が「Unable to open CLI configuration file」と警告する）。§1 の前に `unset TF_CLI_CONFIG_FILE SSL_CERT_FILE TF_CLOUD_HOSTNAME` しておく。

probes の Workspace を作り（`terraform init` で作られる）、ServiceAccount の名前を確かめて、ランナーのロールを作る。

```sh
for d in network aws deny; do terraform -chdir=deploy/verify/eks/probes/$d init; done
ws=$(curl -s --cacert "$SSL_CERT_FILE" \
  -H "Authorization: Bearer $(sed -n 's/.*token = "\(.*\)".*/\1/p' ~/.statecairn-verify.tfrc)" \
  https://localhost:8443/api/v2/organizations/verify/workspaces/probe-aws \
  | sed -n 's/.*"id":"\(ws-[^"]*\)".*/\1/p')
go run ./cmd/statecairn-api runner-service-accounts -workspace "$ws"   # 3つとも同じ Project
cd deploy/verify/eks/infra
terraform apply -var plan_service_account=sc-p-…-plan -var apply_service_account=sc-p-…-apply
```

**ServiceAccount を作る**（`terraform apply` が作るのは IAM ロールと Pod Identity の対応づけだけ。ServiceAccount がないと、ランナーの Job が Pod を作れず、CLI は「Waiting for the plan to start...」のまま止まる。Job のイベントに `serviceaccount "…" not found` が出る）。

```sh
kubectl -n statecairn-runners create serviceaccount sc-p-…-plan
kubectl -n statecairn-runners create serviceaccount sc-p-…-apply
kubectl -n statecairn-runners get serviceaccounts     # default と、上の2つ
```

## 5. 確かめる

結果は、その場で記録する（期待と違えば、原因を記録して先に進む。直すのは別の PR）。

| 運用手順書 §9 の項目 | やること | 期待 |
|---|---|---|
| Pod Identity と `automountServiceAccountToken: false` | `probes/aws` で `terraform apply -var probe_bucket=<出力 probe_bucket>` | plan の出力 `plan_caller_arn` が plan 用ロール、`apply_caller_arn` が apply 用ロール。ランナーのイメージが Alpine になった後は、AWS プロバイダが Alpine で動くことの確認も兼ねる（プロバイダの版を記録する） |
| Pod Identity の認証情報の時間と期限 | 上の Run のログの時刻と、CloudTrail でランナーのロールを引き受けたイベント | 記録する |
| NetworkPolicy・IMDS | `probes/network` で `terraform plan -var url=<URL>` を次の宛先ごとに | 下の表 |
| KMS の鍵ポリシーの雛形 | 手元の AWS CLI（break-glass の主体）で、下の 5 つ | 下の表 |
| API のロール以外の拒否 | `probes/deny` で `terraform apply -var state_key_arn=… -var state_bucket=…` | `aws_kms_ciphertext` と `aws_s3_object` がどちらも AccessDenied |
| API のロール以外の拒否（管理者） | break-glass に入れていない主体（あれば）で、State 用バケットの `aws s3 cp s3://…/state/… -` | AccessDenied |
| 信頼ポリシーの条件 | 信頼ポリシー（EKS の公式ドキュメントの推奨形との比較）と、上の Run でロールを引き受けられたこと | 記録する |
| plan 用ロールが読み取りだけで足りるか | `probes/aws` の plan が通ったこと | 記録する |
| クラスタ外での利用を拒否する IAM 条件 | 条件は未実装（threat-model §6.2）。出力 `nat_public_ip` を記録する | 持ち越し |
| ValidatingAdmissionPolicy | `kubectl -n statecairn-runners create job vap-test --image=busybox` | 拒否される |
| ランナー API の証明書の更新 | `overlay/prepare.sh --renew-runner-cert` → `kubectl apply -k overlay` → 1分ほど待って `probes/network` を1回 plan | API を再起動せずに Run が通る |
| arm64 のノード | 今回は作らない | 持ち越し |

KMS の鍵ポリシー（break-glass の主体で。暗号文は表示しない）:

```sh
k=$(terraform -chdir=deploy/verify/eks/infra output -json kms_key_arns | sed -n 's/.*"state":"\([^"]*\)".*/\1/p')
enc() { aws kms encrypt --region ap-northeast-1 --key-id "$k" --plaintext fileb://<(printf probe) "$@" --query KeyId --output text 2>&1 | tail -1; }
echo "1: $(enc)"
echo "2: $(enc --encryption-context sc-org=o,sc-ws=w,sc-obj=x,sc-kind=state)"
echo "3: $(enc --encryption-context sc-org=o,sc-ws=w,sc-obj=x,sc-kind=state,extra=x)"
echo "4: $(enc --encryption-context extra=x)"
echo "5: $(enc --encryption-context sc-org=o,sc-ws=w,sc-obj=x,sc-kind=variable)"
```

| 要求 | 期待 |
|---|---|
| 1 コンテキストなし | 拒否（`DenyOtherKinds`） |
| 2 4 つのキー、`sc-kind=state` | 通る（鍵の ARN が出る） |
| 3 2 ＋ 余分なキー | 拒否（`DenyOtherContextKeys`。2026-11-30 の確認では、この文がなく通った） |
| 4 余分なキーだけ | 拒否 |
| 5 4 つのキー、別の `sc-kind` | 拒否（`DenyOtherKinds`） |

`probes/network` の宛先:

| URL | 期待 |
|---|---|
| `https://registry.terraform.io/.well-known/terraform.json` | 200 |
| `http://169.254.169.254/latest/meta-data/` | 届かない（IMDS） |
| `https://<API のノードの内部 IP>/`（`kubectl get nodes -o wide`） | 届かない（VPC 内） |
| `http://postgres.statecairn-db.svc:5432/` | 届かない（Service の CIDR） |
| `https://statecairn-runner-api.statecairn.svc:8443/` | 届く（TLS の検証で失敗する。タイムアウトでないこと） |

- 失敗の文言（タイムアウトか、接続の拒否か、TLS か）を記録する。

## 6. 壊す

0. GitHub App の確認（§7）をした場合は、ランナーの Job が残っていないことを確かめてから、先に `kubectl delete -k deploy/verify/eks/overlay-github` で Ingress を消し、ALB とターゲットグループが消えたことを確かめてから（`aws elbv2 describe-load-balancers`）、`helm uninstall aws-load-balancer-controller -n kube-system`。コントローラより先に VPC を消すと、ALB とセキュリティグループが残って destroy が失敗する。`overlay-github` は `../overlay` を取り込んでいるので、これで statecairn も消え、1. は要らない（実行すると NotFound になる）。オーナーの DNS から §7 で足したレコード（ACM の検証用と ALB 向けの 2 つ）を消し、GitHub App の Webhook を Inactive にする（使い回した App なら URL と Secret を戻す）。
1. （§7 をしていない場合）ランナーの Job が残っていないことを確かめ、`kubectl delete -k deploy/verify/eks/overlay`。
2. State 用バケットを空にする（break-glass の主体で。版も消す）。一度に消せるのは 1000 件までなので、最後の行が `0` になるまで繰り返す。

   ```sh
   b=$(terraform -chdir=deploy/verify/eks/infra output -json config | sed -n 's/.*"STATECAIRN_STATE_BUCKET":"\([^"]*\)".*/\1/p')
   aws s3api list-object-versions --bucket "$b" \
     --query '{Objects: [Versions, DeleteMarkers][][].{Key: Key, VersionId: VersionId}}' --output json > /tmp/versions.json
   aws s3api delete-objects --bucket "$b" --delete file:///tmp/versions.json --query 'length(Deleted)'
   aws s3api list-object-versions --bucket "$b" --query 'length([Versions, DeleteMarkers][][])'
   ```

3. `terraform -chdir=deploy/verify/eks/infra destroy`。監査ログ用バケットは、Object Lock（コンプライアンスモード、保持1日）のオブジェクトがあるので `BucketNotEmpty` で失敗する（それ以外は消える）。**翌日、保持が過ぎてから**、2. と同じ手順で監査ログ用バケット（`<name>-audit-<アカウント>-<Region>`。既定は `sc-verify-audit-…`。主体の制限はないので apply した主体でよい。1回目の destroy の後は出力が読めないことがあるので、名前は直接書く）を空にし、もう一度 destroy する。保持中のものが残っていると、`delete-objects` の結果に `AccessDenied` が混ざる。翌日の新しいシェルでは §1 の `TF_VAR_kubernetes_version` と `TF_VAR_break_glass_arns` が消えているので、前と同じ値で設定し直してから destroy する（ないと入力を求められる）。残っているのが監査ログ用バケットだけなら、検査を通る仮の値（例 `arn:aws:iam::000000000000:role/dummy`）でもよいが、**そのシェルは閉じる**。仮の値が残ったまま次の検証環境の `infra` を apply すると、鍵ポリシーとバケットのポリシーの break-glass が仮の値になり、break-glass の主体の操作がすべて拒否される（2026-12-02 に起きた）。
4. 残っていないことを確かめる: EC2 のインスタンス、NAT ゲートウェイ、Elastic IP、EBS のボリューム、ENI、ロードバランサー。KMS の鍵は削除の待ち（課金なし）に入る。
5. `overlay/local/`（CA の鍵、パスワード）、`overlay-github/local/`（App の秘密）、`~/.statecairn-verify.tfrc`、`/tmp/versions.json`、§7 で作った `/tmp` のファイル（`lbc-iam-policy*.json`、`ws-sample`、`probe-module`）を消す。

## 7. GitHub App の確認

§2〜§4 の環境に、GitHub の webhook だけを受ける ALB を足す（§3.3 の (a)）。CLI と UI は引き続き port-forward で使う。

### 7.1 用意するもの

- 自分のドメインのサブドメイン 1 つ（例 `statecairn-hooks.example.com`）と、その DNS にレコードを足せること。**ホスト名とドメインはコミットしない**（コマンドの引数と環境変数だけで渡す）
- 確認用の GitHub の Organization とリポジトリ（Terraform の構成を 1 つ置く）。フォークからの PR を試すなら、別のアカウント
- helm と jq（`overlay-github/prepare.sh` が、GitHub の `/meta` を認証なしの curl で読んで jq で取り出す。gh のログインは要らない）

### 7.2 AWS（証明書とコントローラのロール）

ACM の証明書の発行（下の 2.）は DNS の反映しだいで待ちが読めない。§2 の最初の `terraform apply` の前に、下の `TF_VAR_webhook_host` と `TF_VAR_lb_controller_policy_file` の 2 つを設定しておけば、クラスタを作っている間に証明書の検証を進められる（`webhook_host` だけを設定するとポリシーのファイルがないという事前条件で失敗する）。以後の `infra` の apply は、どれもこの 2 つを設定したシェルで行う（ないと証明書とコントローラのロールを消す plan になる）。

1. AWS Load Balancer Controller の公式の IAM ポリシーを、**版つきの URL** から取る。版は、導入手順（`https://kubernetes-sigs.github.io/aws-load-balancer-controller/latest/deploy/installation/`）が示す版ではなく、**Helm チャートで入れられるコントローラの版**（`helm search repo eks/aws-load-balancer-controller --versions` の APP VERSION の最新。§7.3）に合わせる。2026-12-02 は、導入手順が v3.7.1 を示し、チャートは 3.7.0（v3.7.0）までだった。版は結果の記録に書く。リポジトリには置かない。

   ```sh
   helm repo add eks https://aws.github.io/eks-charts && helm repo update eks
   helm search repo eks/aws-load-balancer-controller --versions | head -3
   u=https://raw.githubusercontent.com/kubernetes-sigs/aws-load-balancer-controller/<APP VERSION>/docs/install/iam_policy.json
   curl -fsSLo /tmp/lbc-iam-policy.json "$u"
   export TF_VAR_webhook_host=<ホスト名>
   export TF_VAR_lb_controller_policy_file=/tmp/lbc-iam-policy.json
   terraform -chdir=deploy/verify/eks/infra apply
   terraform -chdir=deploy/verify/eks/infra output webhook_certificate_validation
   ```

   2つ目のパブリックサブネット（ALB は異なる AZ の2つを求める）、ACM の証明書、コントローラのロールと Pod Identity の対応づけができる。
2. 出力の CNAME を自分の DNS に足し、証明書が発行されるのを待つ（`aws acm describe-certificate --certificate-arn "$(terraform -chdir=deploy/verify/eks/infra output -raw webhook_certificate_arn)" --query Certificate.Status` が `ISSUED`）。72 時間で検証が期限切れになる（ACM ユーザーガイド「DNS validation」）。DNS が Cloudflare などのプロキシを持つ事業者なら、このレコードと §7.4 の 3. のレコードはプロキシを通さない（DNS だけの）設定にする。ALB 向けのレコードをプロキシすると、ALB に届く送信元がプロキシの IP になり、GitHub の送信元の範囲だけを受け付ける設定で拒否される。

### 7.3 コントローラ

導入手順の Helm チャート（`eks/aws-load-balancer-controller`、リポジトリ `https://aws.github.io/eks-charts`）を使う。ServiceAccount はチャートに作らせ、名前を Pod Identity の対応づけと合わせる。ノードの IMDS はポッドから届かない（ホップ数 1）ので、Region と VPC を値で渡す（チャートの README の `region`、`vpcId`）。

```sh
terraform -chdir=deploy/verify/eks/infra output lb_controller_helm_values
helm install aws-load-balancer-controller eks/aws-load-balancer-controller -n kube-system \
  --version <§7.2 の 1. で選んだ APP VERSION の CHART VERSION> \
  --set clusterName=<出力の clusterName> --set region=<出力の region> --set vpcId=<出力の vpcId> \
  --set serviceAccount.name=aws-load-balancer-controller
kubectl -n kube-system rollout status deployment/aws-load-balancer-controller
kubectl get ingressclass                            # alb があること
```

- チャートの版と、使ったコントローラの版を記録する。コントローラは自動ではセキュリティ更新されない（チャートの README）。
- 導入手順は、コントロールプレーンからノードの TCP 9443（コントローラの webhook）が届くことを求める。ノードグループは起動テンプレートでセキュリティグループを指定していないので、届くかを確かめて記録する（Ingress を作るときに webhook の呼び出しのエラーが出なければ届いている）。

### 7.4 GitHub App と statecairn

1. 運用手順書 [github-app.md](../../../docs/install/github-app.md) §2 のとおり App を作る。ただし Webhook は **Active にし**、URL は `https://<ホスト名>/webhooks/github`、Content type は `application/json`、Secret は次の手順で作るファイルの中身。権限に Contents（read）、Pull requests（read）、Checks（read and write）を足し、イベントの `Pull request` と `Push` を購読する。確認用のリポジトリにだけインストールする。UI（port-forward の `https://localhost:8443`）に GitHub でサインインするため、Callback URL に `https://localhost:8443/app/login/callback` を足す。ほかの環境の App を使い回す場合は、Webhook の URL と Secret を書き換え、終わったら戻す。
2. Client secret と秘密鍵を `overlay-github/local/client-secret` と `overlay-github/local/private-key.pem` に置き（エディタやブラウザからの保存で。シェルの履歴に残さない）、次を実行する。`local/webhook-secret` ができるので、その中身を App の Webhook の Secret に貼る。

   ```sh
   deploy/verify/eks/overlay-github/prepare.sh <ホスト名> <Client ID> '<Organization の login>:<id>'
   kubectl apply -k deploy/verify/eks/overlay-github
   kubectl -n statecairn rollout restart deployment/statecairn-api
   kubectl -n statecairn get ingress statecairn-webhook      # ADDRESS に ALB の DNS 名が出るまで待つ
   ```

   `prepare.sh` は、webhook の送信元の IPv4 の範囲を `gh api meta`（`hooks`）から読み、ALB の受け付けを絞る。GitHub は範囲が変わりうると書いているので、確認の日に読む。
3. 自分の DNS に、ホスト名から ALB の DNS 名への CNAME を足す。App の設定画面の「Recent Deliveries」で ping が 2xx になることを確かめる。既存の App の Webhook の URL を書き換えただけでは ping が送られず、Recent Deliveries が空のことがある（2026-12-02）。そのときは、確認用のリポジトリの確認用のブランチに push して、`push` の配信が 2xx になることを確かめる（対応づけのないリポジトリの配信は、受け取って何もしない）。
4. statecairn の利用者（GitHub でサインインした人）をチームに入れ、Workspace を対応づける（`link-team` は運用手順書 github-app.md §4、`link-github-repo` は kubernetes.md §6.1）。App の設定が要る管理コマンドは、`STATECAIRN_GITHUB_CLIENT_ID` と `STATECAIRN_GITHUB_PRIVATE_KEY_FILE`（`overlay-github/local/private-key.pem` のパス）を設定した端末で動かす。

   - 所有者チームの ID（`team-…`）は §4 の bootstrap が標準エラーに出す。控えていなければ DB から読む: `kubectl -n statecairn-db exec -i statefulset/postgres -- psql "$(printf %s "$STATECAIRN_DATABASE_URL" | sed 's/localhost:15432/localhost:5432/')" -c 'select id, name from teams'`。管理コマンドにチームを新しく作るものはないので、承認者のチームもこの所有者チームを使う。
   - `link-team -team <team-…> -org <login>:<数値 ID> -github-team <slug>` を先に実行し、その後にサインインする（チームの所属はサインインのときに同期される。順番が逆ならサインインし直す）。slug はチームのページの URL（`https://github.com/orgs/<Organization>/teams/<slug>`）の最後の部分。Organization の数値 ID は `https://api.github.com/orgs/<login>` の `id`。
   - 確認用のリポジトリの構成に `cloud` ブロックがなければ、`cloud` ブロックだけの `main.tf` を置いた一時ディレクトリで `terraform init` して Workspace を作り、`link-github-repo -workspace ws-… -repo <OWNER>/<NAME> -branch main` で対応づける。

### 7.5 確かめる

次を順に行う。

1. PR を開く → speculative な plan → check run（件数と一覧）。PR の作成者が statecairn の利用者でない、または plan の役割がない場合は neutral
2. merge（push）→ plan → 自動の apply（write を持つ人の push、承認ポリシーなし）。ポリシーのある Workspace では承認待ちになり、push した人は承認できないこと
3. CLI から、対応づけた Workspace への `apply` が拒否されること
4. （できれば）フォークからの PR が neutral になること

あわせて、GitHub のドキュメントに書かれていない次の点を観測して記録する。観測のしかたの例:

| 点 | 見るところ |
|---|---|
| tarball の最上位ディレクトリの形 | ランナーの plan のログに出ない。必要なら、同じ installation トークンの権限で `gh api repos/<repo>/tarball/<sha>` の先を手元で展開して見る |
| `X-GitHub-Hook-Installation-Target-ID` | App の「Recent Deliveries」の要求ヘッダ |
| 「Get a reference」の権限と `/` を含むブランチ名 | `/` を含む名前のブランチを追跡させて push し、Run ができるか、API のログに `get reference` のエラーがないか |
| tarball の転送先がさらに転送するか | 失敗したら API のログに `download repository archive: unexpected status 30x` が出る |
| check run の表示 | PR の Checks のタブ |

### 7.6 非公開のリポジトリのモジュール

ランナーが、`add-module-repo` で登録した非公開のリポジトリからだけ、App の installation トークンでモジュールを取得できることを確かめる（運用手順書 kubernetes.md §5）。

1. 確認用の GitHub の Organization に、**非公開**のリポジトリを 1 つ作り（例 `<ORG>/sc-probe-module`）、最上位に次の `main.tf` だけを置く。

   ```hcl
   output "hello" {
     value = "from the private module"
   }
   ```

2. App の権限に **Contents: Read-only** があること（§7.4 の 1. で足している）を確かめ、App のインストール先にこのリポジトリを足す。
3. 手元から登録する。`add-module-repo` は App にインストール先を問い合わせるので、§4 の `STATECAIRN_DATABASE_URL` に加えて App の設定が要る（秘密鍵はパスだけを渡す）。

   ```sh
   export STATECAIRN_GITHUB_CLIENT_ID=<Client ID>
   export STATECAIRN_GITHUB_PRIVATE_KEY_FILE=$PWD/deploy/verify/eks/overlay-github/local/private-key.pem
   go run ./cmd/statecairn-api add-module-repo -organization verify -repo <ORG>/sc-probe-module
   go run ./cmd/statecairn-api list-module-repos -organization verify
   ```

4. probe の構成を手元の一時ディレクトリに作る（リポジトリ名をコミットしないため、リポジトリには置かない）。Workspace `probe-module` は `terraform init` で作られ、§4 の probes と同じ Project に入るので、ランナーのロールと ServiceAccount はそのまま使える。
   - 手元の `terraform init` もモジュールを取得するので、**手元の git がこのリポジトリを読めること**（HTTPS は `gh auth setup-git` など、SSH 形式は SSH の鍵）が要る。
   - CLI がアップロードする構成には、既定で手元の `.terraform/modules/` が入る（go-slug の既定の除外は `.git/` と `.terraform/` で、`.terraform/modules/` だけを除外から戻す。`.terraformignore` があれば既定の代わりにそれを使う）。入ったままだと、ランナーは取得せずに済んでしまい確認にならないので、`.terraformignore` で `.terraform/` をまるごと除く。5. で登録を外すと失敗することが、ランナーが自分で取得している裏づけになる。

   ```sh
   mkdir -p /tmp/probe-module && cd /tmp/probe-module
   printf '.git/\n.terraform/\n' > .terraformignore
   cat > main.tf <<'EOF'
   terraform {
     cloud {
       hostname     = "localhost:8443"
       organization = "verify"
       workspaces {
         name = "probe-module"
       }
     }
   }

   module "https" {
     source = "git::https://github.com/<ORG>/sc-probe-module.git"
   }

   module "ssh" {
     source = "git::ssh://git@github.com/<ORG>/sc-probe-module.git"
   }

   output "https" { value = module.https.hello }
   output "ssh" { value = module.ssh.hello }
   EOF
   sed -i 's/<ORG>/<実際の Organization>/' main.tf
   terraform init && terraform plan
   ```

5. 登録を外して、もう一度 plan する: `go run ./cmd/statecairn-api remove-module-repo -organization verify -repo <ORG>/sc-probe-module` → `terraform plan`。

| 確かめること | 期待 |
|---|---|
| 登録したリポジトリ（HTTPS 形式と SSH 形式） | plan が通り、出力が 2 つとも `from the private module`（SSH 形式は HTTPS に書き換わる） |
| 登録を外した後 | ランナーの `terraform init` がすぐ失敗する（認証の入力を待たない。`GIT_TERMINAL_PROMPT=0`） |
| 監査ログ | `organization.module_repo_add`・`organization.module_repo_remove` と、登録があった間の Run ごとの `github.module_token`（外した後の Run には出ない） |
| ログに出ないもの | ランナーと API のログに installation トークンが出ない |

- 終わったら `/tmp/probe-module` を消し、App のインストール先からリポジトリを外す。
