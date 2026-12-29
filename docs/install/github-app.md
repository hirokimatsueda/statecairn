# GitHub App の用意と、本物の GitHub での確認

UI のログインとチームの同期に使う GitHub App を、運用者が用意する手順。あわせて、CI では確かめられない点を、本物の GitHub で確かめる手順を書く。

- 画面の項目名は、GitHub の画面の変更で変わりうる。食い違えば、GitHub のドキュメント「Registering a GitHub App」に従う

## 1. 用意するもの

- **検証用の GitHub Organization**（本番の Organization とは別にする）。メンバーを2人以上にしておく。1人はログインを許す人、もう1人は Organization の外の人として使う（個人のサブアカウントなど）
- **その Organization の中のチーム**を1つ（例: `platform`）。ログインを許す人をメンバーにする

## 2. GitHub App を作る

Organization の設定（Settings → Developer settings → GitHub Apps → New GitHub App）で作る。

| 項目 | 値 |
|---|---|
| GitHub App name | 任意（例: `statecairn-verify`）。他社の商標を含めない |
| Homepage URL | statecairn の公開 URL（例: `https://statecairn.example.com`） |
| Callback URL | `<公開 URL>/app/login/callback`（例: `https://statecairn.example.com/app/login/callback`）。手元で確かめるなら `http://localhost:8080/app/login/callback` も試せる |
| Expire user authorization tokens | 有効のまま（GitHub はこれを強く推奨している） |
| Request user authorization (OAuth) during installation | 無効 |
| Webhook | **Active を外す**（この節の App はサインインとチームの同期だけに使う。PR と push の webhook の設定は [kubernetes.md](kubernetes.md)） |
| Repository permissions | すべて「No access」 |
| Organization permissions | **Members: Read-only** だけ |
| Account permissions | すべて「No access」 |
| Where can this GitHub App be installed? | Only on this account |

作った後に、次の3つを控える。

1. **Client ID**（App ID とは別のもの）
2. **Client secret**（「Generate a new client secret」で作る。一度しか表示されない）
3. **Private key**（「Generate a private key」で `.pem` ファイルをダウンロードする）

Client secret と private key は秘密情報。リポジトリ、チャット、課題管理などに貼らない。手元のファイルとしてだけ扱い、確認が終わったら GitHub 側で削除する。

## 3. App をインストールする

App の設定画面の「Install App」で、検証用の Organization にインストールする。リポジトリの選択は「Only select repositories」で、何も選ばなくてよい（いまはリポジトリの権限を使わない）。

## 4. statecairn を手元で起動する

Postgres を用意し、`statecairn-api migrate`（マイグレーション用のロール）、`statecairn-api bootstrap -organization <名前>`（アプリのロール）、`STATECAIRN_TERRAFORM_VERSIONS=1.17.1 statecairn-api sync-tool-versions`（版の登録用のロール `statecairn_toolsync` のメンバーのユーザー。アプリのロールでは登録できない。terraform の版を署名を検証して登録する）を実行したうえで、次の環境変数で `serve` を起動する。

```sh
STATECAIRN_DATABASE_URL=postgres://...            # アプリのロール
STATECAIRN_PUBLIC_URL=http://localhost:8080        # Callback URL と同じオリジン
STATECAIRN_LISTEN_ADDR=127.0.0.1:8080
STATECAIRN_GITHUB_CLIENT_ID=<Client ID>
STATECAIRN_GITHUB_CLIENT_SECRET_FILE=<Client secret を書いたファイル>
STATECAIRN_GITHUB_PRIVATE_KEY_FILE=<ダウンロードした .pem>
STATECAIRN_GITHUB_ALLOWED_ORGS=<検証用の Organization の login 名>:<その数値 ID>
statecairn-api serve
```

Organization の数値 ID がわからなければ、下の `link-team` を仮の ID（例: `1`）で実行する。ID が違えば `the installation on <login> belongs to account <数値 ID>, not 1` というエラーになり、App のインストール先の数値 ID がわかる。

チームの同期を確かめるため、statecairn のチームを GitHub のチームに対応づけておく。

