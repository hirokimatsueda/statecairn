# 脅威モデル

- 対象: statecairn の API、ランナー、GitHub との連携、それらが使う AWS と Kubernetes の資源
- 手法: STRIDE（なりすまし・改ざん・否認・情報漏えい・サービス拒否・権限昇格）。分類の定義は Microsoft のドキュメントに従う（§10 出典）

凡例: **[事実]**（出典あり）/ **[設計]** / **[要判断]** / **[要確認]**（検証環境か互換テストで確かめる）/ **[残余]**（受け入れる前提の残余リスク）。W-3 や X-1 のような番号は、[compat-matrix.md](../reference/compat-matrix.md) の API の番号。

---

## 1. 守る資産

| ID | 資産 | 置き場所 | 漏えい・改ざんの影響 |
|---|---|---|---|
| A1 | **State**（State 本体、JSON 版、出力値、プランファイル、プランの JSON） | S3（暗号文）＋ DB（ラップしたデータキー） | sensitive な値（パスワード、鍵など）が平文で含まれる（**[事実]** 観測）。改ざんされると、次の apply で意図しないリソースの削除や作り直しが起きる |
| A2 | **変数**（Workspace の変数、Run の変数） | DB（暗号文）。設定ファイルで管理する場合、sensitive な値の元は CI のシークレット | 外部サービスの認証情報などが含まれる |
| A3 | **AWS の権限**（ランナーの plan / apply 用 IAM ロール、API Pod のロール） | IAM。Pod Identity で一時的な認証情報として渡る | apply 用ロールは、各チームの本番環境を変更できる。API Pod のロールは、すべての State と変数を復号できる |
| A4 | **GitHub App の秘密鍵**、webhook のシークレット | API の Namespace の Kubernetes Secret | 秘密鍵があれば、インストール先の全リポジトリの内容を読み、check run を偽装できる。シークレットがあれば webhook を偽装できる |
| A5 | statecairn のトークン（API トークン、セッション、一時 URL、ランナーのトークン） | DB には SHA-256 だけ。平文は利用者の手元、CLI の設定、Pod の中 | 持ち主の権限で操作される |
| A6 | 監査ログ | DB（追記のみ） | 改ざんされると、事後の調査ができない |
| A7 | 構成ファイル（configuration version） | S3（暗号文） | インフラの構成が漏れる。改ざんされると、意図しないコードが実行される |
| A8 | Slack の Incoming Webhook の URL（通知の宛先） | API の Namespace の Kubernetes Secret（`statecairn-slack`）。API にファイルとしてマウントする | URL があれば、だれでもそのチャンネルに投稿でき、statecairn の通知を装える。漏れたら Webhook を作り直す（install/notifications.md §8） |
| A9 | **Project 用の GitHub App の秘密鍵と webhook のシークレット** | API の Namespace の Kubernetes Secret（1 つの JSON のファイル）。API にファイルとしてマウントする。DB には App の名前だけ | 秘密鍵があれば、その App のインストール先のリポジトリを読み、check run を偽装できる。シークレットがあれば、その App で対応づけた Workspace への webhook を偽装できる（ほかの App の範囲には効かない） |

## 2. 主体と信頼の前提

| 主体 | 信頼の程度 | 根拠 |
|---|---|---|
| 運用者（クラスタ管理者、AWS 管理者） | 信頼する | IaC で ServiceAccount、IAM ロール、Pod Identity の対応づけを作る。statecairn の外側の管理者で、防御の対象外 |
| Organization の所有者チーム | 信頼する | statecairn の全権限を持つ |
| 各チームの利用者（write 以上） | **自チームの範囲でだけ**信頼する | 自チームの Workspace では、任意の Terraform コードを apply 用ロールで実行できる。**他チームの資産への到達は防ぐ** |
| plan の役割を持つ利用者、PR の作成者 | 限定的に信頼する | 任意のコードを plan 用ロールで実行できる（§5 と T1） |
| GitHub リポジトリの書き込み権限を持つ人 | statecairn の権限とは別。**信頼しない前提**で設計する | GitHub 側の権限は statecairn が管理していないため（T2） |
| 第三者（インターネット） | 信頼しない | ALB 経由で CLI 用 API と webhook に到達できる |
| Terraform のプロバイダ、モジュール、terraform 本体 | 検証できる範囲で信頼する | terraform 本体は SHA-256 で照合する。プロバイダはロックファイルで照合できる（§6.3） |
| GitHub、AWS（KMS、STS、EKS） | 信頼する | 基盤として前提にする |

## 3. 信頼境界とデータの流れ

```
 [インターネット]
   CLI ──TLS(Bearer)──┐            GitHub ──TLS(HMAC 署名)──┐
   ブラウザ ─TLS(Cookie)┤                                   │
                     ▼                                     ▼
 ════════════ 境界 B1: ALB（公開する経路は /api/v2、/app、/webhooks/github、/webhooks/github/apps/<名前> だけ）
                     │
 namespace: statecairn ─────────────────────────────────────────
   API Pod ×2 ──── Postgres（RDS）           境界 B2: DB（暗号文と SHA-256 のみ）
     │  │ └──── KMS / S3（API 用ロール）       境界 B3: AWS（鍵は DB と別管理）
     │  └─ Kubernetes API（Job の作成・TokenReview）境界 B4: kube-apiserver
     │
 ════════════ 境界 B5: Namespace とノードの分離（NetworkPolicy、専用ノード）
     ▲ 内部 TLS（/internal/runner/v1）
 namespace: statecairn-runners
   ランナー Pod（Run とフェーズごと）── 任意の Terraform コード（子プロセス）
     │                 └─ 境界 B6: プロセスと Pod の分離（非 root、seccomp、読み取り専用 FS）
     ├─ Pod Identity エージェント（169.254.170.23）→ plan / apply 用ロール
     └─ インターネットの 443（プロバイダ、モジュール、terraform 本体、AWS API）
```

## 4. STRIDE による脅威の列挙

列の意味: **対策**は設計に含めたもの（参照先）。**残**は残るリスク（§7 の番号）。

### 4.1 なりすまし（Spoofing）

