#!/bin/sh
# API とランナーのイメージをビルドする。
# statecairn はイメージを配布しないので、利用者はこのスクリプトで
# 各自ビルドする（docs/legal/image-licenses.md §1）。CI
# （.github/workflows/images.yml）も同じスクリプトを使うので、同じコミット
# からは同じダイジェストになる。
#
#   SOURCE_URL=<URL> [OCI_NAME=<名前>] ./build.sh <api|runner> <コミット> oci <ファイル> [<版>]
#       OCI 形式のアーカイブに書き出す（push しない）。<ファイル> は
#       リポジトリの最上位からの相対か、絶対のパス。
#   SOURCE_URL=<URL> ./build.sh <api|runner> <コミット> push <参照> [<版>]
#       <参照>（自分のレジストリの …/statecairn-api:v0.3.0 など）に push する。
#
# どちらも、標準出力の最後の行にイメージ（amd64 と arm64 の index）の
# ダイジェストを出す。SOURCE_URL はラベル org.opencontainers.image.source
# の値（https://github.com/hirokimatsueda/statecairn）。<版> を渡すとラベル
# org.opencontainers.image.version に入る。OCI_NAME（statecairn.local/
# statecairn-runner:v0.3.0 など）は、アーカイブの index.json に名前として
# 書く。k3s は名前のないアーカイブを取り込まない（docs/operations/k3s.md
# §4）。名前は index.json だけに入り、ダイジェストは変わらない（2026-12-15
# に観測）。
#
# 同じダイジェストにするための条件:
# - ビルドの材料は、作業ツリーではなく git archive でコミットから取り出す
#   （改行の変換や、コミットしていないファイルの混入を避ける）。
# - BuildKit は、版とダイジェストを固定したイメージを docker-container
#   ドライバで動かす（Docker Engine に組み込まれた BuildKit の版に左右され
#   ない）。
# - 時刻はコミットの時刻（SOURCE_DATE_EPOCH と rewrite-timestamp）。来歴の
#   情報（provenance）はビルドごとに変わるので付けない。
# - キャッシュを使わない。rewrite-timestamp は SOURCE_DATE_EPOCH より新しい
#   時刻だけを丸めるので、前のコミット（より古い時刻）のビルドの層を
#   再利用すると、その時刻が残る（2026-12-10 に観測）。
#
# 必要なもの: git、Docker（buildx）。
set -eu

# BuildKit のイメージ（Dependabot の対象外なので、月 1 回、手で新しい版を
# 確かめて更新する）。
buildkit=moby/buildkit:v0.34.2@sha256:c5f8862f52499773af85bc07695b2379ef08e8002352b0df2c4864c91d78dabe
builder=statecairn-release

usage() {
	echo "usage: SOURCE_URL=<URL> [OCI_NAME=<name>] $0 <api|runner> <commit> oci <file> [<version>]" >&2
	echo "       SOURCE_URL=<URL> $0 <api|runner> <commit> push <ref> [<version>]" >&2
	exit 2
}

[ $# -eq 4 ] || [ $# -eq 5 ] || usage
target=$1 commit=$2 mode=$3 dest=$4 version=${5:-}
case "$target" in api | runner) ;; *) usage ;; esac
case "$mode" in oci | push) ;; *) usage ;; esac
: "${SOURCE_URL:?SOURCE_URL is required}"
case "$SOURCE_URL" in https://*) ;; *) echo "SOURCE_URL must be an https URL" >&2; exit 2 ;; esac
oci_name=${OCI_NAME:-}
if [ -n "$oci_name" ]; then
	[ "$mode" = oci ] || { echo "OCI_NAME is only for oci" >&2; exit 2; }
	# It goes into the --output option list, which commas separate.
	case "$oci_name" in
	*[!a-z0-9._/:-]* | [!a-z0-9]*) echo "OCI_NAME must be a lowercase image name such as statecairn.local/statecairn-runner:v0.3.0" >&2; exit 2 ;;
	esac
fi

cd "$(dirname "$0")/../.."
rev=$(git rev-parse --verify "$commit^{commit}")
SOURCE_DATE_EPOCH=$(git show -s --format=%ct "$rev")
export SOURCE_DATE_EPOCH

if ! docker buildx inspect "$builder" >/dev/null 2>&1; then
	docker buildx create --name "$builder" --driver docker-container --driver-opt "image=$buildkit" >/dev/null
fi
# A builder made earlier with another BuildKit image would build
# differently.
if ! docker buildx inspect "$builder" | grep -Fq "image=\"$buildkit\""; then
	echo "the builder $builder does not use $buildkit; remove it with docker buildx rm $builder" >&2
	exit 1
fi

# The output's options: OCI media types for both, so that the archive and
# the pushed image have the same digest.
opts="oci-mediatypes=true,rewrite-timestamp=true"
if [ "$mode" = oci ]; then
	output="type=oci,dest=$dest,$opts"
	if [ -n "$oci_name" ]; then
		output="$output,name=$oci_name"
	fi
else
	output="type=image,name=$dest,push=true,$opts"
fi

meta=$(mktemp)
trap 'rm -f "$meta"' EXIT
set -- --label "org.opencontainers.image.source=$SOURCE_URL" --label "org.opencontainers.image.revision=$rev"
if [ -n "$version" ]; then
	set -- "$@" --label "org.opencontainers.image.version=$version"
fi
git -c core.autocrlf=false archive --format=tar "$rev" |
	docker buildx build --builder "$builder" --no-cache --platform linux/amd64,linux/arm64 --target "$target" \
		--provenance=false --build-arg SOURCE_DATE_EPOCH "$@" \
		--metadata-file "$meta" --output "$output" - >&2

digest=$(sed -n 's/.*"containerimage.digest": *"\(sha256:[0-9a-f]\{64\}\)".*/\1/p' "$meta")
if [ -z "$digest" ]; then
	echo "the build's metadata has no digest" >&2
	exit 1
fi
echo "$digest"
