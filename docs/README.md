# ドキュメントの索引

statecairn の運用者と利用者向けの文書の一覧です。文書は日本語で書いています（リポジトリの最上位の README だけ英語もあります）。どれも今のコードに合わせて更新しています。

## 運用（operations/）

| 文書 | 内容 |
|---|---|
| [operations/kubernetes.md](operations/kubernetes.md) | EKS へのデプロイの手順 |
| [operations/k3s.md](operations/k3s.md) | 1 ノードの k3s で動かす手順 |
| [operations/configuration.md](operations/configuration.md) | 環境変数の一覧（コードとのずれはテストで検査） |
| [operations/github-app.md](operations/github-app.md) | GitHub App の用意と、本物の GitHub での確認 |
| [operations/roles.md](operations/roles.md) | 利用者向け: 役割と `terraform init` |
| [operations/config-as-code.md](operations/config-as-code.md) | 設定ファイルで変数・Workspace の設定・権限を管理する |
| [operations/workspace-tags.md](operations/workspace-tags.md) | Workspace のタグ |
| [operations/notifications.md](operations/notifications.md) | Slack への通知 |
| [operations/db-restore.md](operations/db-restore.md) | DB のバックアップと戻し方 |
| [operations/incident-response.md](operations/incident-response.md) | インシデントの対応（ランブック） |
| [operations/release.md](operations/release.md) | リリースの手順 |
| [operations/aws-integration-test.md](operations/aws-integration-test.md) | AWS の結合テスト（KMS と S3）の実行手順 |

## 参照

| 文書 | 内容 |
|---|---|
| [compat-matrix.md](compat-matrix.md) | 互換の対象の版と、実装したエンドポイントの根拠 |
| [dependencies.md](dependencies.md) | 外部依存の一覧と承認の記録 |
| [security/threat-model.md](security/threat-model.md) | 脅威モデルと、受け入れたリスク（RR-番号） |
| [legal/terraform-license.md](legal/terraform-license.md) | Terraform のライセンス（BUSL-1.1）の影響 |
| [legal/image-licenses.md](legal/image-licenses.md) | コンテナイメージを配布しない決定と、イメージの中身のライセンス |

文書の中の **[事実]** は公開情報や実機で確かめたこと、**[設計]** は決めたこと、**[要確認]** はまだ確かめていないことです。
