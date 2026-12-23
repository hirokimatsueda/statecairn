# 運用手順: Slack への通知

承認待ちや失敗、ドリフトの検出を、Slack のチャンネルに知らせる。EKS と k3s のどちらでも同じように使う。

## 1. 何が届くか

- 1 つの宛先は、Slack の 1 つのチャンネル（Incoming Webhook の URL 1 つ）。宛先には名前を付け、Project か Workspace ごとに、どの契機をどの宛先に送るかを管理コマンドで決める。
- 契機（`-events` で選ぶ。省くと太字の 3 つ）:

| 名前 | 届くとき |
|---|---|
| **`needs_attention`** | 本人以外の承認を待つ Run、または GitHub・UI から始めた Run が確定を待つ（だれかが UI で操作するまで止まる） |
| **`errored`** | Run が失敗した（ドリフトの確認の失敗を含む） |
| **`drifted`** | ドリフトの確認で、変更が見つかった |
| `applied` | apply が終わった |
| `created`、`planning`、`applying` | Run が作られた・plan を始めた・apply を始めた（量が多いので、チャンネルを分けて使う） |
| `canceled` | Run がキャンセル・破棄された |
| `workspace_deleted` | Workspace が削除された（Project にだけ設定できる） |

- CLI の `plan`、PR の plan、UI の「Start plan only」は、どの契機でも送らない（PR の plan の結果は GitHub の check run が伝える）。CLI で `apply` を実行した人が端末で yes を答える前の状態も送らない。
- 本文に載るのは、Organization・Project・Workspace の名前、Run の ID と Run の画面へのリンク、作った人、plan の件数、必要な承認の数だけ。Run やコミットのメッセージ、リソースのアドレス、ログ、変数の値、エラーの内容は載らない（詳しくは Run の画面で見る）。
- 1 つのチャンネルに送るのは 1 秒に 1 件まで（Slack の上限）。Slack が混んでいると答えたら（429）、言われた時間だけ待つ。送れなかった通知は、1 分・5 分・30 分・2 時間の間をあけて 5 回まで試し、24 時間たっても送れなければ諦める。
- 保守の状態の間は送らない。外した後、24 時間以内のものを送る。

## 2. Slack の準備

Slack の Workspace の管理者に頼むことがある（App の作成やインストールを制限している場合）。

1. Slack の App を 1 つ作る（statecairn 用）。
2. App の設定で「Incoming Webhooks」を有効にする。
3. 「Add New Webhook to Workspace」で、通知を送りたいチャンネルを選ぶ。チャンネルごとに繰り返す。
4. できた URL（`https://hooks.slack.com/services/…`）を控える。

- **URL は秘密。** 知っている人はだれでも、そのチャンネルに投稿できる。チャット、チケット、リポジトリに貼らない。

## 3. 宛先のファイルと Secret

宛先の名前から URL への JSON を、エディタでファイルに書く（`echo` で書くとシェルの履歴に URL が残る）。

```json
{
  "platform-alerts": "https://hooks.slack.com/services/…",
  "team-a": "https://hooks.slack.com/services/…"
}
```

- 名前は小文字の英字・数字・`-`（先頭は英字か数字、63 文字まで）。管理コマンドでこの名前を指定する。
- URL は `https://hooks.slack.com/services/` で始まり、そのあとは英数字・`_`・`-` と `/` だけ。ポート、クエリ、`#` を付けない。ほかのホストは受け付けない（設定の誤りで別の場所に送らないため）。
- 宛先は 500 個、ファイルは 64 KiB まで。

Secret にして、手元のファイルは消す（中身を表示しない）。

```sh
kubectl -n statecairn create secret generic statecairn-slack --from-file=webhooks.json=<ファイル>
```

## 4. API に渡す

- **EKS**: オーバーレイの `kustomization.yaml` に、部品 `deploy/components/slack` を足して apply し、API を入れ替える（ConfigMap と Secret の名前は変わらないので、apply だけでは読み直さない）。部品は、`STATECAIRN_SLACK_WEBHOOKS_FILE=/etc/statecairn/slack/webhooks.json` を設定し、Secret を API にマウントする。

  ```yaml
  components:
    - <リポジトリ>/deploy/components/slack
  ```

  ```sh
  kubectl apply -k <overlay>
  kubectl -n statecairn rollout restart deploy/statecairn-api
  ```

- **k3s**: Secret を作ってから `deploy/k3s/up.sh` を実行する。`up.sh` は Secret `statecairn-slack` があれば、部品を足したオーバーレイ（`deploy/local/k3s/`。コミットしない）を作って当て、API を入れ替える。

- API の起動のログに `notification destinations` と宛先の名前が出れば、読めている。ファイルに誤りがあると、API は起動しない（ログに `STATECAIRN_SLACK_WEBHOOKS_FILE:` と、どの宛先のどこが誤りかが出る。URL は出ない）。
- 外への通信: API の Pod から `hooks.slack.com` の 443 番に出る。雛形では API の Pod の外向きの通信を絞っていない。絞る場合は、ここへの通信を許す（`hooks.slack.com` の IP アドレスの範囲は、Slack のドキュメント（2026-12-12 に読んだ範囲）に書かれていないので、名前で絞れる仕組みかプロキシが要る。プロキシは環境変数 `HTTPS_PROXY` で使える）。
- ファイルを設定しなくても API は動く。そのあいだ、Run と Workspace の削除の通知は積まれない（後で設定しても、それまでの通知はまとめて送られない）。`test-notification` だけは積まれ、送られずに 24 時間後に `expired` になる。

