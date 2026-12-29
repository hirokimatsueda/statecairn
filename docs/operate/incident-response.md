# インシデントの対応（ランブック）

statecairn の資格情報や配布物が侵害された（その疑いがある）ときに、運用者が行うことをまとめる。HCSEC-2026-64（HashiCorp の CI と HCP Terraform への不正アクセス）を受けて作った。

- 対象: EKS（kubernetes.md）と k3s（k3s.md）。
- 前提資料: [threat-model.md](../about/threat-model.md)、[release.md](../contributing/release.md)。
- 凡例: **[未検証]** は、手順として書いたが、まだ通しで試していないもの。演習で確かめたら、§7 に記録して印を外す。

---

## 1. 原則

1. **先に証拠を守る。** 監査ログは DB の `audit_log` と、S3 の監査ログ用バケット（Object Lock のコンプライアンスモード。kubernetes.md §2.2）にある。S3 の側は保持期間中は消せないので、DB が改ざんされても照合できる。DB の `audit_log` は、アプリのロールでは追記しかできない。
2. **止めるのは、広げないため。** 止める範囲は §2 の順で広げる。全部を止めると、State の巻き戻し（API が実行する）や監査ログの S3 への書き出し（API が 5 分ごとに行う）も止まる。
3. **入れ替えは、侵害された経路の資格情報から。** §3 の表で、何が漏れたら何を入れ替えるかを引く。
4. **記録する。** 何を・いつ・誰が行ったかを、インシデントの記録（チームの課題管理など）に残す。管理コマンドの操作は、監査ログにも主体 `system`、`"source": "cli"` で残る。

---

## 2. 止める

上から順に、必要なところまで行う。

| 段階 | 止まるもの | 操作 |
|---|---|---|
| ① GitHub からの入口 | PR の plan と merge の apply（webhook） | GitHub の App の設定で webhook を無効にする（Active を外す）。k3s では、加えて `kubectl -n statecairn scale deploy/statecairn-cloudflared --replicas=0` |
| ② 変更（保守の状態） | CLI・UI からの変更（Run の作成、承認と確定、State の書き込み、ロック、変数・Workspace・タグの変更）、新しいフェーズの開始、GitHub のイベントからの Run の作成、期限によるログ・plan・構成・webhook の配信の削除。読み取り（State、出力、Run、ログ）、アンロック、discard、cancel、トークンの失効と UI からの**作成**、ログイン（GitHub のチームの所属の同期を含む）は続く。UI のセッションが漏れた疑いがあれば、§4.1 も行う | 管理コマンド `statecairn-api set-maintenance -on -reason TEXT`（§2.1） |
| ③ 実行中の Run | ランナーの Job | ② から 30 秒以上おいてから `kubectl -n statecairn-runners delete jobs --all`。`show-maintenance` の `running phases` が 0 になるまで、`kubectl -n statecairn-runners get jobs` で残りを確かめる（② の直前に始まったフェーズの Job は、最長 30 秒遅れて作られる）。Run は失敗として終わる（ランナーが API に結果を返せないため） **[未検証]** |
| ④ API 全体 | CLI、UI、ランナー API、監査ログの書き出し、State の巻き戻し | `kubectl -n statecairn scale deploy/statecairn-api --replicas=0` |

- ④ の後も、管理コマンド（`statecairn-api revoke-token` など）は使える。管理コマンドは API を通らず、DB に直接つなぐ（EKS は DB に届く端末から、k3s は `deploy/k3s/admin.sh`）。
- 再開は逆の順に行う。④ は `--replicas=2`（k3s は `deploy/k3s/up.sh` で入れ替える）。
- **API の侵害が疑われるときは、② では足りない。** 保守の状態は DB の表で、管理コマンドはアプリと同じ DB のユーザーでつなぐので、侵害された API は保守の状態を外せる。④ で止める。

### 2.1 保守の状態

```sh
statecairn-api set-maintenance -on -reason "incident 2026-12-12: token leak"   # 入れる
statecairn-api show-maintenance                                                # 状態、開始時刻、理由、保留の GitHub イベントの数、実行中のフェーズの数
statecairn-api set-maintenance -off -process-held-events                       # 外す（保留のイベントから Run を作る）
statecairn-api set-maintenance -off -drop-held-events                          # 外す（保留のイベントを捨てる）
```

