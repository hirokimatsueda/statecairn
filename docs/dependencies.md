# 外部依存の一覧と承認記録

statecairn は外部依存を最小限にする。追加する前に、理由、標準ライブラリで書く場合のコスト、メンテナンスの状況、既知の脆弱性を調べ、メンテナが承認してからここに記録する。**ここに載っていない依存は追加しない。**

## 承認済み

| モジュール | 版（固定） | ライセンス | 用途・使う場所 | 承認 |
|---|---|---|---|---|
| `github.com/jackc/pgx/v5` | v5.13.0（2026-11-22 に最新版であること、OSV に登録がないことを再確認して追加） | MIT（2026-11-22 確認） | Postgres ドライバ（API）。追加した時点で `go.mod` に入った間接依存は `pgpassfile`、`pgservicefile`、`golang.org/x/text` だけ。接続プールの `pgxpool` を使い始めて、`puddle/v2` v2.2.3 と `golang.org/x/sync` v0.22.0 が加わった | 事前承認 |
| `github.com/ProtonMail/go-crypto` | v1.5.2（2026-11-23 に最新版であること、OSV に登録がないことを再確認して追加） | BSD-3-Clause | terraform 配布物の `SHA256SUMS` の OpenPGP 署名を検証する。**import するのは `internal/toolversions/pgpverify` だけで、それを使うのは同期コマンド `sync-tool-versions` だけ**。ランナーと CLI 用 API の経路には入らない（テスト `TestDependencyBoundary`、`TestOnlyTheCommandImports`） | 2026-11-21 承認（例外） |
| `github.com/aws/aws-sdk-go-v2`（一部のモジュールだけ） | 直接: `aws-sdk-go-v2` v1.49.0、`credentials` v1.21.3、`service/kms` v1.63.0、`service/s3` v1.116.0、`service/sts` v1.54.0 | Apache-2.0 | API Pod から KMS（GenerateDataKey、Decrypt）と S3（PutObject、GetObject、DeleteObject、GetObjectLockConfiguration）を呼ぶ。認証情報は `credentials/endpointcreds` で Pod Identity のエージェントから取る。**import してよいのは `internal/awsapi` だけ**。`config` は使わない（テスト `TestSDKImportBoundary` で検査） | 2026-11-23 承認。k3s の web identity のための `service/sts` と `credentials/stscreds` は 2026-12-03 承認（下記） |

### aws-sdk-go-v2 の詳細（2026-11-23 時点の調査）

- **承認の理由**: 当初は署名だけを `aws-http-auth` に任せ、KMS と S3 の呼び出しは `net/http` で自前に書く方針だった。実装したところ、自前の部分はテストを除いて約400行になった。AWS の通信形式の変化を自分で追う保守の負担を避けるため、公式の SDK のサービスクライアントを使う方針に改めた。
- **検討した代替案**:
  - 現状維持（`aws-http-auth` と自前の約400行）: 依存は増えないが、KMS と S3 の通信形式とエラーの形を自分で保守する。
  - SDK の全面採用（`config` も使う）: 最も楽だが、標準の認証情報チェーンが環境変数やファイルの静的キーを読む。静的なアクセスキーを使わない方針と相反し、sts、sso、ssooidc、imds も加わる。
  - KMS だけ SDK にする: S3 の生成コードを避けられるが、署名の仕組みが2系統になる。
- **増える依存**（`go mod tidy` の結果。すべて Apache-2.0）:

| モジュール | 版 | 種別 |
|---|---|---|
| `github.com/aws/aws-sdk-go-v2` | v1.49.0（K-b で v1.48.0 から上げた。`service/sts` v1.54.0 が求める） | 直接 |
| `github.com/aws/aws-sdk-go-v2/credentials` | v1.21.3（2026-11-19） | 直接（`endpointcreds` だけを使う） |
| `github.com/aws/aws-sdk-go-v2/service/kms` | v1.63.0（2026-11-16） | 直接 |
| `github.com/aws/aws-sdk-go-v2/service/s3` | v1.116.0（2026-11-18） | 直接 |
| `github.com/aws/aws-sdk-go-v2/service/sts` | v1.54.0（2026-12-01） | 直接（k3s の web identity だけ。2026-12-03 承認） |
| `github.com/aws/smithy-go` | v1.28.11（K-b で v1.28.9 から上げた） | 直接（SDK の基盤。エラーの型を使う） |
| `aws/protocol/eventstream`、`internal/configsources`、`internal/endpoints/v2`、`internal/v4a`、`service/internal/accept-encoding`、`service/internal/checksum`、`service/internal/presigned-url`、`service/internal/s3shared` | `go.mod` のとおり | 間接 |