```sh
STATECAIRN_DATABASE_URL=postgres://...            # アプリのロール
STATECAIRN_GITHUB_CLIENT_ID=<Client ID>
STATECAIRN_GITHUB_PRIVATE_KEY_FILE=<ダウンロードした .pem>
statecairn-api link-team -team <statecairn のチームの ID> -org <login>:<数値 ID> -github-team <slug>
```

## 5. 確かめること

ブラウザで `<公開 URL>/app/login` を開いて操作する。サーバーのログ（JSON）にトークンや秘密が出ていないことも、あわせて確かめる。

| # | 操作 | 期待する結果 |
|---|---|---|
| 1 | 許可する人で「Sign in with GitHub」 | GitHub の認可画面の後、`/app/` に戻り、login 名が表示される |
| 2 | 1 の後、DB の `team_members` と `audit_log` を見る | 対応づけたチームに加わり、`team.add_member` と `session.login` が残る |
| 3 | Organization の外の人でログイン | 「This account cannot sign in.」（403）。`session.login` の `denied` が残る。App が非公開（Only on this account）なら、GitHub の認可画面の時点で止まることがある |
| 4 | 認可画面で「Cancel」を押す | 「Sign-in failed. Please try again.」 |
| 5 | 許可する人をチームから外して、もう一度ログイン | チームから外れ、`team.remove_member` が残る |
| 6 | Organization のメンバーで、対応づけたチームに入っていない人でログイン | ログインでき、チームには加わらない |

### 5.1 運用上の注意

- **本番の App には、本番の Callback URL を1つだけ登録する。** キャンセルなどで GitHub が登録した1つ目の URL に戻すことがあり、複数の環境の URL を登録すると、別の環境に移ってしまう（移った先は `state` の Cookie がないので、ログインの失敗になるだけで、安全上の問題はない）
- **App は非公開（Only on this account）で作る。** Organization の外の人を、GitHub が認可画面で止める。statecairn も Organization のメンバーかを確かめるので、防御は二重になる

## 6. 後片付け

- Client secret と private key を GitHub 側で削除する（App の設定画面）
- 不要なら App をアンインストールし、削除する
- 手元の秘密のファイルを消す

## 7. Project 用の GitHub App（チームに対応づけを任せる場合）

Project ごとに、リポジトリの権限だけを持つ App を割り当てる。上の §2 の App（サインイン、チームの同期、owner の `link-github-repo`）は、そのまま残す。

- **何ができるようになるか**: その Project の admin が、UI で Workspace をリポジトリに対応づけ、GitHub と連携した Workspace を作れる。対応づけられるのは、Project の App がインストールされたリポジトリの**既定のブランチ**だけ。
- **だれが決めるか**:
  - Project と App の割り当ては owner が決める。管理コマンドで行う。
  - App をどのリポジトリに入れるかは、各リポジトリの管理者が決める（§7.3）。
- **何は変わらないか**: 対応づけを外すのは owner だけ（`unlink-github-repo`）。owner が今の App で対応づけた Workspace は、UI では変えられない。非公開のモジュール（`add-module-repo`）は、今の App だけが扱う。

### 7.1 App を作る（Organization の所有者）

Organization の設定（Settings → Developer settings → GitHub Apps → New GitHub App）で、Project の数だけ（同じ範囲を信頼する Project には 1 つで）作る。

| 項目 | 値 |
|---|---|
| GitHub App name | 任意（例: `statecairn-team-a`）。他社の商標を含めない |
| Homepage URL | statecairn の公開 URL |
| Callback URL | 空（この App ではサインインしない） |
| Request user authorization (OAuth) during installation | 無効 |
| Webhook | **Active**。URL は `https://<webhook のホスト>/webhooks/github/apps/<名前>`、Content type は `application/json`、Secret は 16 バイト以上の乱数（例: `openssl rand -hex 32` の出力。端末に残さない） |
| Repository permissions | Contents: Read-only、Pull requests: Read-only、Checks: Read and write（Metadata: Read-only は自動で付く） |
| Organization permissions | **すべて「No access」**（求めると、リポジトリの管理者がインストールできなくなる） |
| Account permissions | すべて「No access」 |
| Subscribe to events | Pull request、Push |
| Where can this GitHub App be installed? | Only on this account |