- 理由は監査ログ（`maintenance.on`）と `show-maintenance` にだけ出る。利用者には見せない。
- `-on` が返ったあとは、新しいフェーズは始まらず、GitHub のイベントから Run は作られない。実行中のフェーズは最後まで動く（`-on` の直前に始まったフェーズの Job は、そのあとに作られることがある）。止めたいときは ③ を行う。
- 保守の前に発行された State のアップロードの URL も、保守の間は 423 で拒否する。その版は pending のまま残る（Workspace のロックも残る）。保守を外したあと、利用者が同じ操作をやり直せば、新しい版が古い pending の版に代わる。やり直さないなら、管理者が force-unlock で捨てる。
- 保守の間、CLI の変更は 423 と「statecairn is in maintenance mode」のエラーで、すぐ終わる。UI は全ページに帯を出し、承認・確定・タグの変更のボタンを出さない。拒否はすべて監査ログ（`maintenance.denied`）に残る。
- GitHub の webhook は受け取り続け、イベントを保留する。「保留」は処理を待つイベントすべてで、保守の前に届いて再試行を待っているものも含む。保留があるとき、`-off` は `-process-held-events` か `-drop-held-events` のどちらかを必ず求める。保守の間の merge から apply が始まってよいかを、インシデントの中身から決める。捨てた PR の plan は、次の push でやり直される。
- 保守に入った時点で、ローカル実行の `terraform apply` が途中だった利用者は、State を保存できず、`errored.tfstate` が手元に残る（Workspace のロックも残る）。保守を外したあと、その利用者に次を頼む:

  ```sh
  terraform force-unlock -force <organization>/<workspace>
  terraform state push errored.tfstate
  ```

  互換テスト（`TestMaintenanceStateOfLocalApply`）で確かめた手順。利用者が `force-unlock` の権限を持たない場合は、管理者が行う。

---

## 3. 何が漏れたら、何を入れ替えるか

| 漏れたもの（疑い） | できてしまうこと | 入れ替え | 手順 |
|---|---|---|---|
| 利用者・チームの API トークン（`sc1_…`） | その権限での Run、State の読み書き | 失効 | §4.1 |
| UI のセッション | その利用者の操作 | セッションの終了 | §4.1 |
| GitHub App の秘密鍵・Client secret | installation token の発行（App の権限の範囲でリポジトリを読む）、ログインの偽装の一部 | GitHub で作り直す | §4.2 |
| webhook の secret | 偽の webhook（PR の plan、merge の apply の起動） | GitHub と Secret で作り直す | §4.2 |
| Project 用の GitHub App の秘密鍵・webhook の secret（`STATECAIRN_GITHUB_PROJECT_APPS_FILE` の 1 つの App） | 秘密鍵: その App のインストールの範囲でリポジトリを読み、check run を書く。webhook の secret: その App で対応づけた Workspace への偽の webhook（ほかの App や今の App の範囲には効かない） | その App の分だけ GitHub と Secret で作り直す | §4.2 |
| DB の接続文字列（`app-url`、`toolsync-url`、`migrate-url`） | それぞれのロールの権限での読み書き。`toolsync-url` は terraform の版の登録、`migrate-url` は DDL | パスワードの変更 | §4.3 |
| ランナー API の証明書の鍵、CA の鍵 | ランナー API のなりすまし | 発行し直す | §4.4 |
| API の Pod（コードの実行） | 上の API の資格情報すべて、State 用・秘密用の KMS 鍵での復号、任意の `sc-` の ServiceAccount の Job（RR-3） | §4.1〜§4.4 のすべて、AWS の一時的な認証情報の無効化（§4.5） | §4.5 |
| ランナーの Pod（plan・apply の中のコード） | その Run の Workspace の State と変数、その ServiceAccount の IAM ロール（RR-1） | その Workspace の変数の秘密と、そのロールの一時的な認証情報 | §4.5 |
| terraform の配布物（HashiCorp 側の侵害） | ランナーでの任意のコードの実行 | 版の登録から外す | §4.6 |
| statecairn のイメージ・リリース | API とランナーでの任意のコードの実行 | 前の版に戻す | §4.7 |
| KMS の鍵の管理の権限（鍵ポリシー・グラントの改ざん） | 知らない主体に、State 用・秘密用の鍵での復号を許す | KMS の鍵（新しい鍵に移し、古い鍵を無効にする） | §4.8 |
| DB のダンプ・バックアップ、State 用バケットの写し（KMS の権限は漏れていない） | まだ何もできない（中身は KMS の鍵で守られている） | KMS の鍵（移したあと、古い鍵を削除する） | §4.8 |

---

## 4. 手順

### 4.1 トークンとセッション