- **規模**: 13 モジュール、84 パッケージ。生成コードが大きい（`service/s3` 約10.5万行、`service/kms` 約3.1万行、`smithy-go` 約2.8万行。テストを除く）。人間がレビューするのは `internal/awsapi` の薄い包みと、SDK の版の更新の差分の要約にとどめる。
- **メンテナンス**: AWS 公式。ほぼ毎日リリースがある（更新の PR が増える）。
- **既知の脆弱性**: なし（2026-11-23、govulncheck のシンボル単位とモジュール単位の両方）。CI の `govulncheck` で継続的に監視する。
- **使い方の制約**:
  - `aws.Config` は `internal/awsapi` で手で組み立てる。`config.LoadDefaultConfig` は使わない（静的キーを読むため）。
  - 認証情報は Pod Identity のエージェントからだけ取る。エージェントの URL は IP アドレスで書かれた `169.254.170.23`、`fd00:ec2::23`、ループバックの http に限る。セッショントークンと有効期限のない認証情報は拒否する。
  - HTTP クライアントはリダイレクトをたどらない。
  - 返すエラーには、サービスのエラーコードと HTTP の状態コードだけを残し、サービスのメッセージは捨てる。
- **見直す条件**: 脆弱性が出たとき、または SDK が `internal/awsapi` の外の型を要求するようになったとき。

### aws-sdk-go-v2 の `service/sts` と `credentials/stscreds`（2026-12-03 承認）

- **用途**: k3s で、API の Pod が ServiceAccount のトークンを `AssumeRoleWithWebIdentity` で短命の認証情報に換える。EKS では使わない（Pod Identity のまま）。ランナーは terraform の AWS プロバイダが自分で STS を呼ぶので、statecairn のランナーは import しない。
- **追加するもの**: `github.com/aws/aws-sdk-go-v2/service/sts`（直接。調査時の最新は v1.54.0、2026-12-01）。`credentials/stscreds` は承認済みの `credentials` モジュールの中のパッケージ（約 530 行）。v1.54.0 は `aws-sdk-go-v2` v1.49.0 と `smithy-go` v1.28.11 を求めるので、実装のときにこの 2 つも上がる。新しい間接のモジュールは増えない（`internal/v4a`、`service/internal/presigned-url` などは既存）。
- **ライセンス**: Apache-2.0（モジュールの `LICENSE.txt`）。
- **規模**: `service/sts` は約 1.2 万行（テストを除く。生成コード）。
- **既知の脆弱性**: なし（2026-12-03、`credentials/stscreds` と `service/sts` だけを import した仮のモジュールで govulncheck のシンボル単位とモジュール単位）。
- **代替**: 標準ライブラリで、署名しない POST と XML の解析を書く（約 100 行とテスト）。AWS の API は SDK のサービスクライアントで呼ぶ方針に合わないので採らない。
- **使い方の制約**: import してよいのは `internal/awsapi` だけ（`TestSDKImportBoundary`）。`config` は引き続き使わない。トークンのファイルとロールの ARN は環境変数から明示的に渡し、SDK の標準の認証情報チェーンには頼らない。

### aws-http-auth（取り下げ、2026-11-23）

- 2026-11-21 に承認した `github.com/aws/smithy-go/aws-http-auth` v1.2.2 は、SDK が署名するため不要になった。`go.mod` に加える前に取り下げた。

### ProtonMail/go-crypto の詳細（2026-11-21 時点の調査）

