# 運用手順: 設定ファイルで変数・Workspace の設定・権限を管理する

Project と Workspace の設定・役割・変数を、リポジトリに置いた JSON のファイルで管理する。ファイルを PR でレビューし、差分を見てから反映する。

| 何を | コマンド | どこで・だれが | 経路 |
|---|---|---|---|
| 設定と役割 | `config-plan` / `config-apply` | DB に届く端末で、Organization の owner | DB（今の管理コマンドと同じ） |
| 変数 | `config-vars` | API に届く場所（CI など）で、`maintain` のチームのトークン（利用者の手元から、本人のトークンでも。§3.4） | Variables API |

- 設定と役割の反映は、今の管理コマンドと同じく DB に届く owner だけができる。リポジトリに merge しただけでは変わらない。
- 変数は API を通すので、変えられる人の範囲は今の API と同じ（`maintain` 以上）。
- ファイルは、Organization・Project・Workspace・チームを作らない。どれも先に今のコマンド（または CLI）で作っておく。
- statecairn の Run の中（ランナー）から、これらのコマンドを動かさない。Run にトークンを渡すと、同じリポジトリの PR の plan から読み出せる。

## 1. ファイルの書き方

```json
{
  "comment": "example-org の設定。変更は PR で",
  "organization": "example-org",
  "projects": {
    "team-a": {
      "comment": "team-a のサービス。承認は platform",
      "roles": { "team-a-dev": "write", "platform": "admin" },
      "approval_policy": { "approver_team": "platform", "required": 1 },
      "notifications": { "team-a-alerts": ["needs_attention", "errored", "drifted"] },
      "workspaces": {
        "network": {
          "provider_lock_required": true,
          "runner_scope": "workspace",
          "drift_check_interval": "24h",
          "roles": { "contractors": "none" },
          "variables": {
            "terraform": {
              "region": { "value": "ap-northeast-1" },
              "tags": { "value": "{ team = \"a\" }", "hcl": true, "description": "共通のタグ" }
            },
            "env": {
              "DB_PASSWORD": { "sensitive": true, "value_env": "TEAM_A_DB_PASSWORD", "version": 1 }
            }
          }
        }
      }
    }
  }
}
```

### 1.1 キー

| 場所 | キー | 値 | 同じことをする管理コマンド |
|---|---|---|---|
| どこでも | `comment` | 説明（1024 バイトまで）。反映にも差分にも使わない | — |
| 先頭 | `organization` | Organization の名前（必須） | — |
| Project | `roles` | チームの名前 → `read`・`plan`・`write`・`maintain`・`admin` | `set-project-role` |
| Project・Workspace | `approval_policy` | `approver_team`（必須）、`required`（1〜5、既定 1）、`allow_self_approval`、`allow_auto_apply`（既定 false） | `set-approval-policy` |
| Project・Workspace | `notifications` | 宛先の名前 → 契機の一覧（空にできない） | `set-notification`（Project の購読の契機は、Project の admin が UI でも変えられる。ファイルで管理するなら、チームにはファイルを直してもらう） |
| Workspace | `provider_lock_required` | true / false | `set-provider-lock` |
| Workspace | `runner_scope` | `project` / `workspace` | `set-runner-scope` |
| Workspace | `drift_check_interval` | `"24h"` など（1h〜720h、秒の単位）か `"off"`。リポジトリと対応づけた Workspace だけ | `set-drift-check` |
| Workspace | `roles` | チームの名前 → `none`・`read`・…・`admin`（`none` はそのチームから隠す） | `set-workspace-role` |
| Workspace | `variables` | `terraform` と `env` の表。キー → 変数（§1.2） | Variables API |

