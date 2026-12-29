# はじめての init と plan

手元の Terraform を statecairn につなぎ、最初の plan をリモートで動かすまでの手順。

## 1. 用意するもの

- **Terraform CLI 1.17.x**。ほかの版と OpenTofu は、互換テストの対象ではない（[compat-matrix.md](../reference/compat-matrix.md) §0）。
- 管理者から聞くもの: statecairn のホスト名、Organization の名前、使う Project の名前。
- **UI に入れること**: `https://<ホスト名>/app/` を開き、「Sign in with GitHub」でサインインする。「You are not a member of any organization.」と出たら、どのチームにも入っていない。管理者に頼む。
- **役割**: plan には `plan` 以上、Workspace を新しく作るには Project の `maintain` 以上が要る。自分のチームの役割は、UI の「Teams and roles」で見られる（[roles.md](roles.md)）。
- 組織の中だけの CA で証明書を発行している場合は、その CA を手元の Terraform に信頼させる。方法は管理者に聞く。

## 2. トークンを作ってログインする

```sh
terraform login statecairn.example.com
```

1. トークンを保存してよいか聞かれたら、`yes` と答える。
2. 表示された URL（`/app/settings/tokens?source=terraform-login`）をブラウザーで開き、期限を選んで「Create」を押す。期限は 7、30、60、90 日から選ぶ（既定は 30 日）。
3. 表示されたトークンを、ターミナルに貼り付ける。**トークンは一度しか表示されない。**

「Retrieved token for user <GitHub のログイン名>」と出れば成功。

- トークンの権限は、本人の権限と同じ。人に渡さない。使わなくなったら、同じ画面の「Revoke」で失効させる。`terraform logout` は手元のトークンを消すだけで、失効はさせない。
- **CI では、本人のトークンではなくチームのトークンを使う。** 管理者に発行してもらう（[organization.md](../admin/organization.md) §2）。チームのトークンは `terraform login` では使えないので、CLI の設定ファイルに書き、`TF_CLI_CONFIG_FILE` でその場所を渡す。

  ```hcl
  credentials "statecairn.example.com" {
    token = "<チームのトークン>"
  }
  ```

## 3. 構成に cloud ブロックを書く

```hcl
terraform {
  cloud {
    hostname     = "statecairn.example.com"
    organization = "example-org"
    workspaces {
      name    = "app-dev"
      project = "team-a"
    }
  }
}
```

- Workspace の名前は、Organization の中で一意。ほかのチームが使っている名前は使えない。
- 名前の代わりにタグで選ぶこともできる（[workspace-tags.md](workspace-tags.md)）。

## 4. init

```sh
terraform init
```

- Workspace がなければ作られる（Project の `maintain` 以上）。Terraform の版は手元の CLI と同じになる。その版がサーバーに登録されていなければ、「The new workspace will use …」と警告が出て、サーバーの既定の版になる。
- init が書いた **`.terraform.lock.hcl` をコミットする**。既定ですべての Workspace で必須で、ないとリモートの plan が失敗する。手元が Linux の amd64 でないときは、ランナーの分のチェックサムも足す（[roles.md](roles.md) §3）。

  ```sh
  terraform providers lock -platform=linux_amd64
  ```

## 5. plan

```sh
terraform plan
```

構成がアップロードされ、クラスタの中のランナーで plan が動く。ログは手元に流れ、同じものを、表示された URL の Run の画面でも見られる。

- `terraform plan` で作った Run は、apply できない。何度実行してもよい。
- ランナーが使う AWS や Google Cloud の権限は、手元の権限ではなく、Project か Workspace に割り当てられたもの。権限のエラーが出たら管理者に伝える。
- 手元のシェルの環境変数はランナーに渡らない。例外は `TF_VAR_*` で、変数の値として渡る（[variables.md](variables.md) §1）。

次に読むもの: 変更を適用する [apply.md](apply.md)、PR から動かす [pull-requests.md](pull-requests.md)、うまくいかないときの [troubleshooting.md](troubleshooting.md)。
