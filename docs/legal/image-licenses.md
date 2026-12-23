# コンテナイメージを配布しない決定と、イメージの中身のライセンス

- **これは法的助言ではない。** 一次資料（ライセンスの本文、イメージの中身）を読んで整理したエンジニアリング上のメモである。
- 関連: [dependencies.md](../dependencies.md)「コンテナイメージ」、[terraform-license.md](terraform-license.md)

凡例: **[事実]** は一次資料で確かめたこと、**[設計]** は statecairn の決定、**[要確認]** はまだ確かめていないこと。

---

## 1. 決定

- **[設計]** statecairn は、API とランナーのコンテナイメージを配布しない。配るのはソース（Apache-2.0）と `Dockerfile` とビルドのスクリプト（`deploy/release/build.sh`）だけ。利用者は、それぞれイメージをビルドして、自分のレジストリ（EKS なら ECR など）か k3s のノードに置く。
- **[設計]** CI は、これまでどおり push せずにビルドして、`Dockerfile` が壊れていないことを確かめる。イメージをレジストリに push しない。開発者の検証も、利用者と同じ手元のビルドで行う。
- **[設計]** ビルド済みのバイナリも、リリースに添付しない。リリースはタグとソースだけ。

### 1.1 理由

1. **配布に伴うライセンスの義務を負わない。** §3 の義務（GPL・LGPL・MPL の対応するソースの提供、ライセンスの本文・著作権の表示・NOTICE を渡すこと）は、どれもイメージやバイナリを配布するときに生じる。利用者が自分でビルドするとき、イメージの中身は Alpine、Debian、Go のモジュールの配布元から利用者が直接取得する。statecairn が配るのは自分のソースだけになる。この判断の当否を法務に確認できる立場にないので、判断が要る範囲そのものを無くす。
2. **更新し続けられないイメージを公開しない。** 公開したイメージは、git、busybox、openssl などの修正が出るたびに再ビルドが要る。更新が止まったイメージが配布元に残ると、利用者は古いものを使い続ける。各自のビルドでは、更新は `Dockerfile` の版を上げた新しいタグで取り込む。急ぐ利用者は、自分で版を上げてビルドできる（`Dockerfile` は版を固定しているので、同じタグを再ビルドしても更新は入らない）。
3. **pull に静的な秘密が要らない。** 非公開のレジストリから pull するには、そのトークンをクラスタに置く必要がある。各自のビルドなら、EKS では自分のレジストリ（ECR など）から pull でき、k3s ではイメージをノードに直接取り込める（[operations/k3s.md](../operations/k3s.md) §4）。
4. **検証の経路が 1 つになる。** 開発者が利用者と同じ手元のビルドで検証するので、利用者の経路を毎回確かめることになる。

### 1.2 失うもの

- 導入の手間が 1 段増える（ビルドして置く）。`build.sh` は手元でも CI と同じダイジェストを作れるので、手順は数行で書ける。

### 1.3 将来イメージを配布するなら

- §3 の義務を満たしてから配る（たとえば、リリースごとに対応するソースを添付する、イメージに `/licenses/` を置く）。

## 2. 中身（2026-12-14 に確かめた。将来の配布の検討のための記録）

### 2.1 ランナーのイメージ

- **[事実]** 土台はない（`FROM scratch`）。Alpine 3.25 の main のパッケージを、`Dockerfile` と同じ `apk add --root` で入れて、`apk list -I` で確かめた。amd64（x86_64）と arm64（aarch64）で同じ 20 個。

