# Organization を管理する

Organization、チームと役割、承認ポリシー、Run の上限、State の巻き戻しを、管理コマンドで扱う手順。EKS と k3s に共通。

- 対象: Organization の owner。管理コマンド（`statecairn-api …`）は、DB に届く端末で動かす。k3s では `deploy/k3s/admin.sh` を前に付ける（[k3s.md](../install/k3s.md) §5）。
- 新しいチームを迎えるときの順番は [onboarding.md](onboarding.md)。

## 1. 最初の Organization

- `statecairn-api bootstrap -organization <名前>` は、所有者チームのトークンを**標準出力**に出す。Job で走らせるとログに残るので、DB に届く運用者の端末から一度だけ実行する。`-tfrc <ファイル> -hostname <CLI がつなぐホスト名[:ポート]>` を付けると、画面に出さずに CLI の設定ファイル（`credentials` のブロック。`TF_CLI_CONFIG_FILE` で渡す）を新しく作って書く。ファイルがすでにあれば、何もせずに失敗する。
- API Pod への `kubectl exec` は使わない（exec は Pod の中の認証情報に触れる強い権限なので、運用者に持たせない）。

## 2. チームと役割

所有者チームのほかに、Project や Workspace ごとに権限を分けるチームを作る。どの操作も監査ログに残る。役割ごとにできることは [roles.md](../use/roles.md)。

- `statecairn-api create-team -organization 名前 -name チーム名`（標準出力にチームの ID）、`list-teams -organization 名前`、`delete-team -team team-…`
- `statecairn-api set-project-role -project prj-… -team team-… -role read|plan|write|maintain|admin`（外すのは `remove-project-role`）
- `statecairn-api set-workspace-role -workspace ws-… -team team-… -role none|read|plan|write|maintain|admin`。その Workspace に限って Project の役割を上書きする。`none` で、そのチームから隠す（外すのは `remove-workspace-role`）
- 確認は `statecairn-api list-roles -organization 名前 [-team team-…]`
- メンバーは、GitHub のチームとの対応づけ（`link-team`）で入る。
- **権限を分けたトークン**（CI など）は、用途ごとにチームを作って役割を与え、`statecairn-api create-team-token -team team-… [-ttl 2160h] [-description 説明]` で発行する（標準出力に 1 回だけ。既定 30 日、最長 365 日）。失効は `revoke-token`、一覧は `list-tokens -owner team-…`。所有者チームのトークンは Organization 全体の admin になるので、警告が出る。トークンを持つチームを承認ポリシーの承認者にすると、`set-approval-policy` が警告を出す（CI のチームを承認者にしない）
- チームを消すと、役割とメンバーが消え、そのチームのトークンは失効する。所有者チーム、承認ポリシーの承認者のチーム、承認を待つ Run があるチームは消せない。
- 役割・承認ポリシー・通知・Workspace の設定・変数を、リポジトリの設定ファイルでまとめて管理するときは、`config-plan` / `config-apply` / `config-vars` を使う（[config-as-code.md](config-as-code.md)）。

## 3. 承認ポリシー

- apply の前に本人以外の承認を必須にする Workspace / Project には、DB に届く端末から `statecairn-api set-approval-policy (-workspace ws-… | -project prj-…) -approver-team team-… [-required N] [-allow-self-approval] [-allow-auto-apply]` でポリシーを置く（確認は `list-approval-policies -organization 名前`、削除は `delete-approval-policy`。どれも監査ログに残る）。承認者のチームには、CI 用のチーム（そのトークンで Run を作るチーム）を入れない（作成者がチームの Run では、そのチームのメンバーの承認も数えるため）。

## 4. Run の上限