```sh
statecairn-api list-tokens [-owner user-…]            # 値は出ない
statecairn-api revoke-token -id at-…                    # 1 つ失効させる
statecairn-api revoke-sessions -user user-… -tokens     # その利用者のセッションとトークンをすべて
statecairn-api revoke-all-tokens [-sessions]            # すべてのトークン（とセッション）の数を数えるだけ
statecairn-api revoke-all-tokens [-sessions] -confirm   # 利用者とチームのすべてのトークン（とすべてのセッション）を失効させる
```

- 失効したトークンの使用は、監査ログに `api_token.use` の `denied` で残る。漏れたトークンが使われ続けているかを、ここで見る。
- どのトークンが漏れたか分からないときは、`revoke-all-tokens -confirm` ですべてを一度に失効させる。1 つのトランザクションで行い、トークンごとに監査ログ（`api_token.revoke`、`"all": true`）が残る。所有者チームのトークンも失効するので、後で `create-team-token -team team-…` で発行し直す。利用者には UI でトークンを作り直してもらう。ランナーの資格情報（Pod の ServiceAccount のトークン）と一時 URL は対象外（どちらも短命）。

### 4.2 GitHub App

1. GitHub の App の設定で、新しい秘密鍵（または Client secret、webhook の secret）を作る。
2. Secret を作り直す（EKS は `statecairn-github`、`statecairn-github-webhook`。k3s は k3s.md §5.1 の `prepare.sh` の後に `up.sh`）。
3. API を入れ替える（`kubectl -n statecairn rollout restart deploy/statecairn-api`。API は起動時にしか読まない）。
4. 古い秘密鍵（Client secret）を GitHub で削除する。
5. App の installation token は 1 時間で切れる。急ぐ場合は、Organization の App の設定で、App のインストールを一時停止する **[未検証]**。

**Project 用の App**（github-app.md §7）の場合は、漏れた App の分だけを入れ替える。
1. GitHub でその App の秘密鍵（または webhook の secret）を作り直す。
2. JSON のファイルのその App の項目を書き換えて、Secret `statecairn-github-project-apps` を置き換える。
3. API を入れ替える。

- 影響は、その App のインストールと、その App で対応づけた Workspace の範囲に限られる。
- 監査ログの `github.webhook` の `details.app` と `workspace.vcs_link` の `details.app` で、その App を通した配信と対応づけを確かめる。
- 急いで止める場合は、ファイルからその App を消して API を入れ替える。その App の経路は 404 になり、対応づけの Run も作られない。対応づけは DB に残る。

### 4.3 DB の接続文字列

1. 対象のログインのユーザーのパスワードを変える（RDS はマスターユーザー、k3s は Postgres の Pod の中の `psql`。履歴に残らない方法、例: `\password`）。
2. Secret `statecairn-database` の該当するキーを作り直す。k3s では `deploy/k3s/local/postgres.env` と `database.env` の両方を書き換える。
3. API を入れ替える。`toolsync-url` と `migrate-url` は、次のデプロイの Job から新しい値を使う。
4. `migrate-url` が漏れた場合は、DDL で表や権限を変えられた可能性がある。§5 の照合を行う。

**[未検証]** k3s で `postgres.env` を書き換えても、動いている Postgres のパスワードは変わらない（初期化の 1 回しか読まない）。1. の変更と 2. を揃える。

### 4.4 ランナー API の証明書

- k3s: `deploy/k3s/prepare.sh --renew-certs` の後に `deploy/k3s/up.sh`（k3s.md §6）。CA の鍵が漏れた場合は、`local/ca.key` と `local/ca.crt` を消してから `prepare.sh` を実行し直し、CLI の利用者に新しい CA を配る **[未検証]**。
- EKS: kubernetes.md §4 の手順で発行し直し、Secret を作り直して API を入れ替える。

### 4.5 API やランナーの Pod の侵害

1. §2 の ④ で止める。Pod は消さずに、調べるなら `kubectl get pod -o yaml` とログを先に保存する（Pod を消すと、ログも消える）。
2. §4.1〜§4.4 を行う。
3. AWS: API のロールとランナーのロールで発行された一時的な認証情報を無効にする（IAM のロールの「Revoke active sessions」。それより前に発行されたセッションを拒否するポリシーをロールに足す）**[未検証]**。CloudTrail で、それらのロールの操作を確かめる（threat-model RR-3 の apply 用ロールの監視）。
4. KMS: API の Pod が侵害された場合、State と秘密は、その間に復号された可能性がある。State の中の秘密（provider の資格情報など）と、Workspace の変数の秘密を、それぞれの発行元で入れ替える。**KMS の鍵の入れ替え（§4.8）では守れない**: 中身はもう読まれたものとして扱う。
5. Kubernetes: API の ServiceAccount は、ランナーの Namespace に Job を作れる。ランナーの Namespace の Job と Pod の一覧を確かめ、身に覚えのないものを消す。

