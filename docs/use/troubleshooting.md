# 困ったとき

表示されたメッセージから、原因と対処を引く。Run のログは、UI の Run の画面の「plan log」と「apply log」で見られる。

## 1. login と init

| 表示 | 原因と対処 |
|---|---|
| `team tokens cannot be used for terraform login` | チームのトークンは login では使えない。CLI の設定ファイルに書く（[getting-started.md](getting-started.md) §2） |
| `unauthorized` | サーバーがトークンを認めていない（期限切れ、失効、写し間違い）。`terraform login` をやり直す |
| `organization "…" at host …` が見つからない | 名前の誤りか、その Organization のどのチームにも入っていない |
| `failed to create project …` | `project` の名前の誤りか、Project がまだない。Project を作れるのは owner だけ |
| `error creating workspace …: forbidden` | Workspace を作るには Project の `maintain` 以上が要る。作ってもらう |
| `error creating workspace …: conflict` | 自分には見えない Workspace が、同じ名前を使っている。別の名前にするか、管理者に確かめる |
| `error downloading state: resource not found` | State を読むには `plan` 以上が要る（役割が `read` のとき） |
| `The new workspace will use …`（警告） | 手元の版の Terraform がサーバーに登録されていない。使いたい版の登録を管理者に頼む |

役割ごとの違いは [roles.md](roles.md) §1 にまとめてある。

## 2. plan

| 表示 | 原因と対処 |
|---|---|
| `Provider dependency changes detected` | `.terraform.lock.hcl` がないか、使うプロバイダやランナーのプラットフォームの分が足りない。init し直してコミットする（[roles.md](roles.md) §3） |
| `statecairn: this workspace requires the dependency lock file …` | ロックファイルが必須であるという案内。**成功する Run でも出る**ので、この行だけならエラーではない |
| `Failed to upload configuration files: … 422` | アーカイブを受け取れない。リンクが構成のディレクトリの外や絶対パスを指していないか、展開後の大きさやファイルの数が多すぎないかを見る |
| `Failed to upload configuration files: … 413` | アーカイブが大きすぎる（既定の上限は圧縮後で 64 MiB） |
| `the configuration's override file … would be applied after …` | `*_override.tf` の名前が、statecairn の作るファイルより後ろに並ぶ。`zzzz_statecairn_override.tf` より前に並ぶ名前に変える |
| `the working directory … is not a directory of the configuration` | 対応づけの「Working directory」が、リポジトリの中のディレクトリと合っていない |
| `run execution is not configured` | サーバーでリモート実行が設定されていない。管理者に伝える |
| 何も表示されずに止まる | 1 分あたりの Run の数の上限に達すると、CLI は何も表示せずに待ち、空いたら続ける。CI で大量に動かしていないかを見る |

## 3. apply

| 表示 | 原因と対処 |
|---|---|
| `this run needs … approval(s) before it is applied` | エラーではない。承認を待っている（[apply.md](apply.md) §2） |
| `-auto-approve cannot be used` | 承認が必要な Workspace。`-auto-approve` を外す |
| `Saved plan cannot be applied` | 承認がまだか、もう適用したか、破棄された plan。Run の画面で確かめる（[apply.md](apply.md) §4） |
| `The workspace's state changed after this run's plan was made` | plan の後に State が変わった。plan からやり直す |
| `Apply not allowed for workspaces with a VCS connection` | リポジトリに対応づけた Workspace。merge で適用する（[pull-requests.md](pull-requests.md) §3） |
| `your role on this workspace does not allow this operation` | apply には `write` 以上が要る |

## 4. 進まない・ロックされている

| 状況 | 対処 |
|---|---|
| `Waiting for 1 run(s) to finish before being queued...` | 前の Run が Workspace を占有している。UI の「Runs」で「Needs confirmation」の Run を探し、確定か破棄をする |
| 「Waiting for the plan to start...」から進まない | UI の Workspace の「Overview」の「Lock」を見る。人がロックしていると、解除されるまで待つ。ロックがなければ、サーバー全体の同時実行数の上限か、ランナーの起動を待っている |
| `Error acquiring the state lock`（実行モードが Local） | ほかの人が実行中。だれもいないのに残っているなら、下の方法で外す |

残ったロックは、Workspace の `admin` が外せる。**だれも実行していないことを確かめてから行う。**

```sh
terraform force-unlock <organization>/<workspace>
```

Run が持つロックは、この方法では外せない。その Run を確定、破棄、キャンセルのどれかで終わらせる。

## 5. 保守中・State を保存できない

- **`statecairn is in maintenance mode`**: 変更を受け付けていない。読むことはできる。終わってからやり直す。
- **`Failed to save state` と出て、`errored.tfstate` ができた**（実行モードが Local）: **このファイルを消さない。** リソースは作られていて、その State はこのファイルにしかない。サーバーが戻ったら、ロックを外してから送る。

  ```sh
  terraform force-unlock <organization>/<workspace>
  terraform state push errored.tfstate
  ```

  送れたことを `terraform plan` で確かめてから、ファイルを消す。State には秘密が含まれうるので、人に送らない。

## 6. 管理者に伝えること

解決しないときは、Run の URL（または Run の ID）、起きた時刻、表示されたメッセージを伝える。**トークン、変数の値、State は送らない。**