| ID | 脅威 | 対策 | 残 |
|---|---|---|---|
| S1 | 盗んだ API トークンで CLI 用 API を使う | 有効期限が必須（30日、最長90日。A4）。失効できる。DB には SHA-256 だけ。`sc1_` 接頭辞でシークレットスキャンにかかる。Bearer ヘッダだけを受け付ける | 期限内の悪用（RR-6） |
| S2 | 別人の GitHub アカウントで UI にログインする | GitHub の OAuth（PKCE S256、`state` 照合）。数値 ID で照合する。許可した Organization の外は拒否する | GitHub アカウント自体の乗っ取りは GitHub 側の 2FA に依存する |
| S3 | webhook を偽装して Run を起こす | `X-Hub-Signature-256` を生の本文で検証し、`hmac.Equal` で比較する。配信 ID で重複を除く。シークレットが漏れた場合に備え、PR とブランチの先頭を GitHub API で再確認する（T7 決定） | — |
| S4 | ランナーになりすまして他の Run の変数や State を取る | projected ServiceAccount トークン（audience 固定）を TokenReview で検証し、Pod の名前と UID から Run とフェーズを特定する。Pod が終わるとトークンは使えない | — |
| S5 | ランナーに偽の API を見せて、変数や State を盗む、偽の構成を渡す | ランナーは内部 TLS で、固定した CA の証明書だけを信頼する（§6.5）。NetworkPolicy で宛先を絞る | — |
| S6 | 改ざんした terraform 本体を配る（ミラーの侵害など） | 登録時に OpenPGP 署名を検証し、ランナーは SHA-256 を照合する | 登録時点での HashiCorp 側の侵害（RR-8） |
| S7 | 改ざんしたプロバイダやモジュールを配る | プロバイダはロックファイル（`.terraform.lock.hcl`）のチェックサムで照合される（§6.3）。ロックファイルは既定で必須で、ランナーは `init -lockfile=readonly` を実行する（ないか不足していれば失敗する。外せるのは管理コマンドだけ）。モジュールには同等の仕組みがない | RR-8 |
| S8 | 一時 URL（アップロード、ログ読み取り）を推測する | 32 バイトの乱数。短い有効期限。アップロード用は1回限り。State のダウンロードは Bearer も要求する | 漏えいした URL の期限内の利用 |
| S9 | 承認者になりすます、自分の変更を自分で承認する | 承認は認証済みの利用者だけ。`allow_self_approval=false` なら Run の作成者と push した人（`sender`）は承認できない。UI から始めた Run では、始めた人と元の push をした人の両方 | 複数アカウントを持つ人（GitHub と statecairn の両方での管理に依存） |

### 4.2 改ざん（Tampering）

| ID | 脅威 | 対策 | 残 |
|---|---|---|---|
| T-1 | **plan の Job から State を書き換える**（PR の plan で動いた任意のコードが、Pod 内のランナーのトークンを読んで `POST /state` を呼ぶ） | **[設計・本書で追加]** ランナー API は、フェーズごとに受け付ける操作を限定する。`/state` は apply フェーズだけ、`/plan-file` と `/plan-json` は plan フェーズだけ。speculative な Run の plan では、成果物も保存しない | — |
| T-2 | State の巻き戻し、serial の偽装 | serial の単調増加をサーバーで強制する。巻き戻しは監査ログ付きの管理操作だけ。apply の前に、plan のときの serial と一致するかを確認する | write 以上の利用者による正当な `state push`（監査ログで追跡） |
| T-3 | S3 上の暗号文をすり替える（別の Workspace の State を差し込む） | 暗号化コンテキストと GCM の AAD に Organization、Workspace、オブジェクトの ID を入れる。すり替えると復号に失敗する | — |
| T-4 | 構成のアーカイブで、展開先の外にファイルを書く（Zip / tar スリップ） | `..`、絶対パス、外部を指すリンク、デバイスファイルを拒否する。サイズとファイル数に上限を設ける。`working_directory` は `/` 始まりと `..` を禁止する | — |
| T-5 | 変数の値で tfvars に別の代入を差し込む | `hcl=false` はエスケープし、`hcl=true` と Run の変数は「1つの式であること」を検査する（**[要確認]**） | 検査の網羅性（互換テストで詰める） |
| T-6 | `env` 変数でランナーや terraform の動作を変える（`TF_CLI_CONFIG_FILE` で別のレジストリを向かせる、`AWS_*` で静的キーを使う、`TF_LOG` で詳細ログに秘密を出す など） | **[設計]** 禁止リストをサーバー側で強制する（§6.4）。ランナーは子プロセスの環境変数を空から組み立てる | 構成を書ける人に対しては境界にならない（構成のコードで同じことができる）。目的は静的キーの禁止と、誤設定の防止 |
| T-7 | webhook の本文を改ざんして、フォークの判定を逃れる、別の SHA を apply させる | 署名の検証。PR とブランチの先頭を GitHub API で再確認する（T7 決定） | — |
| T-8 | 監査ログを消す、書き換える | アプリケーションの DB ロールは `INSERT` と `SELECT` だけ。S3 Object Lock へ定期的に書き出す（T5 決定） | 書き出し前の改ざん（RR-9） |
| T-9 | 管理者でない人が、他チームの IAM ロールに対応する ServiceAccount を自分の Workspace に設定する | `runner_role_ref` を設定できるのは Organization の所有者だけ（T6 決定）。API は Job を作るときに、Run の Workspace と ServiceAccount の対応を再検査する | — |
| T-10 | 同じアカウントで KMS の鍵を作れて S3 か DB に書き込める主体が、自分の鍵で作った偽のエンベロープ（State、変数）を置く。別名を自分の鍵に向け直して、以後の暗号化を自分の鍵で行わせる | エンベロープの鍵は、設定した鍵と同じアカウントと Region に限る。API のロールに、statecairn の鍵（current と old の世代）以外での暗号と復号を拒否する IAM の Deny を置く。鍵ポリシーの許可より拒否が勝つ。別名を向け直されても `GenerateDataKey` が拒否され、保存が失敗する | API のロールの IAM ポリシーを書き換えられる主体には効かない。IAM を自前で書く運用者は、同じ拒否を書く必要がある。実機での確認は演習で行う（**[要確認]**） |

### 4.3 否認（Repudiation）

| ID | 脅威 | 対策 | 残 |
|---|---|---|---|
| R-1 | apply や承認を「やっていない」と主張する | すべての操作を `audit_log` に記録する（主体、対象、結果、リクエスト ID、送信元 IP）。拒否された操作も記録する | 書き出し前の監査ログの改ざん（RR-9） |
| R-2 | GitHub 由来の Run の責任者が不明になる | 主体は `system` だが、`sender`（GitHub の数値 ID と login）、PR 番号、SHA、強制 push かどうかを記録する | — |
| R-3 | sensitive な値を取得したことを否認する | State 本体、sensitive な出力、`json-output` の取得は、すべて監査ログに記録する（A5） | ランナー経由の間接的な取得（§5、T1）は記録できない |
| R-4 | ランナーが送ったログや結果の出どころが不明になる | ランナー API の呼び出しを、Pod の名前・UID とともに監査ログに記録する | — |