- 名前は、書かれたとおりに照らす（大文字と小文字も区別する）。Workspace は、書いた Project の中にあるものだけを対象にする。
- チームの名前は、大文字と小文字だけが違うもの（`Platform` と `platform`）が同じ Organization にありうる。ファイルは完全一致で照らすので取り違えないが、レビューでは綴りの違いに気をつける。
- **書いていないものは変えない。** 外すときは `-prune` を付ける（§2.2、§3.2）。Workspace の設定（`provider_lock_required` など）は外せないので、値を書き換える。ドリフトチェックを止めるのは `"off"`。
- 所有者チーム（bootstrap で作ったチーム）の役割は書けない（書くとエラー）。所有者チームは、どこでも admin。
- 承認ポリシーの承認者に、CI のチーム（そのトークンで Run を作るチーム）を入れない。入れると警告が出る。
- 次のものは、書いた内容とレビューする人の読み取りがずれないよう、エラーにする。
  - 知らないキー、綴りの大文字と小文字の違い（`"Roles"`）
  - 1 つのオブジェクトの中で同じキーを 2 度書くこと
  - `null`（変えないものは、キーごと書かない）
  - 1 MiB を超えるファイル
- 宛先の名前は、API の宛先のファイル（[notifications.md](../install/notifications.md) §3）にあるものを書く。管理コマンドからは、そのファイルを読めないので確かめられない。初めて使う宛先は `test-notification` で試す。

### 1.2 変数

| キー | 値 |
|---|---|
| `value` | 値。sensitive な変数には書けない |
| `value_env` | 値を持つ環境変数の名前。`config-vars` を動かす場所（CI のシークレットなど）で渡す |
| `sensitive` | true で、値を API と UI に出さない（既定 false） |
| `hcl` | true で、値を HCL の式として渡す（terraform の変数だけ） |
| `description` | 変数の説明（API と UI に出る） |
| `version` | sensitive な変数だけで、`value_env` と組で書く。1〜2147483647。値を入れ替えるときに上げる |

- `value` も `value_env` も書かなければ、今の値を変えない（作るときは値が要るのでエラー）。
- **sensitive な値はファイルに書かない。** `value_env` で環境変数を指す。
- `value_env` の環境変数が空なら、何も変えずに止まる。GitHub Actions などでは、ないシークレット（名前の誤り、Environment への置き忘れ）は空の文字列になるため。空の値にしたいときは、`"value": ""` と書く（sensitive でない変数だけ）。
- sensitive な値は API から読み戻せないので、比べられない。値を入れ替えるときは、シークレットを変えてから `version` を上げる。
  - `version` が変数の覚えている版と違うときだけ、値を書き直す。
  - だれかがファイルの外（API）で値を変えると、変数の版が消える。次の `config-vars` が、ファイルの値で書き戻す。
  - `version` を書かなければ、作るときだけ値を書く。
  - 平文の変数を sensitive に変えるときは、`version` に関わらず値を書く。
- sensitive な変数の説明・`hcl`・キーの綴りを変えたり、sensitive を外したりするには、変数を消して作り直す（API が値以外の変更を受け付けないため）。そのため、そのときは `value_env` が要る。

## 2. 設定と役割を反映する（owner）

### 2.1 手順

1. ファイルの変更を PR でレビューし、merge する。
2. DB に届く端末で、merge したファイルの差分を見る（k3s では `deploy/k3s/admin.sh` を前に付ける）。

```sh
statecairn-api config-plan -f statecairn.json
```

```
project team-a (prj-…)
  + role team-a-dev: write
  ~ approval_policy: approver_team=platform required=1 … -> approver_team=platform required=2 …
workspace team-a/network (ws-…)
  ~ provider_lock_required: false -> true
3 changes to settings and roles.
```

3. 差分がレビューしたとおりなら、反映する。

```sh
statecairn-api config-apply -f statecairn.json
```

- `config-apply` は差分を読み直し、読み直しと反映を 1 つのトランザクションで行う。すべてを反映するか、何も反映しない。
- 同時に別の変更とぶつかったときは、何も反映せずに止まる（`the database changed while the file was applied`）。`config-plan` からやり直す。
  - ぶつかるのは、同じ行を同時に変えたとき。Run の処理は Workspace の行（ロックなど）を頻繁に書くので、Run の多い Workspace の設定を変えると止まりやすい。止まったら、もう一度実行する。
  - 管理コマンドや API が同時に別の行を変えたときは、多くの場合、止まらずに、`config-apply` より後の変更として扱われる。反映の後に `config-plan` で差分がないことを確かめる。
