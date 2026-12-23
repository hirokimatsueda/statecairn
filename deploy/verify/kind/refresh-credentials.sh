#!/bin/sh
# kind の API に渡す AWS の一時的な認証情報を作り直す（
# README §5）。../aws-int の kind 用のロールを aws sts assume-role し、その
# Credentials を Secret statecairn-kind-aws に入れる。credbridge は要求のたびに
# 読み直すので、API の再起動は要らない（Secret の反映に1分ほどかかる）。
#
#   ./refresh-credentials.sh
#
# 有効期限は1時間。切れたら、もう一度実行する。
#
# 必要なもの: aws CLI v2（kind 用のロールを引き受けられる認証情報。IAM Identity
# Center なら aws sso login の後）、kubectl、terraform（ROLE_ARN を渡さないとき）。
# 環境変数: KIND_CLUSTER（既定 statecairn）、ROLE_ARN（既定は aws-int の出力
# kind_role_arn）。
set -eu
cd "$(dirname "$0")"
# Windows の Git Bash では、kubectl（Windows のプログラム）に渡すパスを Windows の
# 形に直す。
native() { if command -v cygpath >/dev/null 2>&1; then cygpath -w "$1"; else printf '%s' "$1"; fi; }
KIND_CLUSTER=${KIND_CLUSTER:-statecairn}
ROLE_ARN=${ROLE_ARN:-$(terraform -chdir=../aws-int output -raw kind_role_arn)}
[ -n "$ROLE_ARN" ] || {
	echo "ロールの ARN が空。../aws-int を -var kind_role=true で apply したか確かめる" >&2
	exit 2
}

umask 077
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# 認証情報は端末にも引数にも出さず、ファイルにだけ書く。
aws sts assume-role --role-arn "$ROLE_ARN" --role-session-name statecairn-kind \
	--duration-seconds 3600 --query Credentials --output json >"$tmp/credentials.json"
kubectl --context "kind-${KIND_CLUSTER}" -n statecairn create secret generic statecairn-kind-aws \
	--from-file=credentials.json="$(native "$tmp/credentials.json")" --dry-run=client -o yaml |
	kubectl --context "kind-${KIND_CLUSTER}" apply -f - >/dev/null
echo "認証情報を更新した（有効期限は1時間）。"
