# apply と承認

CLI からリモートで apply する流れと、承認が必要な Workspace での進め方。GitHub のリポジトリに対応づけた Workspace では、CLI から apply できない（[pull-requests.md](pull-requests.md)）。

## 1. 承認ポリシーがない Workspace

`write` 以上の役割で実行する。

```sh
terraform apply
```

1. リモートで plan が動き、変更の内容が表示される。変更がなければ、ここで終わる。
2. 「Do you want to perform these actions?」に `yes` と答えると apply が始まる。`no` と答えると、Run は破棄される。

- `write` 以上の人は、UI の Run の画面の「Confirm and apply」と「Discard」でも、確定と破棄ができる。
- Run の画面に、plan と apply のログが出る。apply が始まると plan のログは閉じるので、見出しを押して開く。Run が進むと画面が自動で更新され、plan が終わると確定のボタンが、確定すると apply のログが、同じ画面に出る。確定や承認を待っている間は自動で更新しない。
- `-input=false` だけを付けた apply は、plan の後、何も聞かずに終わる。Run は確定を待ったまま残り、**Workspace を占有し続ける**。UI で確定するか破棄する。

## 2. 承認が必要な Workspace

承認ポリシーがあるかどうかは、UI の Workspace の「Overview」の「Approval policy」で分かる。必要な承認の数と、承認するチームもここに出る。

`terraform apply` は plan の後、確認を聞かずに終わり、ログの最後に次の案内が出る。

```
statecairn: this run needs 1 approval before it is applied.
statecairn: approvers approve it on the run's page in the statecairn UI; the apply then starts by itself.
```

1. 表示された Run の URL を、承認するチームの人に伝える（Slack への通知を設定していれば、`needs_attention` の通知が届く）。
2. 必要な数の承認が集まると、**apply は自動で始まる**。もう一度 `terraform apply` を実行する必要はない。
3. 結果は Run の画面で見る。

- 承認を待つ Run は Workspace を占有する。後から作った apply の Run は、その後ろで待つ。
- 既定では、Run を作った本人は承認できない。ポリシーが自己承認を許していて、必要な承認が本人の 1 つで足りる場合は、CLI が確認を聞き、`yes` が承認になる。
- `-auto-approve` は、ポリシーが許していなければ、Run を作る前に拒否される（`-auto-approve cannot be used`）。

## 3. 承認する人の手順

承認は UI だけでできる。API のトークンでは、他人の Run を承認できない。

1. Run の画面を開き、同じ画面の「plan log」で変更の内容を見る。Workspace の一覧の「Latest run」の状態の札や、「Overview」の上の案内からも開ける。
2. **構成そのものもレビューする。** plan の出力は構成のコードが作るので、悪意のある構成は、実際の変更と違う出力を見せられる。画面の SHA-256 は、適用される構成のアーカイブのもの。
3. 「Next steps」の「Approve」か「Reject (discards the run)」を押す。コメントを付けられる。

- 1 人でも「Reject」を押すと、Run は破棄される。
- 決めた後に、自分の判断を変えることはできない。
- ボタンが出ないときは、理由が同じ場所に出る（承認するチームの一員でない、自分が作った Run である、など）。

## 4. 保存した plan を適用する

```sh
terraform plan -out=tfplan
terraform apply tfplan
```

- `apply tfplan` は、確認を聞かずに適用する。適用できるのは 1 回だけ。
- 承認が必要な Workspace では、先に Run の画面で承認を受ける。承認の前に実行すると、「Saved plan cannot be applied」で止まる。承認が集まっても自動では始まらないので、もう一度 `terraform apply tfplan` を実行する。
- plan の後に別の Run が State を変えていると、「The workspace's state changed after this run's plan was made」で失敗する。plan からやり直す。

## 5. 途中で止める

- 実行中に Ctrl-C を押すと、Run がキャンセルされる。確認を聞かれたら `yes` と答える。
- apply を途中で止めても、それまでに作ったリソースは残る。`terraform plan` で差分を確かめてから、続きを決める。
- 確定や承認を待っている Run は、UI の「Discard」で破棄できる（`write` 以上）。

## 6. 順番を待つ

apply する Run は、Workspace ごとに 1 つずつ動く。前の Run があると「Waiting for 1 run(s) to finish before being queued...」と出て、終わるまで待つ。前の Run が確定や承認を待っているなら、それを片づけるまで進まない。`terraform plan` の Run は Workspace を占有しない。