### 4.4 情報漏えい（Information disclosure）

| ID | 脅威 | 対策 | 残 |
|---|---|---|---|
| I-1 | DB の内容（バックアップ、スナップショット）が漏れる | 秘密情報は暗号文、トークンは SHA-256 だけ。鍵は KMS にあり、DB と別に管理する | メタデータ（Workspace 名、リソースのアドレス、監査ログ）は平文 |
| I-2 | 任意のコードが、受け取った State や変数を外部に送る | 送れるのは、その Run が受け取ったもの（自分の Workspace の分）だけ。NetworkPolicy でクラスタ内とプライベートアドレスへの通信は遮断する | **443 番と DNS での持ち出しは防げない**（RR-1） |
| I-3 | plan の役割の利用者が、構成を工夫して sensitive な値を読む | 読めるのは自分の Workspace の値だけ。plan の役割は秘密を見せてよい人に限って与える（T1 決定） | RR-2 |
| I-4 | ログに秘密が出る | statecairn のログには、トークン、変数の値、State の内容を出さない。`Authorization` は常に伏せる。Terraform の出力は、Terraform 自身の伏せ字に頼る。`TF_LOG` は `env` 変数で設定できないようにする（§6.4） | sensitive と指定されていない値は Run のログに出る（ログの閲覧は認可で制限する） |
| I-5 | check run から、リポジトリを読める人に plan の内容が漏れる | 件数とリソースのアドレスだけを載せる。本文と属性値は載せない | リソースのアドレス自体が機微な場合 |
| I-6 | 一時 URL がアクセスログに残り、読める人に使われる | **[設計]** statecairn のリクエストログでは、一時 URL のトークン部分を伏せる。**[事実]** ALB のアクセスログは要求の URL を記録する（§9 出典）。**[設計]** ALB のアクセスログを有効にする場合は、保存先のバケットへのアクセスを運用者に限る。アップロード用は1回限りで、ログ読み取り用も有効期限を短くする | 期限内に、ALB のログを読める人が使う |
| I-7 | Workspace や Run の存在を、権限のない人が推測する | 権限がない場合も 404 を返す。ID は推測できない乱数 | — |
| I-8 | API Pod のメモリから、平文のデータキーや変数が漏れる | データキーは1オブジェクトに1回だけ使い、使った後にゼロで埋める（努力目標）。API Pod は専用ノードに置く（§6.1） | ノードの侵害（RR-4） |
| I-9 | UI での XSS により、セッションや画面上の情報を盗まれる | **[設計]** `html/template` による自動エスケープ。CSP（`default-src 'none'`、スクリプトを許さない、`frame-ancestors 'none'`。例外としてログを表示する Run の画面だけ、埋め込みの JS ファイル1つを `script-src 'self'` で許し、ログは `textContent` で入れる）。セッション Cookie は HttpOnly | — |
| I-10 | ランナーのノードから IMDS を経由して、ノードのロールの認証情報を取る | NetworkPolicy で `169.254.169.254` を拒否する。**[事実]** IMDSv2 を必須にし hop limit を 1 にすると、ホストネットワークでない Pod からは IMDS のトークンを取れない（EKS ベストプラクティス）。**[設計]** ランナーのノードでは、この設定を必須とする | — |

### 4.5 サービス拒否（Denial of service）

| ID | 脅威 | 対策 | 残 |
|---|---|---|---|
| D-1 | Run を大量に積んで、ほかのチームの Run を待たせる | **[実装]** 同時に動かすフェーズの数の上限を、全体と Project ごと（既定 3）に設ける。Run と構成バージョンの作成を、利用者・チームごとに 1 分あたりの件数で制限する（4-7b。トークンを増やしても回避できない。UI から始める Run も同じ上限で数え、同じ構成と種類の終わっていない Run があれば拒否する）。ドリフトの確認の Run（主体 `system`）は利用者ごとの上限に入らない代わりに、設定を owner の管理コマンドに限り、間隔を 1 時間以上、1 回の作成を 10 個までとし、plan だけの Run の同時実行数の枠で動かす | 上限内での独占（運用で調整）。Project を複数持つチームは、その数だけ枠を使える。Workspace の待ち行列の長さには上限がない |
| D-2 | 巨大なアーカイブ、ログ、State で、ストレージやメモリを使い切る | アップロードの上限（`http.MaxBytesReader`）。展開後のサイズとファイル数の上限。ログは 50 MiB で切る。webhook は 25 MiB | — |
| D-3 | ランナーが CPU、メモリ、ディスク、時間を使い切る | requests / limits、`ephemeral-storage`、`emptyDir.sizeLimit`、`activeDeadlineSeconds` | ノードを共有するほかの Run への影響（一部） |
| D-4 | webhook の大量送信 | 署名の検証は本文の読み込み直後に行い、未検証の要求では DB に書かない。重複は配信 ID で除く | 正しい署名を持つ大量送信（GitHub 側の問題） |
| D-5 | ロックを取ったまま放置する | ロックの持ち主と時刻を表示する。強制アンロックは admin が行う。Run のハートビートが途絶えたら `errored` にする | — |
| D-6 | 外部への依存（releases.hashicorp.com、GitHub、レジストリ）が止まる | terraform 本体はミラーを推奨する。プロバイダのミラーは運用上の選択肢 | 外部の障害で Run が失敗する |

### 4.6 権限昇格（Elevation of privilege）

