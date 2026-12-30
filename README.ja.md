<p align="center">
  <img src="docs/images/statecairn-logo.png" alt="statecairn" width="360">
</p>

# statecairn

[English](README.md) | 日本語

> **本プロジェクトは個人による非公式のプロジェクトであり、HashiCorp, Inc. および IBM とは一切関係がありません。両社の承認や支援も受けていません。**
> **This is an unofficial, independent project. It is not affiliated with, endorsed by, or sponsored by HashiCorp, Inc. or IBM.**

statecairn は、Terraform の State と Run を扱う、小さなセルフホストの実行基盤です。Terraform CLI の `cloud` ブロックからそのまま使えます。

> **個人による実験的なプロジェクトです。** statecairn は、小さくて人がレビューしきれるコードでどこまでできるかを確かめるための、1 人による未完成の試みです。本番での利用の実績はなく、サポートも、保守やセキュリティの修正を続ける約束もありません。Issue や Pull Request に返事ができないこともあります。読んで、試して、参考にしてもらうために公開しています。実際のインフラに使うことを考える場合は、State とクラウドの認証情報を扱うソフトウェアであることを踏まえてください。

## 使っている様子

`cloud` ブロックを statecairn に向けると、`terraform plan` がクラスタの中のランナーで動きます。

```hcl
terraform {
  cloud {
    hostname     = "statecairn.example.com"
    organization = "example-org"
    workspaces {
      name = "app-prod"
    }
  }
}
```

```console
$ terraform plan
Running plan in HCP Terraform. Output will stream here. Pressing Ctrl-C
will stop streaming the logs, but will not stop the plan running remotely.

Preparing the remote plan...

To view this run in a browser, visit:
https://statecairn.example.com/app/example-org/app-prod/runs/run-K3UpxP05WhxAkHb9

Waiting for the plan to start...

statecairn: this workspace requires the dependency lock file (.terraform.lock.hcl) in the working directory: terraform init runs with -lockfile=readonly. Commit the lock file that terraform init writes, with the checksums of the runners' platforms (linux_amd64, linux_arm64)
Initializing the backend...

Successfully configured the backend "local"! Terraform will automatically
use this backend unless the backend configuration changes.

Initializing provider plugins...
- terraform.io/builtin/terraform is built in to Terraform

Terraform has been successfully initialized!

Terraform used the selected providers to generate the following execution
plan. Resource actions are indicated with the following symbols:
  + create

Terraform will perform the following actions:

  # terraform_data.bucket will be created
  + resource "terraform_data" "bucket" {
      + id     = (known after apply)
      + input  = "example-logs"
      + output = (known after apply)
    }

  # terraform_data.queue will be created
  + resource "terraform_data" "queue" {
      + id     = (known after apply)
      + input  = "example-events"
      + output = (known after apply)
    }

Plan: 2 to add, 0 to change, 0 to destroy.

Changes to Outputs:
  + bucket = (known after apply)
```

apply する Run は、Web の UI で承認を待ちます。承認する人は、同じ画面で plan のログと、適用される構成の SHA-256 を確かめられます。

<p align="center">
  <img src="docs/images/ui-run.png" alt="Run の画面。チーム approvers の承認を 1 つ待っている Run と、Approve・Reject のボタン、構成の SHA-256、plan のログ" width="800">
</p>

Organization の Workspace の一覧です。Project、タグ、最新の Run の状態が並びます。

<p align="center">
  <img src="docs/images/ui-workspaces.png" alt="example-org の Workspace の一覧。Project の Applications と Network にある 4 つの Workspace と、env のタグ、リモート実行、最新の Run の状態" width="800">
</p>

上の出力は、statecairn に対して実際に実行した `terraform plan`（Terraform 1.17.1）のもので、ホスト名だけを置き換えています。スクリーンショットは見本のデータです。

## コンセプト