- `runner_scope` を変えると、`config-apply` は、`set-runner-scope` と同じく、その Workspace のランナーが使う ServiceAccount の名前を出す。ServiceAccount と IAM ロールを作るまで、その Workspace の Run は失敗する（[runner-credentials.md](runner-credentials.md) §1）。`config-plan` は、そのことを注意する。
- 新しい通知の宛先を書くと、`set-notification` と同じく、宛先が API のファイルにあることを確かめるよう注意を出す（notifications.md）。
- `config-plan` の後に DB が変わっていれば、`config-apply` が反映するものは違うことがある。`config-apply` は反映したものを同じ形で表示するので、表示を確かめる。
- 反映は、同じ変更をする管理コマンドと同じ action で監査ログに残る（`project_role.set`、`approval_policy.set` など）。`details` の `"source"` が `"config"` になる。

### 2.2 外す（`-prune`）

```sh
statecairn-api config-plan -f statecairn.json -prune
statecairn-api config-apply -f statecairn.json -prune
```

- ファイルに書いた Project と Workspace の中で、ファイルにない役割・承認ポリシー・通知を外す（`-` の行）。
- 書いていない Project と Workspace は変えない。
- **外すことで権限が広がるものがある。** 差分の行の末尾に `(widens access: …)` と出し、件数を警告する。
  - Workspace の役割は Project の役割より優先する。Workspace で `none` や弱い役割にしているチームの行を外すと、そのチームは Project の役割に戻る（例: `- role contractors: none (widens access: the team gets its role on the project, write)`）。
  - 承認ポリシーを外すと、Workspace では Project のポリシー（なければ承認なし）に、Project ではポリシーのない Workspace が承認なしになる。
  - 書き漏らしでないか、印の付いた行は特に確かめる。
- 所有者チームの役割は、ファイルで与えられず、`-prune` でも外さない。

## 3. 変数を反映する（CI など）

### 3.1 トークン

`maintain` の役割を持つ、変数の反映のためだけのチームを作る。DB に届く端末で次を実行する。

```sh
statecairn-api create-team -organization example-org -name config-vars
statecairn-api set-project-role -project prj-… -team team-… -role maintain
statecairn-api create-team-token -team team-… -ttl 2160h -description "config-vars (CI)"
```

- トークンは標準出力に 1 回だけ出る。CI のシークレットに置く。
- 有効期限（既定 30 日、最長 365 日）の前に発行し直し、古いトークンを `revoke-token` で失効させる。
- このチームを承認ポリシーの承認者にしない。
- `maintain` は Run の作成や apply もできる役割。トークンを置く場所は §3.3 のように守る。

### 3.2 実行

```sh
statecairn-api config-vars -f statecairn.json -address https://statecairn.example.com -token-file token
statecairn-api config-vars -f statecairn.json -address https://statecairn.example.com -token-file token -apply
```

```
workspace team-a/network (ws-…)
  + terraform region
  ~ env DB_PASSWORD: value (version 1 -> 2)
  -/+ env API_KEY: description
3 changes to variables; run with -apply to make them.
```

- 対象は、ファイルに `variables` を書いた Workspace だけ。`-prune` を付けると、その Workspace の、ファイルにない変数を消す（`-` の行）。`variables` を書いていない Workspace の変数は、`-prune` でも消さない。消す変更は、同じ Workspace の作成と更新より先に行う（変数の数の上限 100 に達した Workspace でも、入れ替えられるように）。
- `-apply` なしでは表示だけ。DB には触れないので、DB に届かない場所で動かせる。
- 表示にもエラーにも、変数の値は出ない（変わる属性の名前だけ）。
- `-address` は https だけ（localhost だけ http を許す）。リダイレクトは追わない。トークンは引数ではなくファイル（`/dev/stdin` も可）から読む。
- 送る値は、変更の前にすべて読んで検査する。環境変数がない、値が不正、などのときは何も変えずに止まる。
- **作り直し（`-/+`）の間、その変数はない。** 削除と作成の間に始まった Run、作成に失敗した後の Run は、その変数なしで動く。Terraform の変数に `default` があれば、黙ってその値が使われる。作り直しの出る反映は、Run の少ない時間に行う。`deleted, but not created again` が出たら、すぐに原因を直して実行し直す。
- API には、複数の要求をまとめたトランザクションがない。途中で失敗したら、それまでの変更は残る。最後の行の「N of M changes to variables made.」で、どこまで進んだかがわかる。直してから、もう一度実行する（終わったものは差分に出ない）。
- 変更は、そのチームのトークンで監査ログに残る（`variable.create`、`variable.update`、`variable.delete`）。

