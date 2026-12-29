# 利用者向け: 役割と `terraform init`

役割（`none` < `read` < `plan` < `write` < `maintain` < `admin`）はチームに与えられ、利用者やチームのトークンの権限は、その人が属するチームの役割のうち一番強いものになる。役割は運用者がコマンドで変え（[kubernetes.md](../install/kubernetes.md) §6.3）、UI の「Teams and roles」（`/app/orgs/{org}/access`）で見られる。

## 1. `terraform init` が通るかどうか

`cloud` ブロックで `name` と `project` を指定した場合の挙動。互換テスト（`internal/compattest/init_role_test.go`、`init_test.go`）で確かめた。

| 場合 | 結果 |
|---|---|
| Workspace がなく、Project で `maintain` 以上 | Workspace が作られ、init が通る |
| Workspace がなく、Project で `write` 以下 | `error creating workspace …: forbidden` で止まる。運用者か `maintain` 以上の人に作ってもらう |
| `project` に指定した Project がない、または見えない（所有者以外） | `failed to create project …` で止まる。Project は所有者しか作れない |
| Workspace はあるが State がまだない | `read` 以上なら通る。Workspace だけに役割を与えられたチーム（Project の役割なし）でも通る |
| Workspace に State がある | **`plan` 以上なら通る。`read` は `error downloading state: resource not found` で止まる**（State を読めるのは `plan` 以上）。実行モードが remote でも同じ |
| 見えない Workspace と同じ名前を指定 | `error creating workspace …: conflict` で止まる。Workspace の名前は Organization の中で一意 |

- `tags` で選ぶ場合、init と `terraform workspace list` には、読める Workspace だけが出る（[workspace-tags.md](workspace-tags.md)）。

## 2. init のあと

- `terraform plan`（remote 実行の speculative plan）は `plan` 以上、apply は `write` 以上で、承認ポリシーがあればそれに従う。
- local 実行の Workspace では、plan と apply は State のロックと読み書きをするので、`write` 以上が必要。
- State の取得は、だれが取得しても監査ログに残る（`state_version.download`）。
- State の版の履歴（serial、作成者、Run、リソースの数、現在の版、巻き戻し元）は、`read` 以上なら UI の Workspace の「States」のタブで見られる。中身は出ない。
- 自分の API トークンの期限が 7 日以内に来ると、UI のホームと「API tokens」の画面に知らせが出る。期限が切れると CLI は 401 で止まるので、`terraform login` をやり直す。

## 3. 構成をリポジトリに置くとき

- **プロバイダの依存ロックファイル（`.terraform.lock.hcl`）をコミットする。** 既定ですべての Workspace で必須で、ないとランナーの `terraform init` が失敗する（ログに `statecairn:` の 1 行が出る）。
  - 手元の作業ディレクトリで `terraform init` を実行すると作られる。
  - ランナーのプラットフォーム（`linux_amd64`。arm64 のノードなら `linux_arm64`）のチェックサムが要る。手元と違うときは `terraform providers lock -platform=linux_amd64` で足す（[kubernetes.md](../install/kubernetes.md) §6.3）。
  - provider を足したり版を上げたりしたら、ロックファイルの変更も一緒にコミットする。
- 変数を設定ファイルで管理しているチームは、自分のトークンで手元から反映できる（[config-as-code.md](../admin/config-as-code.md) §3.4。Project の `maintain` 以上）。
- 役割、承認ポリシー、通知などを変えてほしいときは、設定ファイルのリポジトリに PR を出して owner に依頼する（config-as-code.md §4）。