| ID | 脅威 | 対策 | 残 |
|---|---|---|---|
| E-1 | **ランナー Pod から脱出し、同じノードのほかのランナー Pod の認証情報を取る** | 非 root、`capabilities: drop ALL`、seccomp、読み取り専用 root FS、PSA restricted、ValidatingAdmissionPolicy。ランナー専用ノード。plan 用と apply 用でノードを分ける（T3 決定） | カーネルやコンテナランタイムの脆弱性（RR-4） |
| E-2 | API Pod の侵害から、任意の ServiceAccount（任意のチームの IAM ロール）で Job を作る | ValidatingAdmissionPolicy でイメージ、securityContext、ServiceAccount 名の形を制限する。API の RBAC はランナーの Namespace の Job に限る | **任意の `sc-` の ServiceAccount を指定できる**（RR-3） |
| E-3 | API Pod の侵害から、全 State と変数を復号する | API のロールは KMS と S3 の最小権限だけ。暗号化コンテキストの条件で鍵ポリシーを絞る（**[要確認]** 条件キー）。CloudTrail で `Decrypt` を監視する | **API の侵害は全 State の漏えいに直結する**（RR-5） |
| E-4 | plan の役割で、apply 相当の変更をする | plan はロールを分け、読み取りだけ（A2）。plan の Job は `/state` を呼べない（T-1）。speculative な Run は apply できない | プロバイダが plan で書き込み系 API を呼ぶ場合に例外を許すと、その範囲で変更できる |
| E-5 | GitHub の書き込み権限だけを持つ人が、追跡ブランチへの push で apply する | push した人が statecairn で write 以上を持つ場合だけ自動 apply に進む（T2 決定）。承認ポリシー | GitHub と statecairn の両方で write を持つ人（正当な利用者）
| E-6 | 外部の利用者が GitHub のフォークから PR を出して、コードを実行させる | フォークからの PR は plan しない。PR の作成者が statecairn の利用者で、plan 以上の役割を持つ場合だけ実行する | — |
| E-7 | maintain の利用者が Workspace を作り、他チームの ServiceAccount を設定する | `runner_role_ref` は所有者だけが設定できる（T6 決定） | — |
| E-8 | 盗んだ GitHub App の秘密鍵で、インストール先のリポジトリを読む、check run を偽装して merge を誘導する | App の権限は最小（Contents read、Checks write など）。インストールは対象リポジトリだけに限ることを推奨する。秘密鍵は Kubernetes Secret をファイルとしてマウントする（T4 決定） | 秘密鍵が漏れた場合（RR-7） |
| E-9 | ランナーの AWS 認証情報を持ち出し、Run の後もクラスタの外から使う | **[設計・推奨]** ランナー用ロールの権限ポリシーに、`aws:SourceIp`（NAT ゲートウェイの EIP）または `aws:SourceVpc` 系の条件で、クラスタの外からの利用を拒否する Deny を付ける（§6.2） | 認証情報の有効期限内の、クラスタの中からの悪用 |

---

## 5. 任意の Terraform コードの封じ込め

ランナーでは、利用者が書いたコードと、そこから呼ばれるプロバイダ（任意の実行ファイル）が動く。**[事実]** プロバイダは plan のときにも起動され、データソースの読み取りを行う。外部プログラムを実行するデータソースもある（例: `external` プロバイダ）。したがって、**plan も「任意のコードの実行」として扱う**。

### 5.1 層ごとの対策

| 層 | 対策 |
|---|---|
| プロセス | UID 65532、特権昇格なし、`capabilities: drop ALL`、seccomp `RuntimeDefault`、読み取り専用 root FS。書けるのは emptyDir（サイズ上限あり）だけ |
| Pod | PSA restricted。ValidatingAdmissionPolicy で、イメージの digest、securityContext、`hostPath` の不使用、ServiceAccount 名、期限を強制する。`automountServiceAccountToken: false`、`enableServiceLinks: false` |
| ノード | ランナー専用のノードグループ（taint と toleration）。API Pod とは共有しない。IMDSv2 必須かつ hop limit 1。ノードのロールは EKS の動作に必要な最小限（T3） |
| ネットワーク | egress: DNS、ランナー API、Pod Identity エージェント、インターネットの 443 だけ。プライベートアドレス、IMDS、ほかの Pod は拒否。ingress はすべて拒否 |
| 身元 | ランナーのトークンは Pod に束縛され、Run とフェーズに限定される。フェーズごとに受け付ける操作を限定する（T-1） |
| AWS 権限 | plan と apply でロールを分ける。Project 単位を既定にし、Workspace 単位で上書きできる。信頼ポリシーで Namespace、ServiceAccount、クラスタを限定する。クラスタ外での利用を拒否する（E-9） |
| データ | Job が受け取るのは、その Workspace の State、変数、構成だけ。KMS の権限はランナーに与えない |
| 時間と資源 | `activeDeadlineSeconds`、CPU とメモリの上限、ログの上限。Job は使い捨て（`backoffLimit: 0`、TTL で削除） |

### 5.2 それでもできてしまうこと

1. その Run が受け取った State と変数を、443 番または DNS で外部に送る（RR-1）。
2. その Run のロールの権限で、AWS を操作する（plan なら読み取り、apply なら変更）。
3. カーネルなどの脆弱性を使ってノードに出られた場合、同じノードのほかのランナー Pod のトークンや認証情報に到達する（RR-4、T3）。
4. Job の期限まで、計算資源を使う（暗号資産の採掘など）。上限と期限で量は抑えられる。

---

## 6. 本書で追加・具体化する設計

### 6.1 ノードの分離

- ランナーのノードと API のノードを分ける（必須）。
- ランナーのノードでは、IMDSv2 を必須にし、hop limit を 1 にする（I-10）。
- plan 用と apply 用でノードグループを分ける（T3 決定）。PR の plan のコードがノードに抜け出しても、apply 用ロールの認証情報があるノードには届かない。

### 6.2 ランナー用 IAM ロールの雛形への追加（運用者向けの推奨）

- 権限ポリシーに、クラスタの外（NAT ゲートウェイの EIP 以外）からの要求を拒否する Deny を付ける（E-9）。
  - **[事実]** IAM のグローバル条件キーには `aws:SourceIp`、`aws:SourceVpc`、`aws:SourceVpce`、`aws:ViaAWSService` がある（IAM ユーザーガイド）。
  - **[要確認]** VPC エンドポイント経由とインターネット経由が混在する場合の正しい条件の組み合わせ。AWS のサービスが代理で呼ぶ要求（`aws:ViaAWSService`）を誤って拒否しないこと。検証環境で確かめてから雛形にする。
- **[要確認]** Pod Identity で渡される認証情報の有効期限。持ち出された場合の影響時間に直結する。2026-11-30 の EKS 検証環境では、CloudTrail の `AssumeRoleForPodIdentity` に期限が記録されておらず、確かめられなかった。期限を出力する probe で確かめる。
- **[事実]（2026-11-30）** 信頼ポリシーには `aws:RequestTag/eks-cluster-arn`・`kubernetes-namespace`・`kubernetes-service-account` の条件だけがあり、`aws:SourceAccount`・`aws:SourceArn` などの条件はない。EKS ユーザーガイド（`pod-id-role.html`）の推奨形も `pods.eks.amazonaws.com` に `sts:AssumeRole`・`sts:TagSession` を許すだけで、`SourceAccount` などの条件はなく、制限の例は `kubernetes-namespace`・`kubernetes-service-account` のセッションタグ。足すべき条件はないので変えない。この形で引き受けられることを EKS 検証環境で確かめた。

### 6.3 プロバイダの検証

- **[事実]** `.terraform.lock.hcl` にはプロバイダのチェックサムが記録され、`terraform init` は一致しないプロバイダを拒否する（Terraform「Dependency Lock File」）。
- **[設計]** ロックファイルを構成に含めることを利用者に推奨する。ロックファイルがない Run では、ログの先頭に警告を出す。強制するかどうかは運用で決められる設定にする（既定は警告のみ。強制すると、ロックファイルを持たない既存の構成が動かなくなるため）。