### 3.3 CI で動かす

- CI から statecairn の API に届く必要がある。statecairn を外に出していない（k3s で LAN の中だけなど）なら、API に届く場所で動く CI のランナーを使う。
- **main のブランチ保護を必須にする**（PR のレビューを必須にし、直接の push を禁じる）。main に直接 push できる人は、ワークフローを書き換えて、トークンと `value_env` のシークレットを持ち出せる。Environment の制限はブランチの名前しか見ないので、これだけでは防げない。
- トークンを持つジョブは、merge した後のブランチ（main）でだけ動かす。
  - PR で動かすと、同じリポジトリのブランチの PR はワークフローを書き換えられるので、トークンを読み出せる。
  - GitHub Actions なら、シークレットを Environment に置き、その Environment をデプロイできるブランチを main に限る。
- **同時に 1 つだけ動かす**（GitHub Actions の `concurrency`）。続けて 2 回 merge すると、古いファイルのジョブが後に終わり、値を古い内容に戻したり、`-prune` で新しい変数を消したりしうる。
- トークンを持つジョブが使うものは、書き換えられないように固定する。API のイメージは、自分でビルドしたもののダイジェスト（kubernetes.md §5）、アクションはコミットの SHA で指定する。
- 例（GitHub Actions。main への push で動かす。`<registry>` は API のイメージを置いたレジストリ。`<…>` は自分の値に置き換える）:

```yaml
name: statecairn variables
on:
  push:
    branches: [main]
    paths: [statecairn.json]
concurrency:
  group: statecairn-variables
  cancel-in-progress: false   # 動いているジョブは止めずに、終わるのを待つ
jobs:
  config-vars:
    runs-on: ubuntu-latest   # API に届くランナーにする
    environment: statecairn  # シークレットを置いた Environment
    steps:
      - uses: actions/checkout@<コミットの SHA>   # v7.0.1 のタグが指すコミット
      - name: config-vars
        env:
          STATECAIRN_TOKEN: ${{ secrets.STATECAIRN_TOKEN }}
          TEAM_A_DB_PASSWORD: ${{ secrets.TEAM_A_DB_PASSWORD }}
        run: |
          printf '%s' "$STATECAIRN_TOKEN" | docker run --rm -i \
            -v "$PWD/statecairn.json:/work/statecairn.json:ro" \
            -e TEAM_A_DB_PASSWORD \
            <registry>/statecairn-api@sha256:<ビルドした API のイメージのダイジェスト> \
            config-vars -f /work/statecairn.json -address https://statecairn.example.com -token-file /dev/stdin -apply
```

- 値の環境変数（`value_env` の名前）は `-e 名前` で渡す。`-e 名前=値` と書かない（コマンドの引数に値が出るため）。
- PR のジョブにはトークンを渡さない。そのため、変数の差分は CI では merge の前に見られない。
  - 設定と役割の差分は、owner が merge の前に、DB に届く端末で PR のファイルの `config-plan` を見る。ファイルの形の検査も、このとき行われる。
  - 変数の差分を merge の前に見たいときは、`maintain` のトークンを持つ人が、手元で `-apply` なしの `config-vars` を動かす。

### 3.4 利用者が自分のトークンで反映する

CI を置かずに、チームの人が手元から変数を反映することもできる。変えられる範囲は、その人の役割（Project の `maintain` 以上）のまま。

1. UI の「API tokens」（`/app/settings/tokens`）で、自分のトークンを作る（既定 30 日、最長 90 日）。トークンは一度だけ表示されるので、ファイルに保存する（例: `token`。権限は本人だけが読めるようにする）。
2. sensitive な変数の値は、`value_env` に書いた名前の環境変数で渡す。シェルの履歴に値が残らない方法で設定する（例: `read -rs TEAM_A_DB_PASSWORD && export TEAM_A_DB_PASSWORD`）。
3. 差分を見てから反映する（§3.2 と同じコマンド。`statecairn-api` は API と同じイメージに入っている。§3.3 の例のように `docker run` で動かせる）。

   ```sh
   statecairn-api config-vars -f statecairn.json -address https://statecairn.example.com -token-file token
   statecairn-api config-vars -f statecairn.json -address https://statecairn.example.com -token-file token -apply
   ```