### 4.6 terraform の配布物

1. `STATECAIRN_TERRAFORM_VERSIONS`（ConfigMap `statecairn-config`）から、疑わしい版を外す。
2. `sync-tool-versions` の Job を動かす（k3s は `up.sh`）。外した版は無効になり、既定の版も外れる。登録は、署名を検証した SHA256SUMS の SHA-256 でしか行われない。
3. その版で動いた Run を、監査ログと Run の一覧で確かめる。
4. provider は、Workspace の lock file の検証（既定で必須）で、記録したハッシュと違うものを拒否する。

### 4.7 statecairn のソース・イメージ

statecairn はイメージを配布しない。運用者は、タグのコミットから各自ビルドする（release.md、about/image-licenses.md）。

1. 動いているイメージのコミットを、ラベル `org.opencontainers.image.revision` で確かめる（`docker buildx imagetools inspect --raw` などで設定を読む）。そのコミットが、ビルドしたつもりのタグのコミットで、main の履歴にあること（`git merge-base --is-ancestor <コミット> origin/main`）を確かめる。タグを作れるのはオーナーだけ（release.md の「前提」）。
2. 疑わしければ、レジストリ（EKS）やノード（k3s）に残した前の版のイメージのダイジェストで、`prepare.sh`（k3s）またはオーバーレイ（EKS）を書き換えて、デプロイし直す。残していなければ、前の版のタグのコミットからビルドし直す（Alpine のパッケージが消えていると失敗する。kubernetes.md §5）。
3. マイグレーションは前進だけ。新しい版で足したマイグレーションが当たっていれば、前の版の `migrate` の Job は失敗する（知らない番号があるため）。API はスキーマの版を起動時に確かめないので動くが、スキーマと合う保証はない。この場合は、前の版に戻さず、問題を直した版を作り直す。

### 4.8 KMS の鍵の入れ替え

鍵ポリシーやグラントが改ざんされた疑い、または DB・S3 の写しが漏れた疑いがあるとき（§3）。古い鍵の下にあるデータキーを、KMS の `ReEncrypt` で新しい鍵に移し、古い鍵を無効にする。API を止めずに行える。State 用（`state`）と秘密用（`secrets`）は別々に行う。以下は state の鍵の 1 世代めから 2 世代めへの例。

**鍵ポリシーやグラントの改ざんが疑われるとき**は、1 の前に、変更できた主体（Terraform を apply する資格情報、管理者のロール）の資格情報を入れ替える。そのうえで CloudTrail で、古い鍵への `PutKeyPolicy`・`CreateGrant` と、その後の `Decrypt` を調べる（誰が何を読めたかの見積もり）。先に入れ替えないと、新しい鍵も同じ主体に変えられる。

1. Terraform（`statecairn` モジュール）で新しい世代を足し、古い世代を `old` にして apply する。別名が新しい鍵を指し、以後 API は新しい鍵で暗号化する。古い鍵は API が復号できるまま。API の再起動は要らない。
   ```hcl
   key_generations = {
     state   = { "1" = "old", "2" = "current" }
     secrets = { "1" = "current" }
   }
   ```
   API のロールの `GenerateDataKey` は、同じ apply で新しい鍵に移る（別名の切り替えは、ロールの変更の後に行われる）。IAM の変更が行き渡る前に別名が切り替わると、その間の暗号化（State の保存など）が失敗しうる **[要確認]**。利用の少ない時間に行い、失敗した操作はやり直してもらう。

   runner-roles を別の構成で apply している場合は、その構成の `statecairn_kms_key_arns` に新しい鍵の ARN（出力 `kms_key_arns`）を足して apply する（ランナーのロールに、statecairn の鍵を使わせないため）。
