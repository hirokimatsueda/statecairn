# 運用手順書: DB のバックアップと戻し方

- 対象:
  - §1〜§3 は k3s（[k3s.md](../install/k3s.md)）。
  - §4（戻したときの食い違いの直し方）は、k3s と EKS（RDS から戻したとき。[kubernetes.md](../install/kubernetes.md) §2.4）に共通。
- **[要確認]** の付いた手順は、まだ一度も通しで行っていない。最初の訓練（§5）で確かめ、結果をこの文書に書いて印を外す。

---

## 1. バックアップ（k3s）

### 1.1 仕組み

- CronJob `statecairn-backup`（namespace `statecairn`）が、毎日 UTC の 18:00（日本時間の 3:00）に動く。
  1. `pg_dump --format=custom` で、読み取り専用のユーザー `statecairn_backup` として DB を写す。
  2. `statecairn-api backup-db` が、写しを statecairn の封筒暗号化（種類 `db-backup`）で包み、バックアップ用バケットの `db/<UTC の日時>-dbb-<ID>.dump` に置く。
- バックアップのロールができるのは、置くことと、データキーを作ることだけ。一覧、読み、消すことはできない。
- 写しを開けるのは、戻すときだけ作るロール（§3）と、break-glass の主体。API のロールは開けない。
- 保持はバケットのライフサイクルで、既定 35 日（Terraform の `backup_retention_days`）。上書きされた版も同じ日数残るので、最長で 2 倍残る。
- 写しの上限は 256 MiB（`-max-bytes`）。超えると、そのバックアップは失敗する。

### 1.2 確かめる（週に 1 回と、デプロイの後）

```sh
# CronJob が最後に動いた時刻と、Job（名前は statecairn-backup-<数>。成功と失敗の数）
kubectl -n statecairn get cronjob statecairn-backup
kubectl -n statecairn get jobs
# 本体のコンテナのログ: "backed up <バイト数> bytes to db/… in …"
kubectl -n statecairn logs job/<Job の名前> -c backup
# バケットの中（運用者の AWS の資格情報で。一覧はバケットポリシーで止めていない）
aws s3 ls s3://<Terraform の出力 backup.bucket>/db/
```

- 毎日 1 つずつ増えていて、大きさが急に変わっていないことを見る。
- 失敗した Job は、`-c dump`（pg_dump）と `-c backup` のログを見る。
  - 上限を超えた: DB の大きさを確かめる（`kubectl -n statecairn-db exec postgres-0 -- psql -U postgres -tAc "SELECT pg_size_pretty(pg_database_size('statecairn'))"`）。写しは圧縮されるので、DB の大きさより小さい。上限を上げるなら、`-max-bytes` と、Pod のメモリの上限（640Mi）と emptyDir の上限（512Mi）も合わせて上げる。
  - AWS の拒否: Terraform の出力 `backup.role_arn` と、ConfigMap の `STATECAIRN_BACKUP_ROLE_ARN` が合っているか。

### 1.3 手で取る（作業の前など）

```sh
kubectl -n statecairn create job --from=cronjob/statecairn-backup backup-$(date -u +%Y%m%d%H%M)
```

---

## 2. いつ戻すか

- ノードのディスクが壊れて、Postgres のデータが失われたとき。
- DB の中身が壊れた、または消されたとき。
- 戻すと、バックアップの時点より後の変更は DB から消える（§4）。一部の行の誤りなら、戻さずに管理コマンドや UI で直すほうが失うものが少ない。

---

## 3. 戻す（k3s）

戻すバックアップの時刻を T とする。T は、キーの日時より最大で 1 時間前になりうる（キーの日時は写しを暗号化したときで、pg_dump はその前に動く。Job の上限が 1 時間）。§4 では、キーの日時の 1 時間前から後を調べる。

### 3.1 止める

```sh
kubectl -n statecairn scale deploy/statecairn-api --replicas=0
# 戻している途中の DB を写さないように
kubectl -n statecairn patch cronjob statecairn-backup -p '{"spec":{"suspend":true}}'
```