- **承認の理由**: 運用者が署名を手作業で検証するのは非現実的なため。標準ライブラリには OpenPGP がない。
- **検討した代替案**:
  - 標準ライブラリで最小限の検証を書く: 約100〜150行。暗号の独自実装に近い領域で、鍵の更新も手作業になるので不採用。
  - ランナーのイメージに `gpgv` を入れる: イメージの攻撃面が増えるので不採用。
  - `golang.org/x/crypto/openpgp`: OSV で「unmaintained, unsafe by design」とされている（GO-2026-5932）ので不可。
- **増える依存**（v1.5.2 の `go.mod` による）:

| モジュール | 版 | ライセンス | 備考 |
|---|---|---|---|
| `github.com/cloudflare/circl` | v1.6.3 | BSD-3-Clause | 過去に脆弱性の登録があるが、OSV では v1.6.3 に影響するものはない |
| `golang.org/x/crypto` | v0.41.0 | BSD-3-Clause | — |
| `golang.org/x/sys` | v0.35.0（indirect） | BSD-3-Clause | — |

- **追加のときに `go.mod` に入った版**（2026-11-23）: `cloudflare/circl` v1.6.3 は上の表のとおり。`golang.org/x/crypto` と `golang.org/x/sys` は、go-crypto が求める v0.41.0・v0.35.0 のままだと、govulncheck のモジュール単位の検査で既知の脆弱性（x/crypto の ssh・ssh/agent・ssh/knownhosts・openpgp、x/sys の windows。どれも statecairn からは呼ばれない）が出たため、修正済みの最新版 **x/crypto v0.59.0、x/sys v0.50.0** に上げた。これに伴い `golang.org/x/sync` が v0.25.0、`golang.org/x/text` が v0.44.0 に上がった（新しいモジュールは増えていない）。上げた後は、シンボル単位・モジュール単位とも脆弱性なし。
- **メンテナンス**: 2026-09-25 に v1.5.2 が出ている。2026-09 にもコミットがある。リポジトリはアーカイブされていない。
- **既知の脆弱性**: OSV に登録なし（2026-11-21 照会）。CI の `govulncheck` で継続的に監視する。
- **使い方の制約**:
  - 検証に使う公開鍵は、HashiCorp Security の鍵（フィンガープリント `C874 011F 0AB4 0511 0D02 1055 3436 5D94 72D7 468F`、有効期限 2030-03-01）をリポジトリに固定する。
    - 取得元: https://www.hashicorp.com/.well-known/pgp-key.txt
    - 鍵を更新するときは、PR でレビューする。
  - 実際の署名は、この鍵の署名用サブ鍵（`C820C6D5CD27AB87`、RSA 4096、SHA-256）で作られている（2026-11-21、`terraform_1.17.1_SHA256SUMS.sig` で確認）。
  - 検証に失敗した場合は登録しない（安全側に倒す）。
- **見直す条件**: 標準ライブラリやより小さい代替が使えるようになったとき、または脆弱性が出たとき。

## `go.mod` に入ってよいモジュールの一覧（テストが読む）

`go.mod` と `tools/go.mod` の `require` にあるモジュールは、すべてここに載っていなければならない。テスト `internal/depcheck` の `TestModulesAreListed` が確かめ、載っていないモジュールがあれば失敗する。版は見ないので、載っているモジュールの更新は通る。

- 更新で新しいモジュールが入った場合（間接の依存も含む）、それは依存の追加に当たる。メンテナの承認を得て、上の表か節に記録してから、ここに足す。
- 使われなくなったモジュールは、テストのログに出る（失敗にはしない）。見つけたら、ここから消す。
- 書き方は `` - `モジュールのパス` `` を 1 行に 1 つ（後ろに注記を書いてよい）。

`go.mod`（本体。2026-12-08 時点）:

<!-- modules of go.mod begin -->
- `github.com/jackc/pgx/v5`（Postgres ドライバ）
- `github.com/jackc/pgpassfile`（pgx の間接）
- `github.com/jackc/pgservicefile`（pgx の間接）
- `github.com/jackc/puddle/v2`（pgx の間接。pgxpool）
- `github.com/ProtonMail/go-crypto`（OpenPGP の署名検証）
- `github.com/cloudflare/circl`（go-crypto の間接）
- `github.com/aws/aws-sdk-go-v2`
- `github.com/aws/aws-sdk-go-v2/credentials`
- `github.com/aws/aws-sdk-go-v2/service/kms`
- `github.com/aws/aws-sdk-go-v2/service/s3`
- `github.com/aws/aws-sdk-go-v2/service/sts`
- `github.com/aws/smithy-go`
- `github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/internal/configsources`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/internal/endpoints/v2`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/internal/v4a`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/service/internal/checksum`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/service/internal/presigned-url`（SDK の間接）
- `github.com/aws/aws-sdk-go-v2/service/internal/s3shared`（SDK の間接）
- `golang.org/x/crypto`（go-crypto の間接）
- `golang.org/x/sync`（pgx の間接）
- `golang.org/x/sys`（間接）
- `golang.org/x/text`（pgx の間接）
<!-- modules of go.mod end -->

`tools/go.mod`（CI の道具。2026-12-08 時点）:

<!-- modules of tools/go.mod begin -->
- `honnef.co/go/tools`（staticcheck）
- `golang.org/x/vuln`（govulncheck）
- `github.com/BurntSushi/toml`（staticcheck の間接）
- `golang.org/x/exp/typeparams`（staticcheck の間接）
- `golang.org/x/mod`（間接）
- `golang.org/x/sync`（間接）
- `golang.org/x/sys`（間接）
- `golang.org/x/telemetry`（間接）
- `golang.org/x/tools`（間接）
<!-- modules of tools/go.mod end -->

## 不採用（記録）

| モジュール | 理由 |
|---|---|
| `golang.org/x/crypto/openpgp` | 非推奨で、既知の問題がある（GO-2026-5932） |
| client-go / go-github | 必要なエンドポイントだけを `net/http` で直接呼ぶ方針 |
| aws-sdk-go（v1）、aws-sdk-go-v2 の `config` | v1 は使わない（v2 の一部だけを使う）。`config` は標準の認証情報チェーンで静的キーを読む（上記「aws-sdk-go-v2 の詳細」） |
| `github.com/aws/smithy-go/aws-http-auth` | 2026-11-21 に承認したが、SDK を採用したため取り下げた（上記） |
| go-tfe / hashicorp/jsonapi | 互換テストのためにも依存に加えない |

## コンテナイメージと CI の道具（`go.mod` に入れない。2026-11-24 承認）

| もの | 版（固定） | ライセンス | 用途・使う場所 |
|---|---|---|---|
| `gcr.io/distroless/static-debian12:nonroot` | `@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab`（2026-11-24 に取得したタグ `nonroot` のダイジェスト） | Apache-2.0（中身の Debian のパッケージ: ca-certificates、tzdata、base-files、netbase は各々のライセンス） | API のイメージの土台（`Dockerfile`。ランナーは Alpine のパッケージで作る。下記）。シェルもパッケージ管理もなく、UID 65532 で動く。CA 証明書を含む。amd64 と arm64 を含む複数アーキテクチャのイメージ |
| `golang:1.27.5` | `@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb` | BSD-3-Clause（Go）ほか | `Dockerfile` のビルド段階だけ。手元のテストで既に使っていたもの。できるイメージには入らない |
| kind（`sigs.k8s.io/kind`） | v0.33.0 | Apache-2.0 | CI の kind の結合テスト。`go install sigs.k8s.io/kind@v0.33.0` で入れる（Go のチェックサムデータベースで照合）。ノードのイメージは kind の既定（kind がダイジェストで固定） |
| GitHub のランナーの Docker と kubectl | ランナーのイメージ（ubuntu-24.04）のもの | — | CI でイメージをビルドし（push はしない）、kind を動かす |
| `moby/buildkit`（2026-12-10 承認） | `v0.34.2@sha256:c5f8862f52499773af85bc07695b2379ef08e8002352b0df2c4864c91d78dabe`（2026-12-10 に取得したタグ `v0.34.2` のダイジェスト） | Apache-2.0 | 公開するイメージのビルド（`deploy/release/build.sh`。CI の `images` と手元の照合）。docker-container ドライバの BuildKit として動き、できるイメージには入らない。CI と手元で同じ版にすることで、同じコミットから同じダイジェストになる。Dependabot の対象外なので、月 1 回、手で新しい版を確かめて更新する |