statecairn は、`cloud` ブロックを自分たちで運用する基盤の上で使いたく、機能がそろったものより、全体をレビューできる小さなものを選びたいチームのためのものです。設計の判断の多くは、次の 3 つの考え方から来ています。

### 1. Web の面を小さくし、管理の操作はネットワークに出さない

- 外に出すのは、利用者に必要なものだけです。Terraform CLI が使う API、GitHub の webhook、Web の UI の 3 つです。CLI の経路と webhook の経路は、別の Ingress に分けられます。
- Web の UI は、主に Workspace、Run、ログ、変数を見るためのものです。UI で変えられるのは、Run の操作（承認、確定、破棄）、GitHub と連携した Workspace で追跡ブランチへの最新の push から Run を始めること、Workspace のタグ、そして Project の管理者による、その Project の GitHub App が届くリポジトリへの Workspace の対応づけと、Project の通知で送る出来事の選択だけです。画面はサーバーで組み立て、JavaScript を使うのはログの画面だけです。
- 管理の操作には、HTTP の API も Web のフォームもありません。チームと役割、トークン、承認ポリシー、Workspace と GitHub のリポジトリの対応づけ、ドリフトの確認、ランナーのスコープ、上限は、どれも `statecairn-api` のサブコマンドで設定します。実行するのは、DB に届く運用者の端末からです。変更はすべて監査ログに残ります。
- Run は、別の namespace の使い捨ての Kubernetes の Job で実行します。API の Pod には、利用者のクラウドのリソースを変える権限がありません。

### 2. 依存を最小にする

- コードは Go で、ほとんどが標準ライブラリです。Kubernetes と GitHub の API は `net/http` で直接呼びます。UI は埋め込んだ静的な HTML で、フロントエンドのビルドはありません。
- 使ってよい外部のモジュールは 3 つだけです。どれも承認を受け、理由とともに [`docs/about/dependencies.md`](docs/about/dependencies.md) に記録しています。
  - Postgres のドライバ（pgx）
  - ProtonMail/go-crypto。運用者が Terraform の版を登録するときに、配布物の署名を確かめるためだけに使います
  - AWS SDK for Go v2 の一部（KMS、S3、STS）。import するのは 1 つのパッケージだけです。これらの範囲はテストで確かめています。
- 暗号には Go の標準の `crypto` パッケージだけを使います。

### 3. 対応する対象を絞り、考えることを減らす

statecairn は、それぞれの部分で 1 つの選択肢だけに対応します。考えること、テストすること、守るものを減らすためです。

- **CLI:** Terraform だけです。対応する版は [`docs/reference/compat-matrix.md`](docs/reference/compat-matrix.md) にあります。OpenTofu には対応しません。
- **VCS:** GitHub App による github.com だけです。GitHub Enterprise Server と、ほかの VCS には対応しません。
- **基盤:** AWS EKS と、RDS の Postgres、KMS、S3 です。AWS の認証情報は EKS Pod Identity から取り、静的なアクセスキーは使えません。自宅や小さな組織のための 1 ノードの k3s でも動きます。この場合も KMS と S3 を使います。

## 何を信用し、何を不便にしたか

statecairn が守る相手は、各チームの利用者とインターネットです。次の人とサービスからは守りません。合うかどうかを決める前に読んでください。詳しい理由と残るリスクは[脅威モデル](docs/about/threat-model.md)の §2 と §7 にあります。

### 信用するもの

下の図は、表の要約です。矢印はデータの流れを示します。