- API が止まると、Run の Job と GitHub の webhook も止まる（webhook は届かず、GitHub に失敗として残る）。

### 3.2 空の DB を用意する

- **中身が壊れただけのとき**（Postgres は動いている）:

  ```sh
  kubectl -n statecairn-db exec -i postgres-0 -- psql -v ON_ERROR_STOP=1 -U postgres -d postgres <<'SQL'
  DROP DATABASE statecairn;
  CREATE DATABASE statecairn OWNER statecairn_migrate;
  SQL
  ```

  - つながっているものが残っていると、`DROP DATABASE` が失敗する。API を 0 にしたこと、管理コマンドを動かしていないことを確かめる。
- **ディスクが壊れたとき**: PVC `postgres-data` を作り直し、`postgres-0` を作り直す。新しいボリュームでは、初期化（`init.sh`）がロールと空の DB `statecairn` を作る。**[要確認]** local-path で PVC を作り直す順番（訓練で確かめる）。
  - 作り直した Postgres は、`local/postgres.env` のパスワードで初期化される。
  - バックアップのユーザー `statecairn_backup` は `init.sh` では作られない。§3.5 の `up.sh` が作る。
- どちらの場合も、ロール（`statecairn_migrate`、`statecairn_api`、`statecairn_app`、`statecairn_tools`、`statecairn_toolsync`）があることを確かめる（`psql -U postgres -c '\du'`）。ロールはバックアップに入っていない。

### 3.3 戻すジョブを動かす

1. Terraform（example-k3s を写した構成）で、statecairn モジュールに `db_restore = true` を渡して apply する。出力 `restore.role_arn` を控える。
2. 戻すバックアップのキーを選ぶ: `aws s3 ls s3://<バケット>/db/`。
3. `deploy/backup/restore-k3s.yaml` を写し、次を書き換える。
   - `<key>` と `<role_arn>`
   - API のイメージ: `kubectl -n statecairn get deploy statecairn-api -o jsonpath='{.spec.template.spec.containers[0].image}'`
   - Postgres のイメージ: `kubectl -n statecairn-db get statefulset postgres -o jsonpath='{.spec.template.spec.containers[0].image}'`
4. 当てて、終わるのを待つ。

   ```sh
   kubectl apply -f <写したファイル>
   kubectl -n statecairn wait job/statecairn-restore --for=condition=complete --timeout=30m
   kubectl -n statecairn logs job/statecairn-restore --all-containers
   ```

   - `fetch` のログ: `wrote <バイト数> bytes from db/… to /work/statecairn.dump`
   - `restore` は、1 つのトランザクションで戻す。失敗したら何も残らないので、原因を直してから、ジョブを消して当て直す。

### 3.4 保守の状態にする

```sh
deploy/k3s/admin.sh set-maintenance -on -reason "restore from db/…"
```

- 保守の状態は DB にある。API を起こす前に入れる（戻した DB は、T の時点の保守の状態を持っている）。

### 3.5 食い違いを直し、API を起こす

1. §4 の食い違いのうち、§4.2 の 3（State の版）のほかを直す（`admin.sh` で動かす管理コマンドは、API が止まっていても動く）。
2. `deploy/k3s/up.sh`: マイグレーション（バックアップより後に statecairn を上げていた場合）、バックアップのユーザーの作成、API の起動（レプリカの数はマニフェストの値に戻る）。API は保守の状態のまま起きる。
3. §4.2 の 3 で State の版を登録し直す（State を開けるのは API だけなので、API が起きている必要がある）。
4. 動作を確かめる: UI に保守の帯が出る。`admin.sh list-state-versions -workspace ws-…` で、主な Workspace の現在の版が期待どおり。
5. 保守を外す: `admin.sh set-maintenance -off`（保留のイベントの扱いは [incident-response.md](incident-response.md) §2.1）。

### 3.6 片づける

```sh
kubectl delete -f <写したファイル>          # 平文の写しの emptyDir も消える
kubectl -n statecairn patch cronjob statecairn-backup -p '{"spec":{"suspend":false}}'
kubectl -n statecairn create job --from=cronjob/statecairn-backup backup-after-restore   # 戻した後の最初のバックアップ
```

