# 変数を設定する

リモートの Run に値を渡す方法。

## 1. どこに書くか

| 方法 | 向いているもの |
|---|---|
| 構成の `*.auto.tfvars` など | 秘密でなく、リポジトリでレビューしたい値 |
| Workspace の変数 | 環境ごとに違う値、秘密の値、プロバイダの環境変数 |
| `-var`、手元の `TF_VAR_*` | その 1 回だけの値 |

同じ変数が重なると、`-var`、Workspace の変数、`*.auto.tfvars` の順に優先される。

Workspace の変数が効くのは、リモート実行の Run だけ。実行モードが Local の Workspace では、手元の値を使う。

## 2. Workspace の変数の種類

| 種類 | 渡り方 |
|---|---|
| `terraform` | 構成の `variable` の値。`hcl` を true にすると、リストやマップなどの式として渡る。false なら文字列のまま |
| `env` | ランナーの Terraform の環境変数 |

- **`sensitive` にした値は、だれも読み戻せない。** 後から変えられるのも値だけで、名前や説明を変えるには、消して作り直す。
- sensitive でない値は、`read` 以上の人なら UI と API で見られる。
- sensitive は、構成のコードから値を守るものではない。**PR の plan にも同じ値が渡る**ので、その Workspace で plan できる人は、値を取り出すコードを書ける。
- Terraform のログで値を伏せるには、構成の `variable` にも `sensitive = true` を書く。
- 上限: 1 つの Workspace に 100 個、名前は 128 文字、値は 64 KiB、説明は 512 文字まで。

使えない `env` の名前（ランナーが決めるもの）:

- クラウドの認証情報（`AWS_ACCESS_KEY_ID`、`AWS_PROFILE`、`GOOGLE_CREDENTIALS` など）。**静的なキーは使わない。** 権限は管理者が Project ごとに用意する（[runner-credentials.md](../admin/runner-credentials.md)）
- Terraform の動作を変えるもの（`TF_LOG`、`TF_CLI_ARGS`、`TF_CLI_CONFIG_FILE`、`TF_WORKSPACE` など）
- `PATH`、`HOME`、プロキシと証明書の設定、`GIT_` で始まるもの

全部の一覧は [threat-model.md](../about/threat-model.md) §6.4 にある。

## 3. 設定する

設定には `maintain` 以上の役割が要る。UI の「Variables」のタブは見るだけで、変更はできない。

**続けて管理するなら、設定ファイルを使う。** 変更を PR でレビューでき、CI からも手元からも反映できる（[config-as-code.md](../admin/config-as-code.md) §1.2、§3）。

1 つだけ変えるときは、API を直接呼べる。

1. トークンを入れたヘッダーのファイルを作る。本人だけが読めるようにし、使い終えたら消す。中身は次の 1 行。

   ```
   Authorization: Bearer <トークン>
   ```

2. Workspace の ID（`ws-…`）を調べる。応答の `data.id` がそれに当たる。

   ```sh
   curl -sS -H @auth.txt https://statecairn.example.com/api/v2/organizations/example-org/workspaces/app-dev
   ```

3. 変数を書いた `var.json` を用意し、送る。

   ```json
   {
     "data": {
       "type": "vars",
       "attributes": {
         "key": "region",
         "value": "ap-northeast-1",
         "category": "terraform",
         "hcl": false,
         "sensitive": false,
         "description": "リソースを置く Region"
       }
     }
   }
   ```

   ```sh
   curl -sS -H @auth.txt -H 'Content-Type: application/vnd.api+json' \
     --data-binary @var.json https://statecairn.example.com/api/v2/workspaces/ws-…/vars
   ```

- 一覧は同じ URL への GET、変更は `…/vars/<変数の ID>` への PATCH（本文に `data.id` も書く）、削除は同じ URL への DELETE。
- 秘密の値を書いた `var.json` は、送った後に消す。

| エラー | 意味 |
|---|---|
| 403 | 役割が `maintain` 未満 |
| 404 | Workspace がないか、見えない |
| 409 `already has a variable with this key and category` | 同じ名前の変数がある。PATCH で変える |
| 422 `is set by the runner and cannot be a workspace variable` | 使えない `env` の名前（§2） |
