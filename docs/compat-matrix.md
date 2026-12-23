# 互換マトリクス（compat-matrix）

statecairn が実装対象とする HCP Terraform 互換 API の一覧。
**この表に記載のないエンドポイントは実装しない。**

- 公式ドキュメント・ソース・実機観測で確認した。HTTP の順序は、実際の terraform を使う互換テスト（`internal/compattest`）で確かめている

## 0. 互換対象

| 項目 | 値 | 備考 |
|---|---|---|
| CLI | Terraform 1.17.x（基準: v1.17.1） | OpenTofu は互換テストの対象外。ランナーで使える余地は残す |
| 構成 | `terraform { cloud { ... } }` のみ | `backend "remote"` と `terraform_remote_state` は対象外 |
| `workspaces.tags` | **マップ形式（キー・バリュー）のみ** | 旧来のリスト形式は対象外 |
| 対象コマンド | `login` / `logout` / `init` / `plan` / `apply` / `destroy` / `workspace *` / `state *` / `force-unlock` / `import` / `output` | `plan -destroy`、`apply -refresh-only`、`-target`、`-replace`、保存プラン（`plan -out`）を含む |

## 凡例

確認状況:

| 記号 | 意味 |
|---|---|
| 文書 | 公式ドキュメントで、エンドポイントの存在と仕様を確認済み |
| 観測 | 公開エンドポイントへの匿名 GET で、実レスポンスを確認済み（認証情報は未送信） |
| ソース | Terraform v1.17.1 と go-tfe v1.112.0 のソースで、呼び出しを確認済み |
| トレース | `TF_LOG=trace` の実通信ログで確認済み |

「ソース」による確認について:

- 確認対象は、CLI（`internal/cloud`、`internal/command`）が go-tfe のどのメソッドを呼ぶかと、go-tfe がそれをどの HTTP 要求に変換するか
- 出典の表記
  - `tf:` は Terraform v1.17.1 のパス（`git show v1.17.1:<path>`）
  - `tfe:` は go-tfe v1.112.0 のパス
- コードの転記はしない
- **「ソース」は CLI 1.17.1 の実装上の事実であり、HCP Terraform の API 仕様の保証ではない。** 最終的な判定はトレースと互換テストで行う

必要性:

- **必須**: 対象コマンドの動作に要る（ソースで、呼び出しとエラー時の扱いを確認済み）
- **条件付き**: 特定の状況でだけ呼ばれる
- **回避可**: statecairn 側の応答の返し方で、呼び出しを避けられる
- **対象外**: 実装しない

パスは `/api/v2` からの相対パス。

---

## 1. ディスカバリ・認証・共通

| # | メソッド | パス | 用途 | 必要性 | フェーズ | 確認 | 出典 |
|---|---|---|---|---|---|---|---|
| D-1 | GET | `/.well-known/terraform.json` | サービスディスカバリ。cloud ブロックが参照するのは `tfe.v2` のみ | 必須 | 1 | 文書・観測・ソース | [1], [O-1], `tf:internal/cloud/backend.go:45`, `tf:internal/command/cloud.go:54` |
| D-2 | GET | `ping`（= `/api/v2/ping`） | クライアント初期化時に1回呼ばれる。応答ヘッダから API バージョンなどを読む | 必須 | 1 | 観測・ソース（文書なし） | [O-2], `tfe:tfe.go:48, 745-780` |
| D-3 | GET | `account/details` | `terraform login` の完了時に、トークン所有者を確認する | 必須（login） | 1 | 文書・ソース | [10], `tf:internal/command/login.go:714`, `tfe:user.go:88` |
| D-4 | — | `login.v1`（`authz` / `token`） | `terraform login` の OAuth（認可コード + PKCE） | **任意** | 4以降 | 文書・ソース | [2], `tf:internal/command/login.go:119-162` |
| D-5 | GET | `organizations` | `terraform login` の完了後に呼ばれる（表示用？） | 必須（login）※ | 1 | 文書・ソース | [4], `tf:internal/command/login.go:341` |
| D-6 | GET | `motd.v1`（ディスカバリのキー） | ログイン完了時のメッセージ表示 | 対象外 | — | ソース | `tf:internal/command/login.go:250` |

※ D-5 は、失敗しても login を妨げない。

### 共通の要求・応答ヘッダ（ソースで確認）

| 方向 | ヘッダ | 内容 | 出典 |
|---|---|---|---|
| 要求 | `Authorization: Bearer <token>` | go-tfe は API パスへの要求（`NewRequest` と ping）に付ける。**それとは別に、ディスカバリ（D-1）の要求にも CLI のトークンが付く**（2026-11-22、互換テストで観測）。ディスカバリの処理でもトークンをログに出さない | `tfe:tfe.go:306, 763`、`internal/compattest/testdata/*.golden` |
| 要求 | `Accept` / `Content-Type: application/vnd.api+json` | JSON:API | `tfe:tfe.go:49` |
| 要求 | `Terraform-Version: <CLI のバージョン>`、`X-Terraform-Integration: cloud` | CLI のバージョンと送信元の識別（HCP は後者から Run の `source=terraform+cloud` を設定しているとみられる。観測 S05） | `tf:internal/cloud/backend.go:348-349` |
| 応答 | `TFP-API-Version` | **`2.5` 未満、または値がない場合、cloud ブロックはエラーになる。** `2.7` 以上でないと `-minimal-refresh` が使えない | `tf:internal/cloud/backend.go:435-460`, `tf:internal/cloud/backend_plan.go:37` |
| 応答 | `TFP-AppName` | `HCP Terraform` か `Terraform Enterprise` 以外は無視され、表示名は `HCP Terraform` になる。`HCP Terraform` のときだけ「HCP として」判定される | `tf:internal/cloud/backend.go:395-400`, `tf:internal/cloud/backend_common.go:773`, `tfe:tfe.go:576-590` |
| 応答 | `X-RateLimit-Limit` | クライアント側のレート制限の設定 | `tfe:tfe.go:449` |
| 応答 | `X-RateLimit-Reset` | 429 の応答にあれば、その秒数（小数を含む数）待って再試行する（最大 30 回）。**数として読めないと CLI のプロセスが終わる**（`log.Fatal`）。statecairn は作成のレート制限の 429 に付ける。**[事実・観測]（2026-11-24、互換テスト `remote_plan_waits_for_rate_limit`）** R-4 の 429 を受けた CLI は、何も表示せずに待って再試行し、plan を続けた | `tfe:tfe.go:659-720` |
| 応答 | `X-Terraform-Snapshot-Interval` | 途中経過の State 保存の間隔（任意） | `tf:internal/cloud/state.go:37-38, 633-641` |

