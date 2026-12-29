# 新しいチーム（Project）を迎える

チームごとに Project を 1 つ作る場合の、迎えるときとやめるときの順番。EKS と k3s に共通。どれも DB に届く端末で、owner が行う（k3s では `deploy/k3s/admin.sh` を前に付ける）。

## 1. 迎える

1. **Project を作る**: owner のトークンで、`cloud` ブロックの `project` に新しい名前を書いて `terraform init` する（Project がなければ CLI が作る。`name` に書いた Workspace も作られる。Project を作れるのは owner だけ。[roles.md](../use/roles.md) §1）。ID（`prj-…`）は、owner のトークンで API の Project の一覧（`GET /api/v2/organizations/<名前>/projects`）を読んで確かめる。
2. **チームと役割**: `create-team`、`link-team`（GitHub のチームと対応づけ）、`set-project-role`（[organization.md](organization.md) §2）。設定ファイルで管理しているなら、ファイルの `roles` に書いて `config-apply`（[config-as-code.md](config-as-code.md)）。
3. **ランナーの ServiceAccount と IAM ロール**: [runner-credentials.md](runner-credentials.md) §1（k3s では `runner-setup`。[k3s.md](../install/k3s.md) §5）。作るまで、その Project の Run は失敗する。
4. **通知**（Slack を使う場合）:
   - チームの宛先がまだなければ、宛先のファイルに足して Secret を置き換え、API を入れ替える（[notifications.md](../install/notifications.md) §7）。宛先の URL は秘密なので、ここは owner の作業。
   - Project に購読を置く: `statecairn-api set-notification -project prj-… -destination 宛先`（または設定ファイルの `notifications`）。`test-notification` で届くことを確かめる。
   - Project に置いた購読は、後から作った Workspace にも届く。Workspace を足すたびの作業は要らない。
5. **承認ポリシー**（本番の Workspace がある場合）: `set-approval-policy -project prj-…`（[organization.md](organization.md) §3）。承認者のチームを、PR を書く人や CI 用のチームと分ける。
6. **GitHub と連携する場合**:
   - Project 用の GitHub App を割り当てる（[github-app.md](../install/github-app.md) §7）。その後は、Project の admin が UI で Workspace を作り、対応づける。
   - 割り当てない場合、owner が `link-github-repo` で対応づける（[kubernetes.md](../install/kubernetes.md) §6.1）。
7. チームに伝えること:
   - はじめての手順（[getting-started.md](../use/getting-started.md)）
   - 役割と `terraform init`（[roles.md](../use/roles.md)）
   - 変更の依頼の流れ（[config-as-code.md](config-as-code.md) §4）
   - 変数を手元から反映する方法（[config-as-code.md](config-as-code.md) §3.4）

## 2. やめる

1. Project の Workspace をすべて消す（State の後始末を含む。消すのは Workspace の admin）。
2. DB に届く端末で、`statecairn-api delete-project -project prj-… -dry-run` を実行し、一緒に消えるもの（役割、承認ポリシー、Google Cloud の認証の設定、通知の購読、GitHub App の割り当て）の件数を見る。
3. `-dry-run` を外して消す。監査ログに `project.delete`（名前と件数）が残る。
   - Workspace が残っている Project と、Organization の既定の Project は消せない。
4. 出力の案内に従う:
   - ランナーの ServiceAccount（`sc-p-…-plan`・`-apply`）と IAM ロールを IaC から外す。`runner-service-accounts -organization` の出力からも消える。
   - 設定ファイルにその Project があれば、ファイルから外す。
5. チームを使わなくなったら `delete-team` で消す。宛先の Secret からも、そのチームの宛先を外す（[notifications.md](../install/notifications.md) §7）。