## 5. 設定

DB に届く端末から管理コマンドで行う（k3s では `deploy/k3s/admin.sh` を前に付ける）。どの変更も監査ログに残る（`notification.subscription_set`、`notification.subscription_removed`、`notification.test_requested`）。

```sh
statecairn-api test-notification -destination team-a        # まず試しの送信。数秒で届く
statecairn-api set-notification -project prj-… -destination team-a            # 既定の 3 つ
statecairn-api set-notification -workspace ws-… -destination platform-alerts -events errored,applied
statecairn-api list-notifications -organization <名前>
statecairn-api remove-notification -project prj-… -destination team-a
```

- Workspace には、その Workspace の設定と、その Project の設定の両方が届く。同じ宛先が両方にあれば、契機を合わせて 1 通にする。
- 同じ対象と宛先に `set-notification` をもう一度実行すると、契機を置き換える。
- Project の `admin` は、UI の Workspace の一覧で Project を選ぶと、その Project の購読の契機を変えられる（宛先と購読の追加・削除は owner のまま。Workspace の購読は UI に出ない）。変更は監査ログ `notification.subscription_set`（`"source": "ui"`、前後の契機）に残る。設定ファイルでその Project の `notifications` を管理しているときは、次の `config-apply` でファイルの内容に戻る（`config-plan` に差分が出る）。
- 管理コマンドは URL のファイルを読めないので、宛先の名前の打ち間違いに気づけない。設定したら `test-notification` を送り、`list-notifications` で結果を見る。

## 6. 届かないとき

`list-notifications` の各宛先の行に、最後に送れた時刻（`last-sent`）、最後に失敗した通知を積んだ時刻（`last-failed-queued`。失敗した時刻ではない。再試行や期限切れでは、何時間も後に失敗している）と理由（`last-error`）、送信待ちの数（`pending`）が出る（30 日より前のものは消える）。API のログにも、宛先の名前と理由が出る。

- 宛先の名前はインスタンス全体で共有する。ほかの Organization の設定が同じ宛先を指していれば、`last-error` と `pending` にはその分も含まれる。
- 再試行の通知は新しい通知より後ろに並ぶので、同じ Run の通知の順が入れ替わることがある。

`last-error` は `http_<状態コード>` に、Slack が返した理由の文字列を続けたもの（空白は `_`）。Slack の答えは理由の文字列で見分ける（理由の一覧と意味は、Slack のドキュメント「Sending messages using incoming webhooks」にある）。statecairn の側の扱いは次のとおり。

| `last-error` に含まれるもの | statecairn の扱いと、見ること |
|---|---|
| `unknown_destination` | 名前がファイルにない。打ち間違い、またはファイルから外した宛先（API のログの `notification destinations` に、読めた名前が出る） |
| `no_service`、`channel_not_found`、`channel_is_archived`、`posting_to_general_channel_denied` | 再試行しない。Slack の側で Webhook とチャンネルの状態を確かめ、必要なら §2 で作り直して §7 |
| `action_prohibited` | 再試行しない（Slack は直さずに再試行しないよう求めている）。Slack の Workspace の管理者に確かめる |
| `invalid_payload` | 再試行しない（同上）。statecairn の不具合なので報告する |
| `http_5…`、`http_429` | 再試行する（429 は Slack が示した時間だけ待ち、回数に数えない） |
| `transport:_…` | API の Pod から Slack に出られない（外向きの通信、DNS、プロキシ）。再試行する |
| `expired` | 24 時間送れなかった（API が止まっていた、Slack に届かなかった、ファイルを設定していない） |

## 7. 宛先を足す・変える・外す

1. 手元でファイルを書き直し、Secret を置き換える（中身を表示しない）。

   ```sh
   kubectl -n statecairn create secret generic statecairn-slack --from-file=webhooks.json=<ファイル> --dry-run=client -o yaml | kubectl apply -f -
   ```

2. API を入れ替える（EKS は `kubectl -n statecairn rollout restart deploy/statecairn-api`、k3s は `deploy/k3s/up.sh`）。
3. 宛先を外すときは、先に `remove-notification` でその宛先の設定を外す（ファイルにない名前への通知は `unknown_destination` で失敗する）。
4. 通知をすべて止めるときは、部品をオーバーレイから外して apply する（k3s は Secret を消して `up.sh`）。

## 8. URL が漏れたとき

1. Slack の App の設定の Incoming Webhooks で、その Webhook を消し、同じチャンネルに新しく作る（§2）。古い URL への投稿はできなくなる。
2. §7 で Secret を新しい URL に置き換え、API を入れ替える。
3. 漏れた URL で投稿されたメッセージがないか、チャンネルを確かめる（statecairn の通知は §1 の形をしている）。

## 9. 導入した後の確認

本物の Slack で、次を確かめる。

| # | 確かめること | 手順 |
|---|---|---|
| N-1 | 試しの送信が届く | §2〜§4 のあと、`test-notification -destination <名前>` |
| N-2 | 承認待ちが届き、リンクが Run の画面を開く | 承認ポリシーのある Workspace の Project に `set-notification`（既定）。CLI で `apply` し、plan の後に届く通知のリンクを開く。リンクの展開（プレビュー）が出ないこと |
| N-3 | 失敗が届く | 失敗する構成（例: 存在しない provider の版）で Run を作る |
| N-4 | 名前の誤りが見える | ファイルにない名前で `test-notification`、`list-notifications` に `unknown_destination` |
| N-5 | Secret を消すと止まる | Secret を消して `up.sh`、API のログに `notifications are not configured` |