**[設計]** ping の応答の `TFP-API-Version` は、必須の下限の `2.5` を返す。`2.7` 以上で有効になる minimal refresh（`-minimal-refresh`）は、対応を実装する PR で値を上げる。応答の値は、サーバーが対応している機能の宣言として扱う。

**設計方針**

- `TFP-AppName` に `HCP Terraform` や `Terraform Enterprise` を名乗ると、他社製品を偽ることになり、他社の商標を製品名として使わない方針に反する。そのため、**このヘッダは送らない。**
- ヘッダを送らない場合、CLI の表示名は `HCP Terraform` になり、内部の判定は「TFE 扱い」になる。
- 影響を受けるのは、構造化された Run 出力（SRO）の判定（§4 の R-17）など。

### 保守の状態での拒否（statecairn 独自）

保守の状態では、変更の要求（P-2、W-3、W-4、W-6、W-7、W-8、S-1、S-6、R-1、R-4、R-12、変数の作成・更新・削除。S-2、S-3、R-14、R-15 と読み取りは拒否しない）を、JSON:API のエラー（`title` は `maintenance`）で拒否する。状態コードは、terraform 1.17.1 の実際の振る舞いを互換テスト（`internal/compattest/maintenance_test.go`）で比べて決めた（2026-12-11）。

| 状態コード | 観測した CLI の振る舞い | 採否 |
|---|---|---|
| 503 | リモートの plan で、R-1 を 2 分の間に 17 回、間隔を延ばしながら再試行し続けた（テストの時間切れで終了） | 不採用 |
| 409 | リモートの plan・apply は、エラーの `title` と `detail` を表示してすぐ終了した。**ローカル実行の S-1 では「workspace already locked」として、作り上げたロック情報を表示した**（409 をロック済みと解釈する） | 不採用 |
| 403・422・423 | どれも、S-1 を含むすべての要求で、`title` と `detail` を表示してすぐ（0.1 秒以内）終了した。再試行はない | **423 を採用** |

- **[事実・観測]** 保守の間も `init`（既存の Workspace）、`output`、`state pull` は通る。`init` で存在しない Workspace を作る場合は、W-3 の拒否で「Error loading state: error creating workspace …」になる。
- **[事実・観測]** ローカル実行の `apply` の途中で保守に入り、S-6 が拒否されると、CLI は「Failed to save state」を表示して State を `errored.tfstate` に書き、ロックを持ったまま終了する。保守を外したあと、`terraform force-unlock -force <org>/<workspace>` と `terraform state push errored.tfstate` で State を保存できた。
- 500 は、503 と同じく再試行されるとみられる（同じ実験で 400 秒の時間切れまで終わらなかった）。拒否には使わない。

## 2. Organization / Project / Workspace（`init`、`workspace *`）

| # | メソッド | パス | 用途 | 必要性 | フェーズ | 確認 | 出典 |
|---|---|---|---|---|---|---|---|
| O-1 | GET | `organizations/:org/entitlement-set` | **Organization の存在確認として使われる。** 404 なら init が失敗する | 必須 | 1 | 文書・ソース | [4], `tf:internal/cloud/backend.go:403-418`, `tfe:organization.go:481` |
| P-1 | GET | `organizations/:org/projects?filter[names]=…` | `workspaces.project` の名前解決 | 必須 | 1 | 文書・ソース | [5], `tf:internal/cloud/backend.go:686, 778` |
| P-2 | POST | `organizations/:org/projects` | **Project が存在しない場合、Workspace を作成するときに CLI が Project も自動作成する** | 必須（※認可で拒否してよい） | 1 | 文書・ソース | [5], `tf:internal/cloud/backend.go:811-830` |
| W-1 | GET | `organizations/:org/workspaces/:name` | Workspace の取得（StateMgr、削除、Run 待機中のポーリング） | 必須 | 1 | 文書・ソース | [6], `tf:internal/cloud/backend.go:735, 763` |
| W-2 | GET | `organizations/:org/workspaces` | `workspace list` とタグ戦略での列挙（`search[tags]` / `filter[tagged]…`、`filter[project][id]`、全ページ取得） | 必須 | 1 | 文書・ソース | [6], `tf:internal/cloud/backend.go:675-713`, `tfe:workspace.go:775-790` |
| W-3 | POST | `organizations/:org/workspaces` | **W-1 が 404 の場合、StateMgr が Workspace を自動作成する**（`name`、`project`、`tag-bindings`） | 必須 | 1 | 文書・ソース | [6], `tf:internal/cloud/backend.go:796-835` |
| W-4 | PATCH | `workspaces/:id` | 作成直後に `terraform-version` を CLI のバージョンに合わせる。**失敗しても警告で済む** | 回避可 | 1 | 文書・ソース | [6], `tf:internal/cloud/backend.go:838-860` |
| W-5 | GET | `workspaces/:id/tag-bindings` | タグ戦略のとき、既存タグとの差分を確認する。**404 なら「KV タグ非対応」とみなされる** | 必須（タグ戦略） | 1 | ソース（**パスが文書と異なる**） | `tf:internal/cloud/backend.go:1220-1275`, `tfe:workspace.go:804-810` |
| W-6 | PATCH | `workspaces/:id/tag-bindings` | タグの差分を反映する | 必須（タグ戦略） | 1 | ソース（**パスとメソッドが文書と異なる**） | `tf:internal/cloud/backend.go:880-884`, `tfe:workspace.go:853-863` |
| W-7 | DELETE | `organizations/:org/workspaces/:name` | `workspace delete -force` | 必須 | 1 | 文書・ソース | [6], `tf:internal/cloud/state.go:520-532`, `tfe:workspace.go:1082` |
| W-8 | POST | `organizations/:org/workspaces/:name/actions/safe-delete` | `workspace delete`（`-force` なし）。`permissions.can-force-delete` が存在する場合だけ使われる | 必須 | 1 | 文書・ソース | [6], `tf:internal/cloud/state.go:526-530`, `tfe:workspace.go:1119` |