- Terraform で `db_restore` を外して apply する（戻す用のロールが消える）。

---

## 4. 戻したときの食い違いを直す（k3s と EKS に共通）

T より後の変更は DB から消えるが、S3 と、監査ログの写し（Object Lock のバケットの `audit/*.jsonl`）には残る。

### 4.1 監査ログの写しを手元に取る

```sh
aws s3 cp --recursive s3://<監査ログのバケット>/audit/ ./audit/
# T より後の行（occurred_at は RFC 3339。まず head -1 で書式と時差を確かめ、同じ書式で T を書く）
cat audit/*.jsonl | jq -c 'select(.occurred_at >= "2026-12-14T17:00:00")' > after-t.jsonl
```

- 写しは 5 分ごとに書かれる。DB が壊れる直前の 5 分ほどは、写しにないことがある。

### 4.2 直すもの

| 消えたもの | 影響 | 直し方 |
|---|---|---|
| T の後に取り消したトークン、消したチーム、下げた役割 | **取り消したはずの権限が生き返る** | 下の 1、2 |
| T の後に作った State の版 | Workspace の現在の版が古くなる。次の apply が、T の後に作ったリソースを知らずに、もう一度作ろうとする | 下の 3 |
| T の後に消した Workspace などの State の本体 | DB には一覧があるが、S3 では現在の版でなくなっている | 下の 4 |
| T の後に作った Workspace、変数の変更、承認ポリシーなど | 消える | 下の 2 |
| T の後に作ったトークン、UI のセッション | 使えなくなる | 直さない（1 ですべて取り消す） |
| T の時点で動いていた Run | DB では実行中のまま残る | 下の 5 |

1. **トークンとセッションをすべて取り消す**。

   ```sh
   admin.sh revoke-all-tokens -sessions            # 数を確かめる
   admin.sh revoke-all-tokens -sessions -confirm
   ```

   - 利用者は `terraform login` をやり直す。チームのトークンは `create-team-token` で作り直す（[incident-response.md](incident-response.md) §4.1）。
2. **チーム、役割、設定**:
   - 設定ファイルで管理していれば、`config-plan -f …` で差分を見て、`config-apply -f …` で戻す。変数は `config-vars`（[config-as-code.md](../admin/config-as-code.md)）。
   - 管理していなければ、`after-t.jsonl` から `team.*`、`project_role.*`、`workspace_role.*` などを探し、管理コマンドで同じ変更をやり直す。

     ```sh
     jq -c 'select(.action | test("^(team|project_role|workspace_role)\\."))' after-t.jsonl
     ```