2. 同じ構成に `rewrap_job = { key = "state", from = "1", to = "2" }` を足して apply する。ジョブのロール（`ReEncryptFrom`・`ReEncryptTo` と、State 用バケットの一覧・読み・書き。`Decrypt` はない）ができる。出力 `rewrap` に、鍵の ARN とロールの ARN が出る。
3. `deploy/rewrap/rewrap.yaml`（k3s は `rewrap-k3s.yaml`）の `<…>` を出力 `rewrap` の値で、イメージを API と同じダイジェストで書き換え、`-dry-run` のまま `kubectl apply` する。`kubectl -n statecairn logs job/statecairn-rewrap` で、置き場所ごとの件数（`OLD` が移す数）を見る。
4. `kubectl -n statecairn delete job statecairn-rewrap` で消し、`-dry-run` を外して apply し直す。終わったらログを見る。`FAILED` が 0 でなければ、ログの行（S3 のキーか行の ID と理由）を調べる。途中で止まっても、もう一度動かせば続きから終わる。
5. Job を消し、`-dry-run` に戻して apply し直し、すべての置き場所の `OLD` と `FAILED` が 0 なのを確かめる（別名の切り替えが行き渡る前に古い鍵で書かれたものがあれば、0 にならない。そのときは 4 をもう一度）。監査ログに `kms.rewrap_started` と `kms.rewrap_finished` が残る。
   ジョブのロールは S3 の現行のオブジェクトを書き換えられる（条件なしの `PutObject`。偽造はできず、古い版から戻せる）。作業の間だけ作り、5 が終わったらすぐに 6 で消す。
6. 5 から時間がたったときは、もう一度 `-dry-run` で 0 を確かめてから進む。Job と ServiceAccount を消す（`kubectl delete -f`）。Terraform で `rewrap_job` を外し、古い世代を `disabled` にして apply する（ジョブのロールが消え、古い鍵が無効になる）。`terraform plan` で State と変数が読めることを確かめる。無効にした鍵は、有効に戻せる。
7. **古い鍵の削除**: DB のバックアップ（RDS のスナップショット。k3s ではバックアップ用バケットの写しも。最長で `backup_retention_days` の 2 倍残る。db-restore.md §1.1）と S3 の古い版（`state_noncurrent_days`）には、古い鍵で包んだデータキーが残る。いちばん長いバックアップの保持期間が過ぎてから、古い世代を `deleted` にして apply する（削除の予約。待機期間 30 日。削除した鍵で暗号化したデータは、二度と戻せない）。それまでにバックアップから戻す必要が出たら、古い世代を `old` に戻す。世代は一覧から外せない（外すと validation で止まる）。

- **plan に `aws_kms_key.this[...]` の destroy が出たら**、7 のつもりでなければ apply しない。誤って削除を予約したときは、待機期間のうちに次で戻す（KMS 開発者ガイド「Scheduling and canceling key deletion」: 取り消した鍵は無効の状態になる）。`deleted` にした世代を `old` に戻すだけでは、元の鍵にはならない（新しい鍵が作られる）。
  ```sh
  aws kms cancel-key-deletion --key-id <鍵の ARN>
  aws kms enable-key --key-id <鍵の ARN>          # disabled に戻すなら不要
  # key_generations を元に戻してから、鍵を Terraform の State に戻す
  terraform import 'aws_kms_key.this["state-1"]' <鍵の ID>
  terraform plan                                   # 鍵の作成も destroy も出ないこと
  ```
  **[要確認]** この戻し方は演習で確かめる。

- **[要確認]**（演習で確かめて §7 に記録する）: 鍵ポリシーの条件のもとで `ReEncrypt` が通ること、バージョニングを有効にしたバケットでの `If-Match` つきの書き込み、別名の切り替えが行き渡るまでの時間、無効にした鍵での `terraform apply`（自動ローテーションの設定の読み取り）、件数と所要時間。API のロールの拒否（同じアカウントの別の鍵のエンベロープを開けないこと、別名を向け直すと保存が失敗すること）。

---

## 5. 照合と復旧

- **監査ログ**: DB の `audit_log` と S3 の `audit/*.jsonl` を `id` で突き合わせる。DB にしかない行（まだ書き出していない最後の 5 分）を除き、食い違いは改ざんを意味する。
- **DB の権限**: マイグレーションのロールが侵害された疑いがあれば、表の権限（`\dp`）と `schema_migrations` を、リポジトリの `migrations/` と照合する。
- **State**: `statecairn-api list-state-versions -workspace ws-…` で、身に覚えのない版を探す。戻すときは `rollback-state`（API が動いている必要がある。[organization.md](../admin/organization.md) §6）。巻き戻しの後は `terraform plan` で差分を確かめる。
- **terraform の版の登録**: `statecairn-api list-tool-versions` の SHA-256 を、HashiCorp が公開した SHA256SUMS と照合する。

---

## 6. 足りないもの（後続）

| 項目 | 今の回避 |
|---|---|
| 演習 | §7 に記録する |

---

## 7. 演習の記録

まだ行っていない。