補足:

- **[事実・ソース] Workspace の自動作成**
  - ドキュメントには「`workspaces.name` は既存の Workspace でなければならない」とある [8]。
  - しかしソースでは、StateMgr が W-1 で 404 を受け取ると W-3 で作成する。
  - statecairn では、作成を許すかどうかを**認可で**決める。
- **[事実・ソース] Terraform バージョンの一致**
  - Workspace の `terraform-version` が CLI のバージョンと一致せず、かつ `latest` でもない場合、StateMgr はエラーになる（`tf:internal/cloud/backend.go:886-900`）。
  - statecairn は Workspace ごとの `terraform-version` を返す必要がある。
  - **[事実・文書とソースの差異] tag-bindings のパス**
  - ドキュメントは `workspaces/:id/relationships/tag-bindings`（POST / PATCH）。
  - CLI（go-tfe）は `workspaces/:id/tag-bindings`（GET / PATCH）を使う。
  - statecairn は CLI が実際に使うパスを実装する。トレースで最終確認する。
- **[事実・ソース]** CLI が O-1 の応答から読むのは `operations` だけ。`false` なら、すべての操作をローカルで実行する（`tf:internal/cloud/backend.go:468`）。P-1 は、要求が成功すれば一覧があるものとして扱われる。404 を返すと、go-tfe は一覧として nil を返し、CLI はそれを参照する（異常終了しうる）ので、読める Organization では P-1 を 404 にしない（`tf:internal/cloud/backend.go:778-790`）。また CLI は、P-1 の結果を Project 名の**完全一致**（大文字・小文字を区別）で選ぶ
- 応答の属性のうち、CLI が読むことをソースで確認したもの:
  - Workspace: `terraform-version`、`execution-mode`、`locked`、`current-run`（リレーション）、`tag-names`、`vcs-repo`、`structured-run-output-enabled`
    - **[事実・観測]（2026-11-25、互換テスト `TestRemoteLinkedWorkspace`）** `vcs-repo` が null でなければ、CLI は要求を送る前に、リモートの `apply` を「Apply not allowed for workspaces with a VCS connection」で、`plan -out` を「Saved plans not allowed for workspaces with a VCS connection」で拒否する。speculative な `plan` は通る。statecairn は GitHub に対応づけた Workspace で `{"identifier", "display-identifier", "branch"}` だけを返す
  - `permissions`: `can-queue-run`、`can-update`、`can-queue-apply`、`can-force-delete`（存在の有無）
  - **これ以外の属性を CLI が要求するかは、互換テストで確認する**

## 3. State（ローカル実行モード: `plan` / `apply` / `state *` / `force-unlock` / `import`）

| # | メソッド | パス | 用途 | 必要性 | フェーズ | 確認 | 出典 |
|---|---|---|---|---|---|---|---|
| S-1 | POST | `workspaces/:id/actions/lock` | ロック（`reason` は `Locked by Terraform`）。409 ならロック済み | 必須 | 2 | 文書・ソース | [6], `tf:internal/cloud/state.go:337-360` |
| S-2 | POST | `workspaces/:id/actions/unlock` | ロック解除 | 必須 | 2 | 文書・ソース | [6], `tf:internal/cloud/state.go:481` |
| S-3 | POST | `workspaces/:id/actions/force-unlock` | `terraform force-unlock` | 必須 | 2 | 文書・ソース | [6], `tf:internal/cloud/state.go:513` |
| S-4 | GET | `workspaces/:id/current-state-version` | 現行 State のメタデータ | 必須 | 2 | 文書・ソース | [11], `tf:internal/cloud/state.go:411` |
| S-5 | GET | `hosted-state-download-url` の値 | State 本体の取得。**API パスとして要求されるので、Bearer トークンが付く** | 必須 | 2 | 文書・ソース | [11], `tf:internal/cloud/state.go:420`, `tfe:state_version.go:395-396` |
| S-6 | POST | `workspaces/:id/state-versions` | State バージョンの作成（`serial`、`md5`、`lineage`、`force`、`json-state-outputs`（base64）、任意で `run`） | 必須 | 2 | 文書・ソース | [11], `tf:internal/cloud/state.go:265-330` |
| S-7 | PUT | `hosted-state-upload-url` / `hosted-json-state-upload-url` の値 | State 本体と JSON 版 State の送信（`application/octet-stream`）。**Bearer トークンは付かない** | 必須 | 2 | 文書・ソース | [11], `tfe:state_version.go:295-323`, `tfe:tfe.go:236-266` |
| S-8 | GET | `state-versions/:id` | S-7 の後の再取得 | 必須 | 2 | 文書・ソース | [11], `tfe:state_version.go:322, 337-346` |
| X-1 | GET | `workspaces/:id/current-state-version-outputs` | `terraform output` の値の取得 | 必須 | 2 | 文書・ソース | [18], `tf:internal/cloud/state.go:540-560` |
| X-2 | GET | `state-version-outputs/:id` | sensitive な出力を1件ずつ取得 | 必須 | 2 | 文書・ソース | [18], `tf:internal/cloud/state.go:600-605` |