### 6.4 `env` 変数の禁止リスト

サーバー側で、次に当たるキーの作成と更新を拒否する。ランナーは、子プロセスの環境変数を空の状態から組み立てる（ランナー自身の環境変数を引き継がない。Pod Identity 用の2つと `TF_IN_AUTOMATION` などランナーが決めるものだけを足す）。

| 対象 | 理由 |
|---|---|
| `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY`、`AWS_ACCESS_KEY`、`AWS_SECRET_KEY`（SDK が読む旧名）、`AWS_SESSION_TOKEN`、`AWS_PROFILE`、`AWS_SHARED_CREDENTIALS_FILE`、`AWS_CONFIG_FILE`、`AWS_CONTAINER_*`、`AWS_WEB_IDENTITY_TOKEN_FILE`、`AWS_ROLE_ARN` | 静的なアクセスキーを使わない方針。Pod Identity の上書きの防止 |
| `TF_CLI_CONFIG_FILE`、`TF_CLI_ARGS`、`TF_CLI_ARGS_*`、`TF_PLUGIN_CACHE_DIR`、`TF_DATA_DIR`、`TF_LOG`、`TF_LOG_*`、`TF_INPUT`、`TF_IN_AUTOMATION`、`TF_WORKSPACE` | ランナーの手順や出力を変える。`TF_LOG` は詳細ログに秘密を出しうる |
| `HTTP_PROXY`、`HTTPS_PROXY`、`NO_PROXY`（小文字も）、`SSL_CERT_FILE`、`SSL_CERT_DIR` | 通信先と証明書の検証を変える |
| `PATH`、`HOME`、`LD_PRELOAD`、`LD_LIBRARY_PATH`、`GODEBUG`、`TMPDIR` | 実行するバイナリや動作を変える |
| `GIT_` で始まる名前 | ランナーが決める git の設定（SSH 形式のアドレスの書き換え、対話の無効化、非公開のモジュールのための資格情報のヘルパー）を上書きする |
| `GOOGLE_APPLICATION_CREDENTIALS`、`GOOGLE_CREDENTIALS`、`GOOGLE_CLOUD_KEYFILE_JSON`、`GCLOUD_KEYFILE_JSON`、`GOOGLE_OAUTH_ACCESS_TOKEN`、`GOOGLE_IMPERSONATE_SERVICE_ACCOUNT`（名前は google プロバイダの Provider Reference による） | 静的なキーの禁止。ランナーが渡す Google Cloud の認証情報と、管理者が決めたサービスアカウントの上書き・追加の借用の防止 |

- 一致はキーの大文字・小文字を区別せずに判定する。
- 許可リスト方式にしないのは、プロバイダごとに必要な環境変数が多様なため。**この禁止リストは、構成を書ける人に対する境界ではない**（T-6）。

### 6.5 内部 TLS

- **[設計]** ランナー API（8443）は TLS で提供する。サーバー証明書と鍵、ランナーが信頼する CA 証明書は、**運用者がファイルとして用意する**（cert-manager などで発行して Secret と ConfigMap に置く）。statecairn は PEM ファイルを読むだけで、証明書の発行機能は持たない。
  - ランナーは、システムの CA ではなく、マウントした CA 証明書だけを信頼する。
  - 証明書の更新は、ファイルの変更を検知して読み直す（Pod の再起動でもよい）。
- 平文の HTTP にしない理由: 復号した変数と State が流れるため。

### 6.6 秘密情報の保管

- API の Namespace の Secret を読めるのは、運用者と API の ServiceAccount だけにする。ファイルとしてマウントするので、API の ServiceAccount には Secret の読み取り権限を与えない。
- **[要確認]** EKS での Kubernetes Secret の保存時の暗号化（KMS エンベロープ暗号化）が、対象クラスタで有効か。既定で有効になる版があるかを含め、EKS ユーザーガイドで確認する。
- 秘密鍵のローテーションの手順（GitHub で新しい鍵を作る → Secret を更新 → Pod を再起動 → 古い鍵を GitHub で削除）を運用文書に書く（タスク7）。

### 6.7 監査ログの追加項目

- 次の操作を必ず記録する: `tool_versions` の登録、`runner_role_ref` の変更、承認ポリシーの変更、チームの割り当て、トークンの発行と失効、強制アンロック、State の巻き戻し、sensitive な値の取得。

---

## 7. 残余リスク（受け入れの判断が必要）