- **更新の方針**: distroless と golang のダイジェストは、脆弱性の修正が出たときに PR で更新する。distroless の `nonroot` タグは更新されるので、ダイジェストを書き換えるときは取得日を記録する。
- **既知の脆弱性**: distroless の static はシェルもライブラリもほとんど持たない（Go のバイナリは静的）。中身の CA 証明書と tzdata は、更新のたびにダイジェストを上げる。
- **2026-12-01**: ランナーのイメージは、distroless の代わりに下の Alpine のパッケージで作る（2026-12-01 承認）。distroless は API のイメージだけになる。

### ランナーのイメージの root FS（2026-12-01 承認）

| もの | 版（固定） | ライセンス | 用途・使う場所 |
|---|---|---|---|
| `alpine:3.25.1`（Docker の公式イメージ） | `@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e`（タグ `3.25.1` のイメージの索引のダイジェスト。Dependabot の PR が示したものを、2026-12-23 に `docker buildx imagetools inspect` で確かめた。作成 2026-12-16） | 中身のパッケージは各々のライセンス | `Dockerfile` の `runner-rootfs` 段階（ビルドの環境だけ）。その apk で、対象のアーキテクチャのパッケージを、Alpine の鍵で署名を確かめて `/rootfs` に入れる。この段階のイメージ自体は、できるイメージに入らない |
| Alpine 3.25 main のパッケージ（できるランナーのイメージに入る） | 指定: `alpine-baselayout-data=3.8.0-r0`、`busybox=1.38.0-r13`、`ca-certificates-bundle=20261020-r0`、`git=2.56.1-r0`。依存で入るもの（2026-12-23、x86_64 と aarch64）: brotli-libs 1.2.1-r0、c-ares 1.34.9-r0、git-init-template 2.56.1-r0、libcrypto3・libssl3 3.5.10-r0、libcurl 8.24.0-r0、libexpat 2.11.0-r0、libidn2 2.3.8-r0、libpsl 0.21.5-r3、libunistring 1.4.2-r0、musl 1.2.6-r7、nghttp2-libs 1.71.0-r0、pcre2 10.49-r0、ssl_client 1.38.0-r13、zlib 1.4-r0、zstd-libs 1.6.0-r1 | git・busybox・ssl_client・alpine-baselayout-data は **GPL-2.0-only**、libidn2・libunistring は GPL-2.0-or-later または LGPL-3.0-or-later、zstd-libs は BSD-3-Clause または GPL-2.0-or-later、ほかは MIT、BSD-3-Clause、Apache-2.0、MPL-2.0、curl、Zlib など（2026-12-14 に `apk list -I` で確かめた。3.24 から変わっていない） | ランナーのイメージ（scratch の上）。terraform が git のモジュールの取得で使う git と、git が使うシェルと busybox のコマンド |