補足:

- **[事実・ソース] State 本体の送り方は2通りある**
  - 通常は、`state` を含めずに S-6 で作成し、返ってきた upload URL へ S-7 で PUT してから、S-8 で再取得する。
  - エラーメッセージに特定の文字列が含まれる場合だけ、本体を base64 で S-6 に直接含める方式に切り替わる（`tfe:state_version.go:300-304`）。
  - statecairn は通常経路（S-6 → S-7 → S-8）を実装する。エラーメッセージの文字列に依存した切り替えには頼らない。
- **[事実・ソース] ロック ID** は CLI が `"<org>/<workspace名>"` の形で表示する（`tf:internal/cloud/state.go:350-352`）。
- **[事実・文書]** State の作成には、要求者自身によるロックが必要。最新版が `pending` のままだと、ロックを解除できない [11]。
- **セキュリティ上の帰結**: S-7 の upload URL に Bearer トークンは付かない。したがって **URL 自体が認証情報になる**（推測できない十分な長さ、短い有効期限、1回限りの使用、対象 State バージョンへの束縛）。

## 4. リモート実行（`plan` / `apply` / `destroy` / 保存プラン）

| # | メソッド | パス | 用途 | 必要性 | フェーズ | 確認 | 出典 |
|---|---|---|---|---|---|---|---|
| R-1 | POST | `workspaces/:id/configuration-versions` | 構成バージョンの作成（`auto-queue-runs=false`、`speculative`（plan のみの場合）、`provisional`） | 必須 | 3 | 文書・ソース | [12], `tf:internal/cloud/backend_plan.go:120-130` |
| R-2 | PUT | `upload-url` の値 | 構成 tar.gz のアップロード。**Bearer トークンは付かない** | 必須 | 3 | 文書・ソース | [12], `tfe:configuration_version.go:306-325` |
| R-3 | GET | `configuration-versions/:id` | `uploaded` になるまでのポーリング（間隔 500ms） | 必須 | 3 | 文書・ソース | [12], `tf:internal/cloud/backend_common.go:635`, `tf:internal/cloud/backend_plan.go:32` |
| R-4 | POST | `runs` | Run の作成（属性は下記） | 必須 | 3 | 文書・ソース | [13], `tf:internal/cloud/backend_plan.go:229` |
| R-5 | GET | `runs/:id`（`?include=task_stages`、`?include=workspace,plan` を含む） | 状態のポーリング、タスクステージの取得、Plan の再読込 | 必須 | 3 | 文書・ソース | [13], `tf:internal/cloud/backend_taskStages.go:50-68`, `tf:internal/cloud/backend_plan.go:440` |
| R-6 | GET | `runs/:id/run-events` | 警告の表示。**エラーは致命的になる** | 必須（空の一覧でよい） | 3 | ソース（文書なし） | `tf:internal/cloud/backend_run_warning.go:20-28`, `tfe:run_event.go:76-86` |
| R-7 | GET | `workspaces/:id/runs` | 待ち行列での位置の表示（自分が current-run でない場合） | 必須 | 3 | 文書・ソース | [13], `tf:internal/cloud/backend_common.go:121-160` |
| R-8 | GET | `organizations/:org/runs/queue` | Run が `pending` のまま current-run になったときの待ち位置。**エラーは致命的になる** | 条件付き | 3 | ソース（**文書なし**） | `tf:internal/cloud/backend_common.go:172-195`, `tfe:organization.go:502` |
| R-9 | GET | `organizations/:org/capacity` | R-8 で位置が1以上のときに呼ばれる。**エラーは致命的になる** | 条件付き | 3 | ソース（**文書なし**） | `tf:internal/cloud/backend_common.go:197-206`, `tfe:organization.go:460` |
| R-10 | GET | `plans/:id` | Plan の状態と `log-read-url` の取得 | 必須 | 3 | 文書・ソース | [14], `tfe:plan.go:86-150` |
| R-11 | GET | `log-read-url` の値`?limit=N&offset=M` | ログの取得（下記のプロトコル）。**Bearer トークンは付かない** | 必須 | 3 | ソース（**文書にプロトコルの記載なし**） | `tfe:logreader.go` |
| R-12 | POST | `runs/:id/actions/apply` | 確認で `yes` と答えたとき、または `-auto-approve` のとき | 必須 | 3 | 文書・ソース | [13], `tf:internal/cloud/backend_apply.go:190` |
| R-13 | GET | `applies/:id` | Apply の状態と `log-read-url` の取得 | 必須 | 3 | 文書・ソース | [15], `tf:internal/cloud/backend_apply.go:229` |
| R-14 | POST | `runs/:id/actions/discard` | 確認で `no` と答えたときの破棄（`actions.is-discardable` が true の場合だけ） | 必須 | 3 | 文書・ソース | [13], `tf:internal/cloud/backend_common.go:526-533` |
| R-15 | POST | `runs/:id/actions/cancel` | Ctrl-C によるキャンセル（`actions.is-cancelable` が true の場合だけ） | 必須 | 3 | 文書・ソース | [13], `tf:internal/cloud/backend.go:1041-1067` |
| R-16 | GET | `workspaces/:id/all-vars` | リモート実行モードでの変数の取得（ローカル実行モードでは呼ばれない）。**404 は許容される**。**[観測]** リモートの `plan` では呼ばれなかった（§6）。`default` のない変数を Workspace の変数だけで与えたリモートの `apply` でも呼ばれなかった。呼ばれる条件は未確認** | 回避可 | 3/4 | ソース（**文書なし**） | `tf:internal/cloud/backend_context.go:195-215`, `tfe:variable.go:140` |
| R-17 | GET | `plans/:id/json-output-redacted` | 構造化 Run 出力（SRO）でのプラン描画と、保存プランの `show`。Workspace の `structured-run-output-enabled` が false なら呼ばれない | 回避可 | 3 | ソース（**文書なし**） | `tf:internal/cloud/backend_plan.go:440-470, 531-545`, `tf:internal/cloud/backend_common.go:680-700` |
| R-18 | GET | `plans/:id/json-output` | 保存プランの `show -json` | 条件付き | 3 | 文書・ソース | [14], `tf:internal/cloud/backend_show.go:66` |

