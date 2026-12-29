# ドキュメントの索引

statecairn の文書を、読む人とやりたいことから引くための入口です。文書は日本語で書いています（リポジトリの最上位の README だけ英語もあります）。どれも今のコードに合わせて更新しています。

| あなたは | 見る場所 |
|---|---|
| チームで Terraform を使う | [使う（use/）](#使うuse) |
| チーム、役割、Workspace の設定を管理する | [管理する（admin/）](#管理するadmin) |
| statecairn をこれから構築する | [構築する（install/）](#構築するinstall) |
| 動いている statecairn の面倒を見る | [運用する（operate/）](#運用するoperate) |
| 導入してよいかを判断する | [判断の材料（about/）](#判断の材料about) |
| statecairn の開発やリリースをする | [開発する（contributing/）](#開発するcontributing) |

## 使う（use/）

はじめてなら [use/getting-started.md](use/getting-started.md) から読みます。

| やりたいこと | 文書 |
|---|---|
| 手元の Terraform をつなぎ、最初の plan を動かす | [use/getting-started.md](use/getting-started.md) |
| 変更を適用する、承認を受ける、承認する | [use/apply.md](use/apply.md) |
| PR で plan し、merge で apply する | [use/pull-requests.md](use/pull-requests.md) |
| Run に変数や秘密の値を渡す | [use/variables.md](use/variables.md) |
| エラーの原因と対処を調べる | [use/troubleshooting.md](use/troubleshooting.md) |
| 役割ごとにできることを知る | [use/roles.md](use/roles.md) |
| タグで Workspace を選ぶ | [use/workspace-tags.md](use/workspace-tags.md) |

## 管理する（admin/）

| やりたいこと | 文書 |
|---|---|
| 最初の Organization を作る | [admin/organization.md](admin/organization.md) §1 |
| 新しいチーム（Project）を迎える | [admin/onboarding.md](admin/onboarding.md) |
| チームを作り、役割を与える、CI 用のトークンを発行する | [admin/organization.md](admin/organization.md) §2 |
| apply に承認を必須にする | [admin/organization.md](admin/organization.md) §3 |
| Run の同時実行数を変える | [admin/organization.md](admin/organization.md) §4 |
| 依存ロックファイルの必須を Workspace ごとに外す | [admin/organization.md](admin/organization.md) §5 |
| State を過去の版に戻す | [admin/organization.md](admin/organization.md) §6 |
| 設定、役割、変数を、リポジトリのファイルで管理する | [admin/config-as-code.md](admin/config-as-code.md) |
| Run に AWS の権限を与える（IAM ロールの対応づけ） | [admin/runner-credentials.md](admin/runner-credentials.md) §1 |
| Run に Google Cloud の権限を与える | [admin/runner-credentials.md](admin/runner-credentials.md) §2 |
| リポジトリの対応づけを、Project の管理者に任せる | [install/github-app.md](install/github-app.md) §7 |

## 構築する（install/）

EKS が主な対象です。k3s は、1 ノードで動かす小さな構成です。k3s の文書は EKS との違いだけを書いているので、両方を読みます。

| やりたいこと | 文書 |
|---|---|
| EKS に置く | [install/kubernetes.md](install/kubernetes.md) |
| k3s に置く | [install/k3s.md](install/k3s.md) |
| GitHub でのサインインと、PR での plan を使えるようにする | [install/github-app.md](install/github-app.md) |
| Slack に通知する | [install/notifications.md](install/notifications.md) |

## 運用する（operate/）

| やりたいこと | 文書 |
|---|---|
| k3s の日々の運用 | [install/k3s.md](install/k3s.md) §6 |
| DB のバックアップを確かめる、DB を戻す | [operate/db-restore.md](operate/db-restore.md) |
| トークンや鍵が漏れた、侵害の疑いがある | [operate/incident-response.md](operate/incident-response.md) |
| Slack の通知が届かない | [install/notifications.md](install/notifications.md) §6 |

## 調べる（reference/）

| 文書 | 内容 |
|---|---|
| [reference/configuration.md](reference/configuration.md) | 環境変数の一覧（コードとのずれはテストで検査） |
| [admin/config-as-code.md](admin/config-as-code.md) §1.1 | 設定ファイルのキーの一覧 |
| [reference/compat-matrix.md](reference/compat-matrix.md) | 互換の対象の版と、実装したエンドポイントの根拠 |

## 判断の材料（about/）

| 文書 | 内容 |
|---|---|
| [about/threat-model.md](about/threat-model.md) | 脅威モデルと、受け入れたリスク（RR-番号） |
| [about/dependencies.md](about/dependencies.md) | 外部依存の一覧と承認の記録 |
| [about/terraform-license.md](about/terraform-license.md) | Terraform のライセンス（BUSL-1.1）の影響 |
| [about/image-licenses.md](about/image-licenses.md) | コンテナイメージを配布しない決定と、イメージの中身のライセンス |

## 開発する（contributing/）

| やりたいこと | 文書 |
|---|---|
| リリースする | [contributing/release.md](contributing/release.md) |
| 実際の KMS と S3 で結合テストをする | [contributing/aws-integration-test.md](contributing/aws-integration-test.md) |
| kind や EKS の検証環境で確かめる | [deploy/verify/kind/README.md](../deploy/verify/kind/README.md)、[deploy/verify/eks/README.md](../deploy/verify/eks/README.md) |

## 文書の中の印

**[事実]** は公開情報や実機で確かめたこと、**[設計]** は決めたこと、**[要確認]** はまだ確かめていないことです。