| ID | リスク | 影響 | 可能性 | 現時点の緩和策 | 将来の選択肢 |
|---|---|---|---|---|---|
| RR-1 | ランナーで動くコードが、受け取った State と変数を 443 番や DNS で持ち出す | 高（自 Workspace の秘密） | 中（write 以上か、plan 以上の利用者が必要） | 対象は自 Workspace の分だけ。Run は監査ログに残る | ドメインの許可リストを持つ egress プロキシ（今は採らない） |
| RR-2 | plan の役割の利用者が、間接的に sensitive な値を読める（T1） | 中 | 中 | T1 決定: 文書で明示し、plan の役割は秘密を見せてよい人に限って与える | — |
| RR-3 | API の侵害で、任意の `sc-` の ServiceAccount を指定した Job を作れる。つまり全チームの apply 用ロールに到達しうる。（アプリの DB ロールで `tool_versions` を書き換え、ランナーに別の terraform の実行ファイルを動かさせる経路は、版の登録用のロール `statecairn_toolsync` を分けて塞いだ。今は `sync-tool-versions` の資格情報（Secret `statecairn-database` の `toolsync-url`）を持つ者だけが版を書き換えられる） | **最高** | 低 | ValidatingAdmissionPolicy（フェーズとノード・ServiceAccount の一致を含む）、API での対応の検査、apply 用ロールの CloudTrail 監視 | ServiceAccount ごとに Job を作る主体を分ける（Namespace を Project ごとに分けるなど）。複雑さが増すので現時点では採らない。`sync-tool-versions` の Job を API と別の Namespace に移し、`toolsync-url` を API の Namespace に置かない |
| RR-4 | ノードへの脱出から、同じノードのほかの Run の認証情報に到達する | 高 | 低 | 専用ノード、PSA restricted、seccomp。plan 用と apply 用のノードを分ける（T3） | Run ごとに使い捨てのノード、gVisor などのサンドボックス（**[事実]** Pod Identity は EC2 の Linux ノードだけで使え、Fargate では使えない） |
| RR-5 | API の侵害で、全 State と変数を復号できる | **最高** | 低 | API のロールは最小、暗号化コンテキストの条件、CloudTrail の監視、API の専用ノード | 復号をランナー側で行う設計（ランナーに KMS の権限を与える）は、ランナーの攻撃面を広げるので採らない |
| RR-6 | 盗まれた API トークンが、期限内に悪用される | 中〜高（持ち主の権限） | 中 | 期限の必須化、失効、監査ログ | 送信元 IP による制限、短命トークンへの移行（`login.v1`） |
| RR-7 | GitHub App の秘密鍵が漏れる | 高（全インストール先のリポジトリの読み取り、check run の偽装） | 低 | 最小権限、インストール先の限定、T4 | — |
| RR-8 | terraform 本体、プロバイダ、モジュールの供給元の侵害 | 高 | 低 | 本体は署名と SHA-256、プロバイダはロックファイル（既定で必須）。ロックファイルに記録する前の版の差し替えは防げない | プロバイダのミラーを運用者が管理する |
| RR-9 | DB の管理者権限（RDS のマスターユーザー）で、監査ログや RBAC の行を書き換える | 高 | 低 | S3 Object Lock への定期的な書き出し（T5）。書き出し前の改ざんは防げない | ハッシュチェーン |
| RR-10 | Workspace の作成（W-3）の 409 から、読めない Workspace の名前が存在することが分かる | 低（名前だけ） | 中（どこかの Project で maintain を持つメンバーが必要） | 名前が Organization 内で一意であることは CLI 互換の前提。試しに作られた Workspace は監査ログに残る | — |
| RR-11 | 認証済みの主体が、拒否される要求を繰り返して、他の Organization の監査ログを増やす。応答時間の差から存在を推測する | 低 | 中 | 監査ログは間引かない（記録の完全さを優先する）。API 全体の要求の数の制限は ALB / WAF で行う（運用者が設定する）。ログインの経路は statecairn がレート制限する | 主体ごとのレート制限、拒否の記録の集約 |
| RR-12 | read 以上の主体が、出力値の一覧（X-1）を繰り返し呼んで KMS の Decrypt を多数起こす。KMS の要求の割り当てはアカウントとリージョンで共有されるので、同じアカウントのほかのシステムもスロットリングされうる | 中（同じアカウントの KMS を使うものすべての遅延・失敗） | 低（Workspace の read が必要） | 要求の数の制限は ALB / WAF で行う（RR-11）。3-8 の運用手順書に、KMS のスロットリングの監視と、statecairn 専用の AWS アカウントを推奨として書く | 主体ごとのレート制限、復号した出力値の短時間のキャッシュ |
| RR-13 | Project ごとの同時実行数の上限と、Run・構成バージョンの作成のレート制限がない。1つのチームが Run を積んで全体の上限を使い切り、ほかのチームの Run を待たせられる。古い構成バージョンも Workspace を消すまで S3 に残る（D-1） | 中（ほかのチームの Run の遅延、ストレージ） | 中（plan 以上の利用者が必要） | **4-7 で対策済み**: Project ごとの同時実行数（既定 3）、利用者・チームごとの作成のレート制限（1 分に Run 30・構成バージョン 60、超えると 429 と監査ログの `denied`）、30 日を過ぎて使われない構成バージョンの `archived`（S3 の中身を消す）。残るのは次のもの（複数の Project、待ち行列の長さ、30 日の間の蓄積） | 待ち行列の長さの上限、1 時間あたりの上限 |
| RR-14 | ログの読み取りの一時 URL（R-10・R-13）は 3 時間有効なので、役割を外したり、トークンを失効させたりしても、発行済みの URL では期限まで読める | 低〜中（その Run のログ） | 低（URL を得た後に権限を失う主体が必要） | 期限は CLI がフェーズの最後まで読み続けるのに要る長さ。発行は読むたびで、`capability_tokens` に発行した主体と時刻が残る（監査ログには残さない） | 読むたびの役割の再確認（URL の期限を短くし、CLI の再取得に頼る。互換性を確かめてから） |
| RR-15 | 確定する人が見る plan のログとプランファイルは、plan の Job（構成の作者のコード）が作る。悪意のある構成の作者は、ログに見せる内容と実際の変更を食い違わせられる。つまり確定（承認）は、構成の作者に対する境界にならない | 高（承認をすり抜けた apply） | 低（write 以上か、PR の作者で、構成のコードを書ける主体が必要） | 確定は write 以上。apply は apply 用ロールの権限の範囲でだけ動く。構成の変更はリポジトリのレビューを経る運用を推奨する | **4-2（承認ポリシー）の設計に申し送る**: 承認の対象を「構成のコミット」と明示する、承認者が構成の差分を見られるようにする、など。plan の Job の出力を信用しない形を設計で検討する |
| RR-16 | webhook のシークレットが漏れると、本物の push の直後に `sender` を apply の権限のある人に偽った配信を送り、ポリシーのない Workspace で自動 apply させられる（T7 の再確認はコミットだけで、`sender` は本文の値） | 高（未承認の apply。ただし merge 済みのコミットだけ） | 低（シークレットの漏えいと、GitHub の書き込み権限の両方が要る） | シークレットは Kubernetes Secret でファイルとしてマウント（§6.6）。本番の Workspace には承認ポリシーを置く（自動の apply が止まり、承認が要る）。GitHub のブランチ保護 | 配信を GitHub に問い合わせて確かめる（公開ドキュメントで確かめてから） |
| RR-17 | 自己承認の禁止は push した人（`sender`）にだけ効く。PR の作成者は、別の人が merge すれば自分の変更を承認できる。`sender` が statecairn の利用者に結びつかない merge（bot、GitHub だけの利用者）では、だれも自己承認の制限を受けない | 中 | 中 | ポリシーの `allow_self_approval` に従う。承認者のチームを、PR を書く人と分ける運用。GitHub のブランチ保護で、PR のレビューを必須にする | コミットに紐づく PR の作成者も作成者として扱う（コミットから PR を引く API を、公開ドキュメントで確かめてから） |
| RR-18 | 公開リポジトリでは、check run に載るリソースのアドレス（`for_each` のキーを含む）と Workspace 名（`statecairn/<ws>`）がだれにでも見える。フォークからの PR でも、check run（neutral）の名前は出る | 低〜中（構成の構造が分かる） | 中（公開リポジトリを対応づけた場合） | アドレスの表示は、決めた範囲に限っている。運用手順書で、公開リポジトリを対応づけるときの注意を書く | Workspace ごとにアドレスの一覧を出さない設定 |
| RR-19 | 承認ポリシーのある Workspace でも、write の主体はロックして State を push できる（インフラは変わらないが、承認を通らずに State を書き換えられる。HCP も同じ） | 中 | 低（write の主体の操作で、監査ログに残る） | State の作成は write 以上で監査ログに残る。版は残るので巻き戻せる | ポリシーのある Workspace では、主体による State の作成を admin に限る |
| RR-20 | チームのトークンで作った Run は、作成者がチームになり、自己承認の禁止が効かない（トークンを使った本人が承認者のチームにいれば承認できる） | 低 | 低（チームのトークンを発行するのは bootstrap の owners のチームだけ） | チームのトークンは bootstrap の owners にだけ発行する | チームのトークンの発行を増やすときは、発行した人を作成者として扱う |
| RR-21 | 非公開のモジュールのリポジトリを読むトークンは、ランナーの中で構成のコードやプロバイダから読める。PR の plan（フォークでないもの）でも渡るので、PR の作成者は、その Organization に登録されたモジュールのリポジトリを 1 時間読める | 中（登録したリポジトリの中身） | 中（構成を書ける人。T-6 と同じく境界の内側） | トークンは登録したリポジトリだけ・読み取りだけ・1 時間（GitHub の仕様）。値は監査ログにもログにも出さない。運用手順書で、モジュールのリポジトリに秘密を置かないことと、Organization のだれが読んでもよいリポジトリだけを登録することを求める | 登録を Workspace ごとにする |
| RR-22 | Google Cloud のトークンは、ランナーの中で構成のコードやプロバイダから読め、持ち出せば有効期限（plan 61 分、apply 130 分）まで、どこからでも Google の STS で交換できる。PR の plan（フォークでないもの）でも plan のサービスアカウントの分が渡る | 中〜高（サービスアカウントの権限による） | 中（構成を書ける人。T-6 と同じく境界の内側） | 有効期限はフェーズの上限まで。plan と apply でサービスアカウントを分け、plan には読み取りだけを与える。Google の側の条件で Organization・Workspace・フェーズを絞ることを運用手順書で求める。発行は監査ログ（`gcp.token`、jti・sub・サービスアカウント）に残り、値は残さない | トークンを短くし、フェーズの途中で取り直す（認証ライブラリがファイルを読み直すかの確認の後） |
| RR-23 | **k3s だけ。** 1 ノードで、ランナーのフェーズごとのノードの分離を外している。plan で動く利用者のコードがコンテナから抜け出すと、同じマシンの ServiceAccount の署名鍵（任意のロールのトークンを作れる）、API の Pod（State と変数を復号できる）、apply の Pod に手が届く。GitHub App を使う場合、対応づけたリポジトリに PR を開ける人のコードが、webhook（Cloudflare Tunnel 経由）で plan される | **最高**（その環境の全 State と、ランナーのロールの権限） | 低（カーネルやコンテナの実行環境の脆弱性が要る）。ただし利用者を絞ることが前提 | 「Run を作れるのは信頼できる人だけ」を運用の前提にする（[operations/k3s.md](../install/k3s.md) の冒頭）。フォークからの PR の拒否を外さない。非 root、読み取り専用の root FS、capability なし、seccomp、Pod Security（restricted）、イメージの固定は残す。k3s とホストの OS を更新し、ディスクを暗号化する。Tunnel は `/webhooks/github` と `/webhooks/github/apps/<名前>` だけを転送し（署名の検証は必須）、`cloudflared` の外向きの通信は公開のアドレスと API と DNS に絞る（NetworkPolicy `cloudflared-egress`） | ノードを分ける。gVisor などのサンドボックス（依存の追加として相談） |
| RR-24 | **k3s だけ。** 発行者の置き場（S3）に書ける者は、自分の鍵を JWKS に足して、statecairn の API とランナーのロールのトークンを作れる。k3s の ServiceAccount の署名鍵を持つ者も同じ | **最高**（API のロールで State を復号できる） | 低 | 置き場のオブジェクトの書き込みは `break_glass_arns` の主体だけ（バケットポリシーの拒否）。信頼ポリシーは `aud` と `sub` を固定。署名鍵は k3s のサーバーのファイルの権限と、ディスクの暗号化で守る | API のロールの信頼ポリシーに自宅の公開 IP の条件（`aws:SourceIp`。固定の IP のとき）。CloudTrail で `AssumeRoleWithWebIdentity` を見張る |
| RR-25 | push の Run の自己承認の判定に使う「push した人」（`vcs_sender_user_id`）は、push の時点で statecairn の利用者に結びついた場合しか記録されない。push の後で初めてサインインした人は、自分の push の Run を承認できる。UI から始める Run では、開始の時点で引き直す。また、`allow_self_approval=true` のとき、push した人の API トークンでの確定（R-12）も UI の Run の承認として数えられる | 低 | 低（承認者のチームに入り、かつ push の時点で利用者でない必要がある） | UI の Run は開始の時点で引き直す。承認者のチームの利用者には、先にサインインしてもらう運用 | push の Run でも、承認の判定のときに GitHub の ID から引き直す |
| RR-26 | 設定ファイルで変数を CI から反映する場合、CI は `maintain` のチームのトークンと sensitive な値（`value_env` のシークレット）を持つ。main に直接 push できる人、ワークフローやそのアクション・イメージを書き換えられる人は、それらを持ち出せる。`maintain` は Run の作成と apply もできる。ほかに、`config-apply -prune` の書き漏らしで権限が広がること、`config-vars` の作り直し（`-/+`）の間に変数がない状態で Run が動くことがある | 高（`maintain` の範囲の Workspace と、sensitive な値） | 低〜中（リポジトリの write と保護の設定による） | 運用の文書（admin/config-as-code.md §3.3）で、変数の反映のためだけのチーム、main のブランチ保護、Environment を main に限ること、同時に 1 つだけの実行、イメージのダイジェストとアクションのコミットの固定を求める。権限の対応づけ（`config-apply`）は DB に届く owner だけ。`-prune` で権限が広がる削除は差分に印を付けて警告する。値は表示にもエラーにも出さない | 変数の反映だけができる役割（`maintain` より狭い）。作り直しをしない API（sensitive な変数の属性の変更） |
| RR-27 | Project の admin は、その Project の App が届くリポジトリの既定のブランチを、UI で Workspace に対応づけられる。「merge された内容だけが apply される」は、どのリポジトリを対応づけるかという Project の admin の判断に依存する。Project の admin（またはそのセッション）を乗っ取った者は、App が届く別のリポジトリを対応づけ、そこへの merge を apply させられる。admin 本人が GitHub で読めないリポジトリも対応づけられ、Run のログや State から内容を知りうる | 高（その Project の apply 用ロールの権限） | 低〜中（Project の admin の乗っ取りと、App が届くリポジトリへの merge の両方が要る） | 対応づけは Project の admin だけ（Workspace の上書きでは足りない）。対象は App の JWT で確かめた、インストール先のリポジトリの既定のブランチだけで、Organization も許可したものに限る。外すのは owner だけ。owner の対応づけは UI で変えられない。成功も拒否も監査ログ（`workspace.vcs_link`、`details.app`）に残る。本番の Workspace には承認ポリシー（owner が決める）と、既定のブランチの保護を置く運用（install/github-app.md §7.4） | 保護されたブランチだけに限る（GitHub App にブランチの保護を読む権限があるかを確かめた後）。対応づけを Slack の通知に流す |

