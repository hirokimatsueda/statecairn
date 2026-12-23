# 運用手順書: Workspace のタグ

タグは Workspace を**選ぶ**ためのもので、認可には使わない（タグを変えても、Run や State の権限は Workspace のロールのまま）。

## 1. タグで Workspace を選ぶ

```hcl
terraform {
  cloud {
    hostname     = "statecairn.example.com"
    organization = "example-org"
    workspaces {
      tags    = { app = "web" }   # マップ形式だけ（リスト形式は使えない）
      project = "Default Project" # 任意
    }
  }
}
```

- `terraform init` と `terraform workspace list` は、設定のタグを**すべて**持つ Workspace を出す。値が空のタグ（`team = ""`）は、そのキーを持つ Workspace に値に関係なく一致する。
- `terraform workspace new <名前>` は、設定のタグの付いた Workspace を作る（Project の maintain が要る）。
- `terraform workspace select <名前>` で切り替える。

## 2. UI でタグを見る・付け外しする

- Workspace の一覧の「Tags」の列に、先頭の 5 個と残りの数が出る。Workspace の概要の「Tags」に、すべてのタグが出る。
- **Workspace の maintain 以上**なら、概要の「Tags」で 1 つずつ付ける（同じキーなら値を変える）・外す。タグは 1 つの Workspace に 64 個まで。キーは英数字と `_` `.` `:` `-` の 1〜128 文字、値は 256 バイトまで（空でもよい）。
- 付け外しは監査ログに `workspace.update_tags`（`details` の `op` が `add` か `remove`、`via` が `ui`）として残る。記録するのはキーだけで、値は記録しない。権限がなくて拒否された操作も `workspace.update`（`outcome: denied`）として残る。

## 3. 名前の指定からタグの方式に移す

1. 移す Workspace に、UI でタグを付ける（例: `app = web`）。
2. 構成の `workspaces { name = "…" }` を `workspaces { tags = { app = "web" } }` に書き換える。
3. `terraform init` を実行し、`terraform workspace list` に移した Workspace が出ることを確かめる。`terraform workspace select <名前>` で選んでから、`terraform plan` で差分がないことを確かめる。

名前の指定からタグの方式に書き換えたときの `terraform init` の対話（ある場合）は、互換テストで確かめていない。表示された内容に従う。

## 4. タグを外すとき

- タグを外すと、そのタグで選んでいる構成の `terraform workspace list` から、その Workspace が消える。外した後に、その構成で `terraform init` をやり直す。手元で選んでいた Workspace の名前（`.terraform/environment`）は残るが、その後の CLI の動きは互換テストで確かめていない。
- 構成がまだそのタグを使っていると、その構成の次の `init` で、CLI がタグを付け直すことがある（値のないタグで観測。compat-matrix.md）。外す前に、構成の側を書き換えておく。