| パッケージ（元のソース） | 版 | ライセンス（apk の表示） |
|---|---|---|
| alpine-baselayout-data（alpine-baselayout） | 3.8.0-r0 | GPL-2.0-only |
| busybox、ssl_client（busybox） | 1.38.0-r9 | GPL-2.0-only |
| git、git-init-template（git） | 2.56.1-r0 | GPL-2.0-only |
| libidn2 | 2.3.8-r0 | GPL-2.0-or-later OR LGPL-3.0-or-later |
| libunistring | 1.4.2-r0 | GPL-2.0-or-later OR LGPL-3.0-or-later |
| zstd-libs（zstd） | 1.6.0-r1 | BSD-3-Clause OR GPL-2.0-or-later |
| ca-certificates-bundle（ca-certificates） | 20261020-r0 | MPL-2.0 AND MIT |
| libcrypto3、libssl3（openssl） | 3.5.10-r0 | Apache-2.0 |
| libcurl（curl） | 8.23.0-r0 | curl |
| brotli-libs（brotli） | 1.2.1-r0 | MIT |
| c-ares | 1.34.9-r0 | MIT |
| libexpat（expat） | 2.11.0-r0 | MIT |
| libpsl | 0.21.5-r3 | MIT |
| musl | 1.2.6-r7 | MIT |
| nghttp2-libs（nghttp2） | 1.71.0-r0 | MIT |
| pcre2 | 10.49-r0 | BSD-3-Clause |
| zlib | 1.4-r0 | Zlib |

- **[事実]** イメージに、ライセンスの本文や著作権の表示のファイルはない（`/usr/share/licenses`、`/usr/share/doc` がない）。
- **[事実]** `statecairn-runner` は、Go の標準ライブラリだけでできている（`go version -m` に依存のモジュールが出ない）。

### 2.2 API のイメージ

- **[事実]** 土台は `gcr.io/distroless/static-debian12:nonroot`（dependencies.md のダイジェスト）。Debian 12 のパッケージが 5 つ入っている（`/var/lib/dpkg/status.d`）: base-files 12.4+deb12u15（GPL）、netbase 6.4（GPL-2）、ca-certificates 20250419~deb12u1（MPL-2.0 ほか）、media-types 10.0.0（ad-hoc）、tzdata 2026b-0+deb12u1（public-domain）。ライセンスは各パッケージの `/usr/share/doc/<パッケージ>/copyright` による。
- **[事実]** 土台は、各パッケージの `copyright` と `/usr/share/common-licenses/` を含んでいる。ソースは含まない。
- **[事実]** `statecairn-api` には、次の Go のモジュールが静的にリンクされている（`go version -m`）。Go の標準ライブラリ（BSD-3-Clause と `PATENTS`）、`aws-sdk-go-v2` とその 12 のモジュール（Apache-2.0。`NOTICE.txt` あり）、`smithy-go`（Apache-2.0。`NOTICE` あり）、pgx とその 3 つのモジュール（MIT）、`ProtonMail/go-crypto`・`cloudflare/circl`・`golang.org/x/*`（BSD-3-Clause）。
- **[事実]** どちらのイメージにも、statecairn の `LICENSE` は入っていない。

## 3. 配布すると生じる義務（ライセンスの本文から）

一次資料: GPL-2.0、MPL-2.0、Apache-2.0、BSD の本文は distroless のイメージの `/usr/share/common-licenses/` で読んだ（gnu.org は 2026-12-14 に読めなかった）。MIT は pgx の `LICENSE`。

- **[事実]** GPL-2.0 §1・§3（git、busybox、alpine-baselayout、base-files、netbase）: ライセンスの写しを渡し、実行形式に (a) 対応するソースを添えるか、(b) 3 年間有効な書面の申し出を添えるか、(c) 受け取った申し出の情報を添える。(c) は非営利の配布で、(b) の申し出とともに受け取った場合に限る。決まった場所から複製させるときは、同じ場所からソースを複製できるようにすればよい。
- **[事実]** LGPL-3.0 / GPL-2.0 の選択（libidn2、libunistring）: どちらでも、ソースを入手できるようにする義務がある。
- **[事実]** MPL-2.0 §3.2(a)（ca-certificates）: 実行形式で配るときは、ソースの形でも入手できるようにし、その方法を知らせる。
- **[事実]** Apache-2.0 §4(a)(d)、MIT、BSD-3-Clause 第 2 項: ライセンスの本文と著作権の表示（Apache-2.0 では NOTICE も）を、配る物と一緒に渡す。
- **[要確認]** curl と Zlib の条件（本文を読んでいない）。FSF の GPL FAQ の、ソースとバイナリを別のサイトに置く場合の項目（読めなかった）。配布を検討するときに確かめる。