- **ライセンス**: statecairn のコードは git などを実行するだけで、リンクも改変もしないので、statecairn 自体のライセンス（Apache-2.0）には影響しない。できたイメージを第三者に配布すると、GPL のパッケージ（git、busybox など）の対応するソースの提供などの義務が生じる。**statecairn はイメージを配布せず、利用者が各自ビルドする**（2026-12-15 決定。[legal/image-licenses.md](legal/image-licenses.md)）。
- **サポート**: Alpine 3.25 の main は 2028-11-01 まで（Alpine「Releases」。2026-12-14 に確認。3.25.0 は 2026-12-03、3.25.1 は 2026-12-15 公開）。それまでに次の安定版に上げる。
- **既知の脆弱性（2026-12-23）**: Alpine の secdb（v3.25 main）で、指定と依存のうち git、busybox、openssl、musl、curl、nghttp2 を見た。どれも、secdb の最後の修正の版（git 2.56.1-r0、busybox 1.38.0-r13、openssl 3.5.10-r0、musl 1.2.6-r6、curl 8.24.0-r0、nghttp2 1.70.0-r0）と同じか新しい。busybox は r10〜r13 で CVE-2026-38753、CVE-2025-60876、CVE-2026-124747、CVE-2026-38755 を修正。ほかのパッケージは調べていない。（2026-12-01 の 3.24 のとき: git 2.54.1-r0 は CVE-2026-105437、-111760、-113408、-114466、-114467、-114469 を修正済み。比較のため調べた Debian 13 の git 2.47.3 には、この 6 件が未修正で残っていた）
- **更新の方針**: リポジトリに新しい版が出ると、固定した版が取得できなくなってビルドが失敗する。そのときは、新しい版を secdb で確かめ、`Dockerfile` と本表を同じ PR で更新する。busybox の版は、ビルドの環境の busybox（コマンドのリンクを作るのに使う）と一致させる。リポジトリには最新の版しか残らず、`alpine` イメージの busybox が古いことがあるので、`Dockerfile` はビルドの環境の busybox を固定した版に上げてから、両方の版を検査する。**2026-12-01**: busybox 1.37.0-r32（secdb: CVE-2026-140044）が出て r31 が取得できなくなり、ビルドが失敗したので r32 に更新した（同時に依存の libcrypto3・libssl3 も 3.5.9-r2 になった。secdb: CVE-2026-107493、CVE-2026-124709）。**2026-12-14**: Dependabot が `FROM` の行だけを 3.25.0 に上げた PRは、3.24 の版を固定したパッケージを 3.25 のリポジトリで選べず、ビルドが失敗した。そのため閉じ、`FROM` の行とパッケージの版を手で一緒に上げた。alpine の版を上げるときは、いつもこの形になる。**2026-12-17**: busybox 1.38.0-r10 が出て、x86_64 では r9 が取得できなくなり、ビルドが失敗したので r10 に更新した。このとき aarch64 にはまだ r9 しかなく（配布元のアーキテクチャごとのビルドのずれ）、arm64 のイメージは aarch64 に r10 が出るまで作れない。アーキテクチャごとに版を分けることはしない（コマンドのリンクを、ビルドの環境の busybox と同じ版で作る前提が崩れるため）。**2026-12-23**: 両方のアーキテクチャに r13 が出て r10 が取得できなくなったので、r13 に更新した（r11〜r13 は CVE-2025-60876、CVE-2026-124747、CVE-2026-38755 の修正）。同じ日に、Dependabot の PR で `FROM` の行を alpine 3.25.1 に上げた。固定したパッケージの版は 3.25.1 でも同じなので、`FROM` の行だけの変更でビルドできた（CI の kind と images で確かめた）。
- **確かめたこと（2026-12-01、手元）**: amd64 と arm64 のイメージがエミュレーションなしで作れる。読み取り専用の root FS と UID 65532 で、terraform 1.17.1 が公開の GitHub のリポジトリのモジュール（HTTPS 形式と SSH 形式）を取得して apply できる。認証のない非公開のリポジトリは、待たずに失敗する。
- **確かめたこと（2026-12-14、手元。3.25 に上げたとき）**: amd64 のランナーのイメージが作れ、UID 65532 で git 2.56.1 と busybox のシェルが動く。arm64 の root FS も作れる。terraform でモジュールを取得する確認は、CI の kind の結合テストに任せる。

### kind の検証環境だけで使うもの（2026-11-27 承認）

| もの | 版（固定） | ライセンス | 用途・使う場所 |
|---|---|---|---|
| `registry:3`（Docker の公式イメージ。中身は CNCF の distribution） | `@sha256:82f6ff4a7f982960c8aa51617fea3aabc485df6e55cce80d22deb1de36f1bc3c`（2026-11-27 に取得したタグ `3` のダイジェスト。distribution v3.1.2、土台は alpine 3.24、イメージの作成 2026-11-05） | Apache-2.0（distribution）。土台の alpine のパッケージは各々のライセンス | kind の検証環境のローカルのレジストリ（`deploy/verify/kind/create-cluster.sh`）。ランナーのイメージをダイジェストで指定するために要る（`kind load` で入れたイメージはダイジェストで指定できない。2026-11-27 に実機で確かめた）。手順は kind のドキュメント「Local Registry」のとおり。本番のイメージにも CI にも入らない |