**[事実・ソース] Run 作成時の属性と CLI 引数の対応**（`tf:internal/cloud/backend_plan.go:120-230`）

| CLI の操作 | 送られる内容 |
|---|---|
| `plan`（保存プランなし） | 構成バージョンが `speculative=true` になる |
| `plan -out` | 構成バージョンが `provisional=true` になる。Run は `save-plan` |
| `-refresh-only` | `refresh-only=true` |
| `-destroy` / `destroy` | `is-destroy=true` |
| `-target` | `target-addrs` |
| `-replace` | `replace-addrs` |
| `-var` / `TF_VAR_*` | `variables`（キーと値の組） |
| `-generate-config-out` | `allow-config-generation`（対象外にしてよい） |
| action targets | `invoke-action-addrs`（対象外にしてよい） |
| minimal refresh | `minimal-refresh`（`TFP-API-Version` が `2.7` 以上の場合だけ送られる） |

**[事実・ソース] ログ読み取りプロトコル**（`tfe:logreader.go`、`tfe:plan.go:107-150`、`tfe:apply.go:94`）

- CLI は `log-read-url` に `limit=<バッファ長>&offset=<既読バイト数>` を付けて、GET を繰り返す。
  - 間隔: 500ms から 2s へ指数的に延ばす
- 先頭バイト `0x02`（STX）でストリームの開始を、末尾バイト `0x03`（ETX）で終了を表す。
- データが空の場合、CLI は `plans/:id`（または `applies/:id`）を再取得し、状態が終了状態（`finished` / `errored` / `canceled` / `unreachable`）なら読み取りを終える。
- 要求には `Authorization` が付かない。**したがって、ログの URL も推測不能で短命な一時 URL にする必要がある。**
- 各行は JSON として解釈を試みられ、解釈できない行はそのまま表示される。
  - SRO が無効の場合、テキストのログがそのまま表示される（`tf:internal/cloud/backend_plan.go:383-420`）。

**[事実・ソース] CLI が読む Run の属性**

- `status`、`has-changes`
- `actions.is-confirmable` / `is-discardable` / `is-cancelable`
- リレーション: `plan`、`apply`、`cost-estimate`、`policy-checks`、`task-stages`、`workspace`

**[事実・ソース] Run の待機**（`tf:internal/cloud/backend_common.go:47-130`）

- `pending` と `confirmed` 以外の状態になるまで、R-5 をポーリングする。
- `pending` の間は、W-1 と R-7（場合によって R-8 / R-9）を呼んで、待ち位置を表示する。

**[事実・ソース] 回避できる呼び出し**

| 条件 | 呼ばれなくなる API |
|---|---|
| `cost-estimate` リレーションが空 | cost-estimates |
| `policy-checks` が空 | policy-checks |
| `task-stages` が空 | task-stages |
| Workspace の `structured-run-output-enabled` が false | R-17 |

statecairn ではこれらの条件をすべて満たす形で応答する方針とし、該当 API は実装しない。

## 4.5 Workspace の変数（CLI の呼び出し列にない。設定の入り口）

| # | メソッド | パス | 用途 | 必要性 | フェーズ | 確認 | 出典 |
|---|---|---|---|---|---|---|---|
| V-1 | POST | `workspaces/:id/vars` | 変数の作成 | 必須（4-1） | 4 | 文書・ソース | [17], `tfe:variable.go:173` |
| V-2 | GET | `workspaces/:id/vars` | 一覧（ページ分けなし） | 必須（4-1） | 4 | 文書・ソース | [17], `tfe:variable.go:135` |
| V-3 | PATCH | `workspaces/:id/vars/:var_id` | 更新（省いた属性は変えない） | 必須（4-1） | 4 | 文書・ソース | [17], `tfe:variable.go:221` |
| V-4 | DELETE | `workspaces/:id/vars/:var_id` | 削除 | 必須（4-1） | 4 | 文書・ソース | [17], `tfe:variable.go:245` |
| V-5 | GET | `workspaces/:id/vars/:var_id` | 1 件の取得 | 任意（4-1） | 4 | ソース（**文書なし**） | `tfe:variable.go:197` |

- **[設計]** 状態コードはドキュメントにないので、ほかの資源と同じにした: 作成 201、削除 204、検査の誤り 422、同じキーとカテゴリ 409、Workspace を読めるが役割が足りない 403、読めない・存在しない 404。sensitive な変数の `value` は `null`（HCP の実際の値は確かめていない）。`version-id` は変数の版ごとに変わる 40 桁の 16 進。
- **[設計]** 変数の要求と応答に、statecairn 独自の属性 `statecairn-value-version`（設定ファイルが値に付けた版の番号）を足した。HCP にない属性なので、名前の前に `statecairn-` を付け、番号がないときは応答に出さない。