- 反映した変更は、本人のトークンで監査ログに残る。
- ファイルの変更は、ふだんどおり PR でレビューしてから merge し、merge したファイルで反映する。CI でも反映している場合は、CI に任せて手元からは差分を見るだけにする（2 か所から反映すると、§3.3 の「同時に 1 つだけ」が守れない）。
- 使い終えたトークンは、同じ画面の「Revoke」で失効させる。

## 4. チームからの依頼の流れ

役割、承認ポリシー、通知、Workspace の設定（プロバイダのロック、ランナーの範囲、ドリフトの確認）は、DB に届く owner だけが変えられる（権限を変える経路をトークンやセッションに開かないため）。チームが変えてほしいときは、設定ファイルのリポジトリへの PR で依頼する。

1. チームが、ファイルの自分の Project の部分を変える PR を出す。PR の説明に理由を書く。
2. owner が PR をレビューする。DB に届く端末で、PR のファイルの `config-plan` を見る（ファイルの形の検査も、ここで行われる）。次の点を特に確かめる。
   - 役割を強めていないか、`-prune` で `(widens access: …)` の付いた行がないか（§2.2）。
   - 承認ポリシーの承認者が、そのチーム自身や CI 用のチームになっていないか。
   - `notifications` の宛先が、そのチームの宛先か（宛先の名前はインスタンス全体で共有する。notifications.md）。
   - `drift_check_interval` が費用に見合うか（確認ごとに plan のランナーが 1 つ動く。kubernetes.md §6.1）。
   - `runner_scope` を `workspace` にする場合は、ServiceAccount と IAM ロールを先に用意したか（[runner-credentials.md](runner-credentials.md) §1）。
3. merge した後、owner が `config-plan` で差分を見直し、`config-apply` で反映する（§2.1）。反映は監査ログに `"source": "config"` で残る。
4. 変数だけの変更は、§3 の CI（または §3.4）が反映する。owner の作業は要らない。

- ファイルで扱わないもの（Organization・Project・Workspace・チームの作成、Slack の新しい宛先、ランナーの ServiceAccount と IAM ロール、リポジトリの対応づけ）は、Issue などで owner に依頼する。新しいチームを迎えるときの順番は [onboarding.md](onboarding.md)。
- 設定ファイルのリポジトリには、§3.3 と同じく main のブランチ保護を置く。

## 5. うまくいかないとき

| 表示 | 原因と対処 |
|---|---|
| `projects["…"]: no such project` / `no such workspace` | 名前の綴り（大文字と小文字も）。ファイルは作らないので、先に作る |
| `the workspace is in another project` | Workspace を、それがある Project の下に書く |
| `… owns the organization; the file cannot give it roles` | 所有者チームの役割を消す |
| `drift_check_interval needs the workspace linked to a repository` | 先に `link-github-repo` |
| `the database changed while the file was applied` | 同時に別の変更（ドリフトの確認なども）とぶつかった。何も反映していない。`config-plan` からやり直す |
| `… version: goes with value_env` | sensitive な変数の `version` には `value_env` を書く |
| `… 404 not found`（config-vars） | Workspace がないか、トークンのチームから見えない。役割を確かめる |
| `no such project`（config-vars） | トークンのチームが、その Project に役割を持たない。Project の一覧は Project の役割で絞られるので、Workspace だけに役割を持つチームのトークンでは使えない。Project に `maintain` を与えたチームのトークンにする |
| `… 403 …`（config-vars） | トークンのチームが `maintain` 未満 |
| `creating the variable needs a value` | 新しい変数に `value` か `value_env` を書く |
| `the environment variable … of value_env is not set` | CI で、その名前の環境変数を渡す |
| `the environment variable … of value_env is empty` | CI のシークレットの名前と、置き場所（Environment）を確かめる |
| `… needs its value: give value_env` | sensitive な変数を作り直すには値が要る |
| `deleted, but not created again` | 作り直しの途中で失敗した。原因を直して、もう一度実行すると作られる |