3. **State の版**: T の後に作った版を、管理コマンド `adopt-state-versions` で登録し直す。API を保守の状態のまま起こしてから行う（k3s は §3.5 の 3。EKS は §4.3）。
   - まず一覧を見る。`-since` は §3 の T（キーの日時の 1 時間前）。T より前の版がまざっても、DB にあるものは登録しない。

     ```sh
     admin.sh adopt-state-versions -audit after-t.jsonl -since 2026-12-14T17:00:00Z -dry-run
     ```

     - `adopt <ws> <sv> serial=<n>`: 登録する版。
     - `skip <ws> <sv> serial=<n> <理由>`: 登録しない版。理由は次のとおり。
       - `workspace_not_found`: Workspace が DB にない（T の後に作った）。版は登録できない（暗号化が Workspace の ID に結びついていて、作り直した Workspace の版としては開けない）。Workspace を作り直し、チームに、手元の State や `terraform import` で整え直してもらう。
       - `already_registered`: DB にある。何もしない。
       - `no_upload_in_audit_log`: CLI が版を作ったが、本体を送った行が写しにない（送らずに終わったか、写しにまだない）。
       - `workspace_locked`: Workspace がロックされている。ロックしている主体を確かめてアンロックし（保留の版があれば消える）、やり直す。
       - `serial_not_above_current`、`serial_repeated`: serial が DB の版と食い違う。版を登録せず、チームに確かめてもらう。
       - `too_many_versions`: 1 つの Workspace に 100 より多い。登録した後に、もう一度動かす。
   - 一覧で良ければ、`-dry-run` の代わりに `-reason` を付けて動かす。Workspace ごとに要求を 1 つ書き、API が版を開いて確かめ、Workspace ごとに全部を登録するか、何も登録しない。

     ```sh
     admin.sh adopt-state-versions -audit after-t.jsonl -since 2026-12-14T17:00:00Z -reason "restore from db/…"
     ```

     - `adopted <ws> <sv> serial=<n>`: 登録した。最後の版が現在の版になる。
     - `without-outputs` が付いた版は、JSON 版 State がなかったので、出力なしで登録した。出力は次の apply で戻る。それまで、その Workspace の出力を読む構成（`terraform_remote_state` など）は値を得られない。
     - `failed <ws> request <id>: <理由>`: その Workspace には何も登録していない。理由を直して、同じコマンドを動かし直す（登録した版は `already_registered` になる）。
   - 写しは 5 分ごとに書かれる。写しの最後の行の時刻より後に作った版は、このコマンドでは見つからない。その時刻より後に apply したチームがないかを、チームに確かめてもらう。あれば、チームは `terraform plan` で、そのとき作ったリソースが「作る」と出ないかを確かめ、出るものは `terraform import` などで整理してから apply する。
   - 一覧（`-dry-run` の出力）を、影響のある Workspace のチームへの知らせにも使う。
4. **消えた本体**: Workspace の削除などで T の後に消した本体は、State 用バケットの前の版として `state_noncurrent_days`（既定 30 日）の間残る。その Workspace を使い続けるなら、その間に、前の版を現在の版に戻す（運用者の break-glass の主体で）。使わないなら、Workspace を消し直す。
5. **T の時点で動いていた Run**: Job が報告しなくなった Run は、今の仕組みで失敗になる（`internal/runs` の Failed: 「報告しなくなった」）。**[要確認]** 戻した後に、実際に失敗に変わるまでの時間（訓練で確かめる）。変わらなければ、UI か CLI で discard する。

### 4.3 EKS（RDS から戻したとき）

- RDS から戻す操作そのものは、AWS の手順に従う（statecairn のモジュールの外。[kubernetes.md](../install/kubernetes.md) §2.4）。
- 戻した DB に API をつなぐ前に、§3.4 と同じく保守の状態にし（管理コマンドを DB に届く端末から）、§4 を行う。§4.2 の 3 は、API を保守の状態のまま、戻した DB につないで起こしてから行う。

---

## 5. 訓練（四半期に 1 回）

本番の DB には戻さない。一時的な namespace の Postgres に戻して、戻せることを確かめる。

1. 一時的な namespace を作り、`deploy/verify/postgres` と同じ Postgres（データは emptyDir）を立てる。`init.sh` のロールがあることを確かめる。
2. Terraform で `db_restore = true` にして apply する。
3. `restore-k3s.yaml` の写しで、`PGHOST` を一時的な Postgres の Service に変え、`PGPASSWORD` の参照を、その Postgres の `statecairn_migrate` のパスワードに変える。namespace とロールは `statecairn` のまま（戻す用のロールはその ServiceAccount にだけ対応づけてある）。
   - NetworkPolicy `backup-egress` は、外向きを `statecairn-db` の Postgres に限っている。一時的な Postgres を `statecairn-db` の外に立てるなら、訓練の間だけ許可を足す。**[要確認]** 訓練のときに、どちらの形にするかを決める。
4. 戻した DB と本番の DB で、主な表の行数を比べる（`organizations`、`workspaces`、`state_versions`、`runs`、`audit_log`）。本番はバックアップより後に増えているので、本番以下であることを見る。
5. 片づける: 一時的な namespace を消し、`db_restore` を外して apply する。
6. 結果を下の表に書く。

| 日付 | 戻したバックアップ | かかった時間 | 結果と気づいたこと |
|---|---|---|---|
| | | | |
