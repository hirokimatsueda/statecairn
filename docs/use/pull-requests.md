# PR で plan、merge で apply

Workspace を GitHub のリポジトリに対応づけると、PR を開いたときに plan が動き、merge すると apply に進む。

## 1. 対応づける

| だれが | 方法 |
|---|---|
| Project の `admin`（Project 用の GitHub App が割り当てられている場合） | UI の Workspace の「Overview」の「Repository」。新しい Workspace は、Workspace の一覧の「Create a workspace linked to GitHub」で作る |
| Organization の owner | 管理コマンド（[kubernetes.md](../install/kubernetes.md) §6.1） |

UI で決める項目:

| 項目 | 意味 |
|---|---|
| Repository | `OWNER/NAME`。Project の GitHub App がインストールされていること（[github-app.md](../install/github-app.md) §7.3） |
| Working directory | 構成のあるディレクトリ。空ならリポジトリの最上位 |
| Other paths whose changes plan the workspace | ここに書いたパスの変更でも PR の plan を動かす（共有のモジュールなど） |
| Plan pull requests | PR で plan する |
| Apply merges by themselves | merge の後、条件を満たせば自動で apply する（§3） |

- UI で対応づけた Workspace は、リポジトリの既定のブランチを追跡する。
- **対応づけた Workspace では、CLI から apply できない。** `terraform apply` と `plan -out` は CLI が拒否する。`terraform plan` は使える。
- 対応づけを外せるのは owner だけ。

## 2. PR を開く

追跡するブランチに向けた PR を開くか、その PR に push すると、変更したファイルが関係する Workspace で plan が動く。結果は PR の check「`statecairn/<Workspace の名前>`」に出る。

- check には、追加・変更・削除の数と、変わるリソースのアドレスが出る。値は出ない。全文は、check のリンクから statecairn の Run の画面で見る。
- 新しい push があると、その PR の終わっていない古い plan はキャンセルされる。
- PR の plan から apply はできない。

check が「Not planned」になる理由:

| 表示 | 対処 |
|---|---|
| `statecairn does not plan pull requests from forks.` | フォークからの PR は plan しない。同じリポジトリのブランチから出す |
| `The pull request's author is not a statecairn user.` | PR の作成者が、一度 UI にサインインする |
| `… does not have the plan role on this workspace …` | PR の作成者のチームに `plan` 以上の役割をもらう |
| `The GitHub user who caused this event …` | PR のブランチに push した人にも、`plan` 以上の役割が要る |
| `This repository reached the limit of runs created per minute …` | 少し待ってから push し直す |

「Configuration refused」は、構成を受け取れなかったことを表す（大きすぎる、使えないリンクがある、など）。理由は check に出る。

## 3. merge する

追跡するブランチに push が入ると（merge を含む）、そのブランチを追跡する**すべての** Workspace で Run が作られる。PR と違い、変更したファイルでは絞らない。

変更があったときの進み方:

| 条件 | 動き |
|---|---|
| 承認ポリシーがある | 承認を待つ。必要な数が集まると apply が始まる |
| 承認ポリシーがなく、「Apply on merge」が On で、push した人（merge した人）が `write` 以上 | 自動で apply する |
| それ以外 | 確定を待つ。`write` 以上の人が、UI の「Confirm and apply」で進める |

- 承認ポリシーが自己承認を許していなければ、push した人は承認できない（[apply.md](apply.md) §3）。
- 続けて merge したとき、処理の時点でブランチの先頭でなくなった push からは、Run を作らない。
- 前の merge の Run が確定や承認を待っていると、次の Run はその後ろで待つ。要らない Run は「Discard」で破棄する。

## 4. やり直す

- **PR の plan**: PR のブランチに push し直す（空のコミットでよい）。
- **merge の後の Run**: UI の Workspace の「Overview」の「Start a run」で、最後に受け取った push から始める。「Start plan only」は `plan` 以上、「Start plan and apply」は `write` 以上。ここから始めた Run は自動では apply せず、確定か承認を待つ。