- `<名前>` は statecairn での App の名前で、`^[a-z0-9][a-z0-9-]{0,31}$`（例: `team-a`）。webhook の URL と、§7.2 のファイルと、`set-project-github-app` で同じ名前を使う。
- 作った後に、Client ID と秘密鍵（`.pem`）を控える。Client secret は要らない。

### 7.2 API に渡す（運用者）

全部の Project 用の App の秘密を、1 つの JSON のファイルにまとめる。

```json
{
  "team-a": {"client_id": "Iv23…", "private_key": "-----BEGIN RSA PRIVATE KEY-----\n…", "webhook_secret": "…"},
  "team-b": {"client_id": "Iv23…", "private_key": "…", "webhook_secret": "…"}
}
```

- ファイルを API に渡す:
  - Secret に入れて API にファイルとしてマウントし、`STATECAIRN_GITHUB_PROJECT_APPS_FILE` でその場所を渡す（EKS は [kubernetes.md](kubernetes.md) §6.1、k3s は [k3s.md](k3s.md) §5.1）。
  - webhook を受ける設定（`STATECAIRN_GITHUB_WEBHOOK_SECRET_FILE`）が要る。
- API が起動しない場合（秘密の中身はエラーにもログにも出ない。App の名前は出る）:
  - 知らないキーがある。
  - `webhook_secret` が 16 バイトより短い。
  - client ID が重複している、またはサインインの App と同じ。
  - 1 MiB か 200 の App を超えている。
- 起動のときに、読み込んだ App の名前がログに出る（`project GitHub Apps`）。DB が名前を挙げているのにファイルにない App は、警告に出る。その App を通した対応づけでは、Run が作られない。
- 入れ替えは Secret を置き換えて API を入れ替える（`kubectl -n statecairn rollout restart deploy/statecairn-api`。起動のときにしか読まない）。

### 7.3 チームへの案内（App のインストール）

- リポジトリの管理者は、自分が管理者のリポジトリに App をインストールできる（App が Organization の権限を求めないため）。既にあるインストールに、自分のリポジトリを足すこともできる。
- Organization の設定でリポジトリの管理者のインストールが禁じられている場合は、GitHub での依頼の流れになり、Organization の所有者が承認する。
- App manager はインストールできない。
- インストールのとき、リポジトリは「Only select repositories」で選ぶ。
- App が届くリポジトリは、Project の admin が UI で対応づけられる。admin 本人が GitHub で読めないリポジトリでも、App が届けば対応づけられる。どのリポジトリに入れるかは、そのつもりで決める。

### 7.4 割り当てと確認（owner）

```sh
statecairn-api set-project-github-app -project prj-… -app team-a     # 割り当て（監査ログ project.github_app_set）
statecairn-api set-project-github-app -project prj-… -none          # 外す（project.github_app_removed）
statecairn-api list-github-apps -organization 名前                  # DB にある割り当て、対応づけの数、インストール
```

- 管理コマンドは API の Secret を読めないので、名前の形だけを確かめる。ファイルにあるかは、API の起動のログで見る。
- その App で対応づけた Workspace がある間は、App の変更や外しを拒否する。先に `unlink-github-repo` で外す。
- Project の admin の操作:
  - Workspace の画面の「Repository」から、対応づけとその変更ができる。
  - Workspace の一覧の画面の「Create a workspace linked to GitHub」から、連携した Workspace を作れる。
  - どちらも監査ログに `workspace.vcs_link`（作成は `workspace.create` も）として残る。`details.app` に App の名前が入る。拒否は `denied` として理由付きで残る。
- 本番の Workspace には、今までどおり承認ポリシーを置く（kubernetes.md §6.1）。Project の admin が対応づけを決められるようになるので、apply の歯止めは承認ポリシー、既定のブランチの保護、監査ログ、通知になる。