---

## 8. 設計上の判断

| ID | 論点 | 選択肢 | 決定 |
|---|---|---|---|
| T1 | **plan の役割と sensitive な値**。plan は任意のコードを実行でき、ランナーには State と復号した変数が渡る。そのため、plan の役割の利用者は、構成を工夫すれば sensitive な値を読める（A5 の「read と plan は sensitive な値を読めない」は、plan については成り立たない） | (a) 事実として受け入れ、文書を直す。「sensitive な値を読めないのは read だけ。plan は、秘密を見せてよいが変更はさせたくない人に与える」と明記する / (b) plan の役割だけを持つ人の Run（CLI と PR）は、write 以上の人が開始を承認するまで動かさない。ただし、CLI の speculative な plan がこの待ちに対応できるか不明（**[要確認]**）で、新しい状態の追加も必要 / (c) plan の役割をなくし、plan の実行にも write を要求する | **(a) 実態に合わせて文書を直す**。(b) は HCP にない状態を足すことになり、CLI の挙動が不確か。(c) は PR からの plan の利用者を狭めすぎる。現実の権限を正しく書くことが先決 |
| T2 | **push による apply と GitHub の権限**。追跡ブランチに push できる人（GitHub の権限）が、statecairn での権限なしに apply を起こせる | (a) push した人（`sender`）が statecairn の利用者で、その Workspace で write 以上を持つ場合だけ自動で apply に進む。それ以外は plan の後で止め、write 以上の人の確定を待つ / (b) 検査しない（GitHub のブランチ保護と承認ポリシーに任せる） | **(a) write 以上の sender だけ自動 apply**。statecairn の外の権限で apply が起きないようにする。GitHub のブランチ保護も併用を推奨する |
| T3 | **ランナーのノードの分け方**（E-1、RR-4） | (a) ランナー専用のノードグループを1つ（全 Run で共有）/ (b) plan 用と apply 用でノードグループを分ける。PR の plan（信頼度が低いコード）が脱出しても、apply 用ロールの認証情報があるノードに届かない / (c) Run ごとにノードを使い捨てる。起動が遅く、費用が高い | **(b) plan 用と apply 用で分ける**。追加はノードグループ1つと、Job の nodeSelector / toleration だけで、最も価値の高い経路（plan → apply の認証情報）を断てる |
| T4 | **GitHub App の秘密鍵の保管**（E-8、RR-7） | (a) Kubernetes Secret をファイルとしてマウントする（保存時の暗号化は EKS の機能に依存。§6.6 の **[要確認]**）/ (b) KMS の非対称鍵に鍵素材をインポートし、API は `kms:Sign` で JWT に署名する。秘密鍵が Pod のメモリに載らない。**[要確認]** KMS が RSA の鍵素材のインポートに対応しているか、その手順 | **(a) Kubernetes Secret**。(b) は確認が取れたら再検討する。(b) は API のロールに `kms:Sign` を足すことになり、確認事項も多い |
| T5 | **監査ログの改ざん対策**（T-8、RR-9） | (a) DB だけ（アプリケーションのロールは追記のみ）/ (b) (a) に加えて、定期的に S3 へ書き出し、S3 Object Lock（コンプライアンスモード）で保持期間中の削除を禁止する / (c) (b) に加えて、行ごとのハッシュチェーンで、DB 上の改ざんを検知できるようにする | **(b) S3 Object Lock へ書き出す**。**[事実]** コンプライアンスモードでは、保持期間中は root ユーザーを含めて誰も削除や上書きができない（S3 ユーザーガイド）。API のロールに、書き出し先のプレフィックスへの `s3:PutObject` を足す。(c) は実装が増える割に、(b) で大半を防げる |
| T6 | **`runner_role_ref`（どの ServiceAccount、つまり IAM ロールを使うか）を設定できる人**（T-9、E-7） | (a) Organization の所有者だけ / (b) 所有者が「Project に割り当てる ServiceAccount の一覧」を登録し、Project の admin はその中から Workspace ごとに選べる | **(a) 所有者だけ**。ServiceAccount とロールは運用者が IaC で作るので、その作業と一緒に所有者が設定すれば足りる。(b) は表と画面が増える |
| T7 | **webhook のシークレットが漏れた場合の多層防御**（S3、T-7） | (a) 処理の前に GitHub API で再確認する。PR の plan では PR を取得し直して、フォークの判定と `head.sha` を API の値で行う。push の apply では、追跡ブランチの現在の先頭が `after` と一致する場合だけ Run を作る（一致しなければ、より新しい push のイベントに任せる）/ (b) 本文だけで判定する | **(a) API で再確認する**。偽の本文で、フォークや未 merge のブランチのコミットを apply させる経路を断てる。必要な権限（Pull requests read、Contents read）はすでに持っている |

---

## 9. 出典

- Microsoft「Threat Modeling Tool threats」（STRIDE の分類）: https://learn.microsoft.com/en-us/azure/security/develop/threat-modeling-tool-threats
- Amazon EKS Best Practices「Identity and Access Management」（IMDS へのアクセス制限、hop limit）: https://docs.aws.amazon.com/eks/latest/best-practices/identity-and-access-management.html
- IAM ユーザーガイド「AWS global condition context keys」: https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_condition-keys.html
- Amazon S3 ユーザーガイド「Locking objects with Object Lock」: https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-lock.html
- Elastic Load Balancing「Access logs for your Application Load Balancer」: https://docs.aws.amazon.com/elasticloadbalancing/latest/application/load-balancer-access-logs.html
- Terraform「Dependency Lock File」: https://developer.hashicorp.com/terraform/language/files/dependency-lock
- Kubernetes「Good practices for Kubernetes Secrets」: https://kubernetes.io/docs/concepts/security/secrets-good-practices/
- Amazon EKS ユーザーガイド「Encrypt Kubernetes secrets with KMS」: https://docs.aws.amazon.com/eks/latest/userguide/envelope-encryption.html