```mermaid
flowchart LR
  subgraph protect["守る相手"]
    USERS["各チームの利用者"]
    NET["インターネット"]
  end
  subgraph sc["statecairn"]
    API["API と Web UI"]
    RUN["ランナー<br/>（Run ごとの Job）"]
  end
  subgraph partial["決めた範囲だけ信用する"]
    GH["GitHub<br/>本人確認と署名付きの webhook は信用する<br/>リポジトリの write 権限は信用しない"]
    CF["Cloudflare（k3s だけ）<br/>webhook の経路だけ"]
    SLACK["Slack<br/>名前と状態だけを送る"]
    HC["HashiCorp の配布物<br/>署名とハッシュで確かめる"]
  end
  subgraph trusted["信用する（防御の対象にしない）"]
    AWS["AWS<br/>KMS・STS・S3・RDS"]
    OPS["Kubernetes と AWS の運用者"]
    OWNER["Organization の owner"]
  end
  USERS -->|"terraform CLI と Web UI<br/>トークンと役割で制限"| API
  NET -.->|webhook だけ| CF --> API
  GH -->|サインイン・webhook| API
  API -->|通知| SLACK
  HC -->|Terraform・プロバイダ| RUN
  sc --> AWS
```

| 人・サービス | できること | statecairn の扱い |
|---|---|---|
| AWS（KMS、STS、S3、RDS） | その上で動くものすべて | 基盤として信用します。State は、DB と別に管理する KMS の鍵で暗号化します |
| Kubernetes と AWS の運用者 | Secret を読む。ランナーの ServiceAccount と IAM ロールを作る | 信用し、防御の対象にしません。statecairn は IAM ロールを作る権限を持ちません |
| Organization の owner | statecairn のすべて | 管理の操作は DB に届く端末からだけ行い、監査ログに残します |
| GitHub | サインイン、チームの所属、署名付きの webhook | 利用者がだれかは信用します。**リポジトリの write 権限は信用しません**。フォークからの PR は拒否し、apply するブランチにはブランチ保護を推奨します |
| Slack（通知を使う場合） | Workspace の名前、Run の状態、リンクを見る | Webhook の URL は秘密として扱います。ログ、メッセージ、変数の値は送りません |
| Cloudflare（k3s で webhook を受ける場合だけ） | webhook の本文を見る | 転送するのは webhook の経路だけです |
| HashiCorp の配布物 | Terraform とプロバイダが利用者のコードを動かす | Terraform は版を登録するときに署名とハッシュを確かめます。プロバイダはロックファイルで照合します |

### わざと不便にしたもの

| 不便なこと | 理由 | 代わりにできること |
|---|---|---|
| ビルド済みのコンテナイメージやバイナリを配布しない | 公開したイメージは、中のパッケージが修正されるたびに作り直す必要があります。再配布すると、GPL などのパッケージのソースやライセンスの表示を提供する義務も生じます | リリースのタグから `deploy/release/build.sh` で 2 つのイメージをビルドし（それぞれ数分）、自分のレジストリに push するか、k3s のノードに取り込む |
| Helm のチャートがない | 素の YAML と kustomize なら依存が増えず、全体を読めます | `deploy/` のオーバーレイを写して使う |
| 役割、承認ポリシー、`-auto-approve` を API や UI で変えられない。`tfe` プロバイダに対応しない | トークン 1 つの漏えいで権限を変えられないようにするため | 設定ファイルに書いて `config-apply` で反映する |
| 新しい Project ごとに、運用者が ServiceAccount と IAM ロールを作る | API の Pod に AWS を変える権限を持たせないため | `runner-service-accounts -organization 名前 -json` を Terraform の `for_each` に渡す |
| リポジトリと対応づけた Workspace は、CLI から apply できない | merge されたコードだけを apply するため | merge する。または UI で最新の push から Run を始める |
| フォークからの PR の plan を拒否する | 外部のコードが plan のロールで動くのを防ぐため | なし |
| プロバイダのロックファイルが必須 | プロバイダを既知のハッシュで照合するため | ロックファイルを置けない Workspace だけ `set-provider-lock -required false` |
| API トークンに期限がある（利用者は既定 30 日、最長 90 日） | 漏れたトークンが使えなくなるように | `terraform login` をやり直す |
| AWS の静的なアクセスキーを使えない | 期限のないキーを作らないため | EKS Pod Identity、k3s では web identity |

## 状況

