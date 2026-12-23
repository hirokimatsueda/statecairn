#!/bin/sh
# k3s の statecairn に管理コマンドを実行する。
#
#   deploy/k3s/admin.sh <statecairn-api の管理コマンド> [引数…]
#       例: deploy/k3s/admin.sh bootstrap -organization <名前> -tfrc <ファイル>
#           （-tfrc に -hostname を付けなければ、prepare.sh に渡したホスト名:30443）
#   deploy/k3s/admin.sh runner-setup -workspace ws-…
#       ランナーの ServiceAccount（plan と apply）を作り、Terraform の構成に
#       貼る module のブロックを出力する（IAM のロールは自分で apply する）。
#
# DB への port-forward を裏で張り（Postgres を LAN に出さない）、local/database.env
# の接続文字列をそこへ向けて statecairn-api を動かし、終わったら閉じる。
# statecairn-api は、STATECAIRN_API にバイナリを渡さなければ、このリポジトリから
# go build する（Go が要る）。手元のポートは STATECAIRN_ADMIN_DB_PORT（既定 15432）。
# GitHub の管理コマンドには、App の設定（STATECAIRN_GITHUB_CLIENT_ID、
# STATECAIRN_GITHUB_PRIVATE_KEY_FILE）を環境変数で渡す（運用手順書 k3s.md §5.1）。
#
# 接続文字列とパスワードは表示しない。kubectl の接続先は、いまのコンテキスト
# （ノードが 1 つでなければ止まる。context.sh）。
set -eu
here=$(cd "$(dirname "$0")" && pwd)
[ $# -ge 1 ] || { sed -n '2,17p' "$0" >&2; exit 2; }
[ -f "$here/local/database.env" ] || { echo "$here/local/database.env がない。先に prepare.sh を実行する" >&2; exit 2; }
port=${STATECAIRN_ADMIN_DB_PORT:-15432}
case "$port" in
"" | *[!0-9]*) echo "STATECAIRN_ADMIN_DB_PORT は数: $port" >&2; exit 2 ;;
esac
. "$here/context.sh"

tmp=$(mktemp -d)
pf=
cleanup() {
	[ -z "$pf" ] || kill "$pf" 2>/dev/null || true
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if [ -n "${STATECAIRN_API:-}" ]; then
	api=$STATECAIRN_API
else
	api="$tmp/statecairn-api$(go env GOEXE)"
	(cd "$here/../.." && go build -o "$api" ./cmd/statecairn-api)
fi

MSYS_NO_PATHCONV=1 kubectl -n statecairn-db port-forward svc/postgres "$port:5432" >"$tmp/pf.log" 2>&1 &
pf=$!
i=0
until grep -q '^Forwarding from' "$tmp/pf.log"; do
	if ! kill -0 "$pf" 2>/dev/null || [ "$i" -ge 15 ]; then
		echo "port-forward が始まらない:" >&2
		cat "$tmp/pf.log" >&2
		exit 1
	fi
	i=$((i + 1))
	sleep 1
done

STATECAIRN_DATABASE_URL=$(sed -n 's/^app-url=//p' "$here/local/database.env" |
	sed "s/@postgres\.statecairn-db\.svc:5432\//@localhost:$port\//")
case "$STATECAIRN_DATABASE_URL" in
*@localhost:"$port"/*) ;;
*) echo "local/database.env の app-url の形が違う" >&2; exit 1 ;;
esac
export STATECAIRN_DATABASE_URL

if [ "$1" = runner-setup ]; then
	shift
	"$api" runner-service-accounts "$@" >"$tmp/sa"
	plan=$(awk '$2 == "plan" { print $3 }' "$tmp/sa")
	apply=$(awk '$2 == "apply" { print $3 }' "$tmp/sa")
	[ -n "$plan" ] && [ -n "$apply" ] || { cat "$tmp/sa" >&2; echo "ServiceAccount の名前が読めない" >&2; exit 1; }
	for sa in "$plan" "$apply"; do
		kubectl -n statecairn-runners create serviceaccount "$sa" --dry-run=client -o yaml | kubectl apply -f -
	done
	name=$(printf '%s' "${plan%-plan}" | tr '-' '_')
	cat <<EOF

# Terraform の構成（deploy/terraform/example-k3s を写したもの）に貼り、
# ポリシーを書いて apply する。
module "runner_${name}" {
  source = "../runner-roles"

  kubernetes_auth       = "oidc"
  oidc                  = module.statecairn.oidc
  role_name_prefix      = local.runner_role_name_prefix
  plan_service_account  = "${plan}"
  apply_service_account = "${apply}"
  plan_policy_json      = data.aws_iam_policy_document.${name}_plan.json  # 読み取りだけ
  apply_policy_json     = data.aws_iam_policy_document.${name}_apply.json

  statecairn_kms_key_arns = values(module.statecairn.kms_key_arns)
  statecairn_bucket_arns  = values(module.statecairn.bucket_arns)
}
EOF
	exit 0
fi

if [ "$1" = bootstrap ]; then
	tfrc=no hostname=no
	for a in "$@"; do
		case "$a" in
		-tfrc | --tfrc | -tfrc=* | --tfrc=*) tfrc=yes ;;
		-hostname | --hostname | -hostname=* | --hostname=*) hostname=yes ;;
		esac
	done
	if [ "$tfrc" = yes ] && [ "$hostname" = no ]; then
		set -- "$@" -hostname "$(cat "$here/local/host"):30443"
	fi
fi
"$api" "$@"