- Project ごとの同時実行数（plan と apply を合わせた数）は既定で 3。変えるときは、DB に届く端末から `statecairn-api set-project-limits -project prj-… -max-concurrent-runs N`（1〜100。監査ログに残る）。全体の上限（`STATECAIRN_MAX_CONCURRENT_RUNS`、`STATECAIRN_MAX_CONCURRENT_SPECULATIVE`）を超える値を入れても、全体の上限が先に効く。
- Run と構成バージョンの作成は、利用者・チームごとに 1 分あたり 30 件・60 件まで（`STATECAIRN_RUN_CREATE_PER_MINUTE`、`STATECAIRN_CONFIG_VERSION_CREATE_PER_MINUTE`。`0` で制限しない）。超えた要求は 429 になり、CLI は何も表示せずに待って再試行する。拒否は監査ログに `denied`（`reason: rate_limited`）で残る。

## 5. プロバイダの依存ロックファイル

- **プロバイダの依存ロックファイル（`.terraform.lock.hcl`）は、既定ですべての Workspace で必須**（既存の Workspace も含む）。ランナーは `terraform init -lockfile=readonly` を実行する。
  - 作業ディレクトリにロックファイルがない構成や、ロックファイルにない provider を使う構成の Run は、`init` で失敗する。ログには、ロックファイルが必須であることを示す `statecairn:` の 1 行と、terraform の「Provider dependency changes detected」が出る。組み込みの provider（`terraform_data` など）だけの構成は、ロックファイルがなくても通る。
  - 利用者への案内: 手元の作業ディレクトリで `terraform init` を実行し、作られた `.terraform.lock.hcl` をコミットする。ロックファイルには、ランナーのプラットフォーム（linux_amd64、arm64 のノードを使うなら linux_arm64）のチェックサムが要る。手元と違うプラットフォームのチェックサムを足すには `terraform providers lock -platform=…` を使う（terraform 自身の警告が案内するコマンド）。
  - ロックファイルを用意できない Workspace だけ、DB に届く端末から `statecairn-api set-provider-lock -workspace ws-… -required false` で外す（監査ログに `workspace.update`、`setting: provider_lock_required` で残る）。外した Workspace は `SELECT id, name FROM workspaces WHERE NOT provider_lock_required` で洗い出せる。UI の Workspace の画面にも表示される。
  - **この設定を入れた版へ更新するときは、API とランナーのイメージを同じリリースのダイジェストで一緒に更新する。** 古いランナーは設定を知らずに無視する。

## 6. State の版と巻き戻し

- Workspace の State の版は、DB に届く端末から `statecairn-api list-state-versions -workspace ws-… [-limit N]` で新しい順に見られる（serial、作成者、Run、リソースの数、巻き戻し元、現在の版の印。State の中身は出ない）。
  Workspace の `read` 以上の利用者は、UI の Workspace の「States」のタブでも同じメタデータを見られる（中身とダウンロードはない。巻き戻しは管理コマンドだけ）。
- State を過去の版に戻すときは、DB に届く端末から `statecairn-api rollback-state -workspace ws-… -to sv-… -reason 理由 [-wait 2m]`。
  - コマンドは要求を DB に置くだけで、API のプロセスが実行する（State を復号できるのは API だけのため）。結果（新しい版の ID と serial、または失敗の理由）を待って表示する。10 分以内に API が取らなかった要求は実行されずに `expired` になる。
  - Workspace がロックされている間（Run の実行中を含む）は失敗する。終わってからやり直す。
  - 戻るのは State だけで、実際のリソースは変わらない。**巻き戻しの後は `terraform plan` で差分を確かめる。** 巻き戻しの前の State で作った plan の apply は、古い State の Run として拒否される。
  - 巻き戻しも1つの版として残る。取り消すときは、巻き戻す前の版を指定してもう一度巻き戻す。要求と結果は監査ログ（`state_version.rollback_request`、`state_version.rollback`）に理由とともに残る。

## 7. 構成バージョンの保管期間

- 作成から 30 日を過ぎ、使う Run がすべて終わった構成バージョンは、Workspace の最新のものと、apply に使った最新 10 個（`STATECAIRN_CONFIG_VERSION_KEEP_APPLIED`）を除いて `archived` になり、S3 のアーカイブが消える（`STATECAIRN_CONFIG_VERSION_RETENTION`、既定 `720h`）。消した版はバケットのライフサイクル（`state_noncurrent_days`）で消える。