**個人による未完成の実験で、まだリリースはありません。** 実装済みのもの:

- ディスカバリ、認証、Organization、Project、Workspace（`cloud` ブロックでの `terraform init`）
- ローカル実行のための、ロック付きの State の保管。State は KMS のエンベロープ暗号化で暗号化します
- Run ごとの使い捨ての Kubernetes の Job でのリモート実行（`plan` と `apply`）。ログのストリーミングと確定の操作を含みます
- Workspace の変数、承認ポリシー、GitHub App の連携（プルリクエストで plan、マージで apply、最新の push を決まった間隔で plan するドリフトの確認）
- Workspace、Run、ログ、変数を見て、Run を承認、確定、破棄し、GitHub と連携した Workspace では最新の push から Run を始める Web の UI

リモート実行と GitHub の連携は、実際の EKS の環境ではまだ確かめていません。互換性は、本物の `terraform` のバイナリを動かすテストで判定します。対象の版は [`docs/reference/compat-matrix.md`](docs/reference/compat-matrix.md) にあります。

**既知の制限:** リモート実行では、非公開の Git リポジトリのモジュールを入れられるのは、Organization に登録した GitHub のリポジトリ（`statecairn-api add-module-repo`）からだけです。公開の Git リポジトリのモジュールは、HTTPS でどこからでも入れられます。

## ドキュメント

運用者と利用者向けの文書は日本語で書いています。設計メモとレビューの記録は、このリポジトリの外に置いています。

- 文書の索引: [`docs/README.md`](docs/README.md)
- 互換性の調査: [`docs/reference/compat-matrix.md`](docs/reference/compat-matrix.md)
- 脅威モデル: [`docs/about/threat-model.md`](docs/about/threat-model.md)
- EKS へのデプロイ: [`docs/install/kubernetes.md`](docs/install/kubernetes.md)
- インシデントの対応: [`docs/operate/incident-response.md`](docs/operate/incident-response.md)
- DB のバックアップと戻し方: [`docs/operate/db-restore.md`](docs/operate/db-restore.md)
- はじめての init と plan（利用者向け）: [`docs/use/getting-started.md`](docs/use/getting-started.md)
- 役割と `terraform init`（利用者向け）: [`docs/use/roles.md`](docs/use/roles.md)

## 目標

- Terraform CLI の `cloud` ブロック（`organization` と `workspaces { name | tags | project }`）が、変更なしにそのまま動くこと。互換性は、本物の `terraform` のバイナリを使うテストで確かめます。
- Organization、Project、Workspace、State、Run（plan と apply）、変数、承認、GitHub App の連携。
- 小さい〜中くらいの組織（数十チーム）の規模。これは設計上の目標で、その規模で動かして確かめてはいません。

## 目標としないこと

- HCP Terraform や Terraform Enterprise のすべての機能を再現すること。
- OpenTofu、GitHub Enterprise Server、ほかの VCS、State の暗号化と保管に AWS 以外のクラウドを使うことへの対応。
- statecairn 自体を Web の UI や HTTP の API で管理すること。
- statecairn をほかの組織向けのホスティングサービスとして提供すること。Terraform のライセンスについては [`docs/about/terraform-license.md`](docs/about/terraform-license.md) を見てください。

## 商標

Terraform、HCP Terraform、Terraform Enterprise は HashiCorp, Inc. の商標です。本プロジェクトは、これらの名前を互換性の説明のためだけに使い、製品名としては使いません。

## セキュリティ

脆弱性の報告は [`SECURITY.md`](SECURITY.md) を見てください。公開の issue では報告しないでください。

## ライセンス

[Apache License 2.0](LICENSE)

statecairn は Terraform を同梱も配布もしません。実行時に、運用者が登録した版を公式のリリースサイト（またはそのミラー）から取得し、署名とハッシュを確かめてから使います。Terraform 自体には、statecairn のライセンスとは別に、Terraform のライセンス（BUSL-1.1）が適用されます。