## 5. 実装しない

| パス / 機能 | 理由 | 確認 |
|---|---|---|
| `login.v1`（OAuth ログイン） | `login.v1` がなくても、CLI は `tfe.v2` を使った手動トークン方式に切り替える。将来、再検討する | ソース `tf:internal/command/login.go:119-162` |
| ディスカバリの `tfe.v2.1` / `tfe.v2.2` / `state.v2` | cloud ブロックは `tfe.v2` しか参照しない。`state.v2` と `tfe.v2.1` は remote backend 用 | ソース `tf:internal/backend/remote/backend.go:41-42` |
| `motd.v1`、`modules.v1`、`providers.v1`、`components.v3`、`stacksplugin.v1`、`versions.v1` | 対象外の機能 | 観測 [O-1] |
| cost-estimates、policy-checks、task-stages、`tf-policy-evaluation-outcomes`、policy-set-outcomes | リレーションを空にすれば呼ばれない | ソース（§4） |
| `query-runs`、test-runs、registry-modules、go-tfe/v2 経由の API | `terraform query` / `terraform test` のリモート実行は対象外のコマンド | ソース `tf:internal/cloud/backend_query.go`、`tf:internal/cloud/test.go` |
| `terraform_remote_state`、`backend "remote"` | 対象外と決めた | — |
| `runs/:id/actions/force-cancel`、`force-execute` | CLI v1.17.1 の cloud ブロックからは呼ばれない | ソース（呼び出しなし） |
| Variable Sets API | 対象外と決めた | — |
| Run Triggers API | 対象外と決めた | — |
| Workspace Resources API、Explorer API | 対象外と決めた | — |

- tfe プロバイダとの互換は目標にしない。Terraform で変数・Workspace の設定・権限を管理する手段を設計メモで決めたとき、HCP 互換のエンドポイントを使うことになれば、この表に記録してから実装する。
- 通知は管理コマンドで設定し、Notification Configurations API は実装しない。

## 6. コマンド別の呼び出し列（ソースから構成し、互換テストで確かめた）

共通の前処理を ①とする: D-1 → D-2 → O-1

- **[事実]（2026-11-22、互換テスト。今は `init_unknown_organization`）** `init`（name 指定）で、①の3つの要求がこの順に1回ずつ送られることを確認した。O-1 が 404 の場合、CLI はそこで終了コード 1 で止まり、それ以降の要求を送らない。ping の応答に `X-RateLimit-Limit` がなくても、次の要求は送られた
- **[事実]（2026-11-22、互換テスト `init_creates_project`、`init_project_creation_denied`、`init_invalid_token`）**
  - `init`（`name` と `project` を指定、Workspace も Project もない）の要求は、① → W-1（404）→ P-1（`filter[names]=<project>`）→ P-2 → W-3 の順。W-1 は P-1 より先に送られる。Project があれば P-2 は送られない
  - P-2 が 404 の場合、CLI は失敗とみなさず、Project を指定しないまま W-3 に進む（`tf:internal/cloud/backend.go:811-830` のとおり）。403 の場合は「failed to create project」で止まる
  - トークンが無効で O-1 が 401 の場合、CLI はそこで止まる。ディスカバリと ping はトークンなしでも応答してよい
- **[事実]（2026-11-22、互換テスト `init_creates_project`、`init_version_not_offered`、`workspace_commands_with_tags`、`workspace_commands_by_role`）**
  - `init`（name と project を指定、Workspace がない）: ① → W-1（404）→ P-1 →〔P-2〕→ W-3 → W-4 → S-4（`current-state-version`）。2回目は ① → W-1 → P-1 → S-4
  - `init`（tags と project を指定）: ① → P-1 → W-2 → W-1 → P-1 → W-5 → S-4。StateMgr の中で P-1 がもう一度呼ばれる
  - `workspace new`（tags）: ① → P-1 → W-2 → W-1（404）→ P-1 → W-3 → W-4 → W-5
  - `workspace list` / `select`: ① → P-1 → W-2
  - `workspace delete`: ① → P-1 → W-2 → W-1 → P-1 → W-5 →（`-lock=false` でなければ S-1）→ S-4 →（S-2）→ W-1 → W-8（`-force` なら W-7）
    - **[事実・観測]（2026-11-23）** CLI は、削除の要求（W-7 / W-8）の**前に**ロックを解除する（S-2）。そのため、削除の API はロックされた Workspace を誰のロックでも拒否してよい
  - `plan`（ローカル実行、State なし）: ① → W-1 → W-1 → S-1 → S-4（404）→ S-2（観測）
  - `apply`（ローカル実行、初回）: ① → W-1 → W-1 → S-1 → S-4（404）→ S-4（404）→ S-6 → S-7（本体と JSON 版を並行して）→ S-8 → S-2。`state pull`: ① → W-1 → S-4 → S-5（観測）
    - **[事実・観測]** S-7 には `Authorization` がなく、`Content-Type: application/octet-stream`。S-5 には Bearer と `Accept: application/json` が付く
    - **[事実・観測]** `state push` で serial を書き換えた State を送ると、CLI は serial をさらに1つ進めて S-6 を送ることがある（7 にした State が 8 で届いた）
    - **[事実・観測]** S-6 が失敗すると、CLI はロックを解除せずに終わる（`tf:internal/cloud/state.go` の `Unlock` が、アップロードの失敗の後は何もしないため）。解除には `force-unlock` が要る
  - `output`（`output -raw`、`output -json` も同じ）: ① → W-1 → X-1 →（sensitive な出力ごとに X-2）（観測）
    - **[事実・ソース]** terraform は各出力の値を `detailed-type` から組み立てる。`detailed-type` のない出力が1つでもあると、State 本体を取得（S-4 → S-5）して代わりにする。X-1 は、エラーの文言に「service unavailable」があるときだけ再試行する（`tf:internal/cloud/state.go` の `GetRootOutputValues`）
    - **[事実・観測]** read の役割では、sensitive な出力があると X-2 が拒否され、`output` はどの出力も表示できない（A5 の決定による）
  - `workspace delete`（State あり）: S-1 → S-4 → S-5 → S-2 の後、State にリソースがあれば CLI が「Workspace is not empty」で止まり、W-8 を呼ばない。リソースがなければ W-8 に進む（観測）
  - ロック済みの Workspace の `plan`: S-1 が 409 になると、CLI は「Error acquiring the state lock」で終了する。`force-unlock -force <org>/<workspace>` は W-1 → S-3 を呼ぶ（観測）
  - S-4 が 404 の場合、CLI は State が空とみなして進む
  - W-4 が失敗した場合、`init` は警告（「The new workspace will use …」）を出して成功する
  - W-2 のクエリには、`filter[tagged][i][key|value]` のほかに、go-tfe が付ける `TagBindings=…` という余分なパラメータが付く。タグの順序（`i` の番号）は実行ごとに変わる
  - W-3 の `tag-bindings` は、ID のない `{"type":"tag-bindings","attributes":{"key":…,"value":…}}` の並びとしてリレーションに入る。キーだけのタグは `value` を持たない
  - 設定にキーだけのタグがあり、そのキーが Workspace の `tag-names` にない場合、CLI は W-6 でそのタグを値なしで書き込む（既存の値を上書きする）