- **既知の脆弱性（2026-11-27、`govulncheck -mode=binary` でイメージの中の `/bin/registry` を調べた）**: 23 件。中身の Go が 1.26.8 で、標準ライブラリ（`net/http`、`crypto/tls`、`crypto/x509`、`html/template` など。1.26.9〜1.26.11 で修正）の脆弱性が大半。ほかに `golang.org/x/net`、`golang.org/x/crypto`（GO-2026-5932）、`github.com/klauspost/compress`、`go.opentelemetry.io/otel`、`github.com/aws/aws-sdk-go`（S3 の暗号化クライアント。修正なし）。alpine のパッケージは調べていない。
- **影響の見積もり**: レジストリは手元の `127.0.0.1:5001` と、docker のネットワーク `kind`（kind のノード）からだけ届く。置くのは手元で作った statecairn のイメージだけで、外の利用者も、信頼できない入力もない。S3 の暗号化クライアントは使わない（ストレージは既定のファイルシステム）。
- **代わりの案（採らなかった）**: distribution を新しい Go で自分たちでビルドする（標準ライブラリの脆弱性はなくなるが、ビルドとその検証を持つことになる）。レジストリを使わない（`kind load` のイメージはダイジェストで指定できず、VAP の要件を満たせない）。
- **更新の方針**: 修正版の `registry:3` が出たら、ダイジェストを上げて同じ確認をやり直す。

### GitHub の webhook の入口（Cloudflare Tunnel）で使うもの（kind の検証環境: 2026-12-01 承認。k3s の実運用: 2026-12-05 承認）

| もの | 版（固定） | ライセンス | 用途・使う場所 |
|---|---|---|---|
| `cloudflare/cloudflared`（Docker Hub。発行者は cloudflare、Cloudflare のドキュメントの「Downloads」が案内するもの） | `@sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4`（2026-12-27 に取得したタグ `2026.12.2`（2026-12-17 公開）のダイジェスト。linux/amd64 と arm64。中身は Go 1.27.5 でビルドされた `cloudflared`、土台は distroless の base-debian13:nonroot、UID 65532） | Apache-2.0 | GitHub の webhook を届ける Cloudflare Tunnel。kind の検証環境（`deploy/verify/kind/overlay-webhook/cloudflared.yaml`）と、k3s の実運用（`deploy/k3s-github/cloudflared.yaml`。外向きの通信を NetworkPolicy で絞る）。どちらも `/webhooks/github` だけを API に転送し、同じダイジェストを使う。statecairn のイメージには入らない。CI はマニフェストを kind に当てるが、Pod はボリュームを待って止まるのでイメージは取得しない |

- **検証の方法**: Cloudflare は GitHub のリリースの本文に配布物の SHA-256 を載せているが、署名による検証の方法は公開していない。イメージはダイジェストで固定する。
- **既知の脆弱性（2026-12-27、`govulncheck` v1.11.0（DB は 2026-12-16 の更新）の `-mode=binary` で、イメージの中の `/usr/local/bin/cloudflared`（linux/amd64）を調べた）**: 呼び出しているものはなし。含まれるモジュールには 1 件ある（`github.com/gobwas/ws` v1.5.0 の GO-2026-7150。v1.6.0 で修正）が、該当するコードは使われていない。
- **`2026.12.0` からの主な変更**: Cloudflare との接続に TLS 1.3 が必須になった。起動時に `api.cftunnel.com` から接続の情報を取る機能が入った（Cloudflare 側で段階的に有効になる）。公開のアドレスへの HTTPS なので、`cloudflared-egress` の変更は要らない。
- **影響の見積もり**: webhook の転送（HTTP の POST）では WebSocket を使わない。Tunnel の規則は `/webhooks/github` 以外を 404 にする。
- **手元で使う `cloudflared`**（Tunnel を作る `login`・`create`・`route dns`）は、運用者が Cloudflare のドキュメントの「Downloads」から入手し、リリースの SHA-256 と照合する（[deploy/verify/kind/README.md](../deploy/verify/kind/README.md) §11.1）。リポジトリには入れない。
- **更新の方針**: 修正版が出たら、ダイジェストを上げて同じ確認をやり直す。