- **[事実]（2026-11-22、互換テスト `login_and_logout`、`login_with_team_token` とソース）**
  - `login`（手動トークン方式）: D-1 → D-2 → D-3 → D-2 → D-5（`page[size]=100`）。D-1 にはトークンが付かない（まだ保存されていないため）
  - 手動トークン方式で CLI が案内する URL は、常に `https://<tfe.v2 のホスト名>/app/settings/tokens?source=terraform-login`。**ポート番号は付かない**（`tf:internal/command/login.go:652-657`）。そのため、トークン画面は 443 番で提供する必要がある
  - D-3 が 2xx 以外の場合、CLI は応答の `title` と `detail` を表示して止まり、トークンを保存しない
  - `logout` は API を呼ばない
  - `login` は `~/.terraform.d/credentials.tfrc.json` に保存するが、ディレクトリがなければ作らずに失敗する
  - `TF_CLI_CONFIG_FILE` が設定されていると、CLI は設定ディレクトリ（`credentials.tfrc.json` を含む）を読まない（`tf:internal/command/cliconfig/cliconfig.go` の `LoadConfig`）
  - CLI は入力のたびに標準入力を新しいバッファで読む（`tf:internal/command/ui_input.go`）。互換テストでは、プロンプトが出てから1行ずつ渡す
- **[事実]（2026-11-23、互換テスト `remote_plan_uploads_config`、`remote_plan_rejected_archive`）**
  - `init` の後のリモートの `plan`: ① → W-1 → R-1 → R-2 → R-3 → R-4。**R-16 は呼ばれなかった**（下の表を直した）。R-3 は、PUT の応答の時点で `uploaded` なら1回だけ
  - R-1 の本文は型 `configuration-versions` の文書で、`auto-queue-runs=false` が付く。R-2 には `Authorization` がなく、`Accept: application/json, */*`、`Content-Type: application/octet-stream`
  - R-2 が 4xx のとき、CLI は「Failed to upload configuration files: error HTTP response: <状態コード>」で止まる。**応答の本文（JSON:API の `errors`）は表示されない**（go-tfe の `DoJSON` は状態コードだけを返す。`tfe:request.go:86-125`）
  - R-4 が 404 のとき、CLI は終了コード 1 で止まる（3-2 までの互換テストは、これを期待する失敗として扱った）
- **[事実]（2026-11-23、互換テスト `remote_plan_creates_run`、`remote_apply_waits_in_queue`、`remote_plan_with_user_lock`）**
  - リモートの `plan` は R-4 の後、R-6 → R-5（`include=task_stages`）→ R-5（`waitForRun`）→ R-10 と進む。R-10 はログ（3-3）と一緒に作るので、それまでは 404 で止まる
  - `pending` の Run を待つ CLI は、先に確保中の Run があれば W-1 と R-7 だけで待ち位置を表示し、利用者のロックで待つ場合は R-8 を呼ぶ。R-8 が空の一覧ならエラーにならない
  - **[設計]** 先の Run が終わって `current-run` が空になる、または利用者のロックが外れると、待っていた CLI は次の R-5 で待ちを抜けて進む
- **[事実]（2026-11-23、互換テスト）** `apply` の `yes` は R-12、`no` は R-14 の後に `Apply discarded.` で失敗、`-auto-approve` は R-12 を呼ばない、apply のログは先頭3行が表示されない、Ctrl-C は R-15 の後に終了コード 0、`apply <file>` は R-5（`include=workspace`）→ R-12
- **[事実]（2026-11-23、互換テスト `remote_plan_creates_run`）**
  - リモートの `plan` の全体: ① → W-1 → R-1 → R-2 → R-3 → R-4 → R-6 → R-5（`include=task_stages`）→ R-5 → R-10 → R-11（`limit=65536&offset=0`）→ R-11（ETX の後ろ）→ R-10 → R-5（`include=workspace,plan`）→ R-5 → R-5（`include=tf_policy_evaluations`）→ R-5。終了コード 0
  - `include=tf_policy_evaluations` が 400（本文に「Invalid include parameter」）なら、CLI は何も表示せずに進む（`tf:internal/cloud/backend_tfPolicyEvaluation.go`。古い TFE を想定した扱い）。statecairn はこの include を受け付けない

| コマンド | 呼び出し列 |
|---|---|
| `login` | D-1 →（`login.v1` がない場合は手動トークン方式）→ D-2 → D-3 → D-2 → D-5 |
| `logout` | なし（手元の `credentials.tfrc.json` から消すだけ） |
| `init`（name 指定） | ① → W-1（404 なら W-3 → W-4） |
| `init`（tags + project 指定） | ① → P-1 → W-2 → 選択または作成（W-1 →〔P-2〕→ W-3 → W-4）→ W-5 →〔W-6〕 |
| `workspace list` / `select` | ① →〔P-1〕→ W-2 |
| `workspace new` | ① →〔P-1〕→ W-2 → W-1(404) →〔P-1、P-2〕→ W-3 → W-4 →〔W-5、W-6〕 |
| `workspace delete` | ① →〔P-1〕→ W-2 → W-1 →〔P-1〕→〔W-5〕→ S-1（ロック）→ S-4 → S-2（解除）→ W-1 → W-8（`-force` の場合は W-7） |
| `plan`（リモート） | ① → W-1 → R-1 → R-2 → R-3 → R-4 → R-6 → R-5 → R-5/W-1/R-7… → R-10 → R-11… → R-10 → R-5（3回。`tf_policy_evaluations` の include を含む） |
| `apply`（リモート） | `plan` の流れ → R-12（`no` の場合は R-14）→ R-5… → R-13 → R-11… |
| `plan` / `apply`（ローカル実行） | ① → W-1 → S-1 → S-4 → S-5 →（S-6 → S-7 → S-8）→ S-2 |
| `state pull` / `push` / `list` / `rm`、`import` | S-4 / S-5、S-1 → S-6 → S-7 → S-8 → S-2 |
| `force-unlock` | S-3 |
| `output` | X-1 →（sensitive な出力ごとに X-2） |
| Ctrl-C | R-15 |

## 7. 実機観測で追加・確認された事実

以下は、HCP Terraform の**実装上の振る舞い**。statecairn が同じ振る舞いを採るかは、各タスクで判断する。

| 事実 | statecairn での扱い（案） |
|---|---|
| `workspaces.name` 指定でも Workspace が自動作成され、Project も自動作成される | 認可で制御する |
| `workspace delete` は削除の前に State ロックを取る | 削除 API の側でもロックの状態を考慮する |
| `-auto-approve` で Run の `auto-apply=true` が送られる | R-4 の属性として受け付ける。**ただし承認ポリシーを優先する** |
| `-var` の値は HCL 表現で `variables` に入る（例: `"\"x\""`） | ランナーにはそのまま HCL として渡す。**Run の変数は sensitive として扱い、ログに出さない** |
| `state push -force` でも、serial が現在値以下だとサーバーが拒否する | 同じく拒否する |
| `current-state-version-outputs` は sensitive な値を `null` で返す | 同じ。sensitive な値は X-2 で個別に返す（要認可） |
| speculative な Run は Workspace の Run 一覧に出ない | R-7 の一覧から除外する（待ち位置の計算に影響しないことを互換テストで確認する） |
| 保存プランのファイルは Run への参照だけ。`show -json` は sensitive な値を平文で含む | R-18・X-2・S-5 は `write` 以上に限り、取得を監査ログに記録する |
| State のダウンロード応答は `application/octet-stream` | S-5 は同じ Content-Type で返す |

## 出典

公式ドキュメント（2026-11-21 閲覧）:

- [1] Remote Service Discovery — https://developer.hashicorp.com/terraform/internals/remote-service-discovery
- [2] Login Protocol — https://developer.hashicorp.com/terraform/internals/login-protocol
- [3] HCP Terraform API Overview — https://developer.hashicorp.com/terraform/cloud-docs/api-docs
- [4] Organizations API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/organizations
- [5] Projects API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/projects
- [6] Workspaces API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/workspaces
- [7] HCP Terraform Settings（cloud ブロック）— https://developer.hashicorp.com/terraform/cli/cloud/settings
- [8] terraform block reference — https://developer.hashicorp.com/terraform/language/block/terraform
- [9] Migrating to HCP Terraform — https://developer.hashicorp.com/terraform/cli/cloud/migrating
- [10] Account API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/account
- [11] State Versions API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/state-versions
- [12] Configuration Versions API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/configuration-versions
- [13] Runs API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/run
- [14] Plans API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/plans
- [15] Applies API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/applies
- [16] CLI-driven runs — https://developer.hashicorp.com/terraform/cloud-docs/run/cli
- [17] Workspace Variables API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/workspace-variables
- [18] State Version Outputs API — https://developer.hashicorp.com/terraform/cloud-docs/api-docs/state-version-outputs

観測（2026-11-21、認証なしの GET）:

- [O-1] `GET https://app.terraform.io/.well-known/terraform.json` → 200、`Cache-Control: max-age=3600, public`。`login.v1` は含まれていなかった
- [O-2] `GET https://app.terraform.io/api/v2/ping` → 204、`Tfp-Api-Version: 2.7`、`Tfp-Appname: HCP Terraform`、`X-Ratelimit-Limit: 30`

ソース:

- Terraform v1.17.1（BUSL-1.1。読むだけで転記はしない）: ローカルのクローンでタグ `v1.17.1` を参照
- go-tfe v1.112.0（MPL-2.0。Terraform v1.17.1 の `go.mod` で指定されている版）: `go mod download` で取得
