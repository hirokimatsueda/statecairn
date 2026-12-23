#!/bin/sh
# k3s のオーバーレイの local/ を作る。local/ には ARN、
# パスワード、証明書の鍵が入るのでコミットしない（.gitignore）。
#
#   TF_DIR=<構成> ./prepare.sh <API のイメージ@sha256:…> <ランナーのイメージ@sha256:…> <ホスト名か IP>
#  local/ を作る。<ホスト名か IP> は LAN の CLI と UI がつなぐ名前。
#       TF_DIR は deploy/terraform/example-k3s を写して apply した構成（出力
#       config_env を読む）。CONFIG_ENV にファイルを渡すと、その代わりに使う。
#   ./prepare.sh --renew-certs
#       同じ CA で API とランナー API の証明書を発行し直す。続けて kubectl apply -k .
#       と kubectl -n statecairn rollout restart deploy/statecairn-api（Secret の
#       名前は変わらないので、API は自分では読み直さない）。
#
# 2 回目からは、CA・パスワードは作り直さない（作り直すと、ランナーと CLI が
# 信頼する CA や、動いている Postgres と合わなくなる）。証明書は期限の 30 日
# 前から --renew-certs で発行し直す。
#
# 必要なもの: openssl（3.x）。terraform（CONFIG_ENV を渡さないとき）。
set -eu
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
umask 077
mkdir -p local

ca() {
	[ -f local/ca.key ] && return 0
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-keyout local/ca.key -out local/ca.crt -days 3650 -subj "/CN=statecairn-k3s-ca" \
		-addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
}

# issue <名前> <subjectAltName>: CA で TLS のサーバー証明書を発行する（397 日）。
issue() {
	printf 'basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName=%s\n' "$2" >"local/$1.ext"
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-keyout "local/$1.key" -out "local/$1.csr" -subj "/CN=$1" 2>/dev/null
	openssl x509 -req -in "local/$1.csr" -CA local/ca.crt -CAkey local/ca.key \
		-set_serial "0x$(openssl rand -hex 16)" -days 397 -extfile "local/$1.ext" -out "local/$1.crt" 2>/dev/null
	rm -f "local/$1.csr" "local/$1.ext"
}

# san <ホスト名か IP>: API の証明書の subjectAltName。localhost も入れる
# （kubectl port-forward で localhost:8443 からつなぐため）。
san() {
	case "$1" in
	*[!0-9.]*) printf 'DNS:%s,DNS:localhost' "$1" ;;
	*) printf 'IP:%s,DNS:localhost' "$1" ;;
	esac
}

# covers <ホスト名か IP>: local/api.crt の subjectAltName に入っているか。
covers() {
	case "$1" in
	*[!0-9.]*) openssl x509 -in local/api.crt -noout -checkhost "$1" ;;
	*) openssl x509 -in local/api.crt -noout -checkip "$1" ;;
	esac >/dev/null 2>&1
}

# fresh <ファイル>…: 証明書があと 30 日以上有効かを確かめる。
fresh() {
	for f in "$@"; do
		[ -f "local/$f" ] || continue
		openssl x509 -in "local/$f" -noout -checkend 2592000 >/dev/null && continue
		echo "local/$f の期限が 30 日以内に切れる。./prepare.sh --renew-certs で発行し直す（CA なら、ランナーと CLI が信頼する CA ごと入れ替える）" >&2
		exit 2
	done
}

digest() {
	case "$1" in
	*@sha256:*) ;;
	*)
		echo "イメージはダイジェストで指定する（…@sha256:…）: $1" >&2
		exit 2
		;;
	esac
}

if [ "${1:-}" = "--renew-certs" ]; then
	[ -f local/ca.key ] && [ -f local/host ] || { echo "local/ がない。先に通常の prepare.sh を実行する" >&2; exit 2; }
	fresh ca.crt
	issue api "$(san "$(cat local/host)")"
	issue runner-api DNS:statecairn-runner-api.statecairn.svc
	openssl x509 -in local/api.crt -noout -enddate
	exit 0
fi

[ $# -eq 3 ] || { sed -n '2,18p' "$(basename "$0")" >&2; exit 2; }
digest "$1"
digest "$2"
host=$3
case "$host" in
"" | *[!A-Za-z0-9.-]*)
	echo "ホスト名か IPv4 のアドレスを渡す: $host" >&2
	exit 2
	;;
esac
fresh ca.crt api.crt runner-api.crt

if [ -n "${CONFIG_ENV:-}" ]; then
	aws=$(cat "$CONFIG_ENV")
else
	[ -n "${TF_DIR:-}" ] || { echo "TF_DIR（deploy/terraform/example-k3s を写して apply した構成）か CONFIG_ENV を渡す" >&2; exit 2; }
	aws=$(terraform -chdir="$TF_DIR" output -raw config_env)
fi
case "$aws" in
*AWS_ROLE_ARN=*STATECAIRN_RUNNER_ROLE_ARN_PREFIX=*) ;;
*AWS_ROLE_ARN=*) echo "config_env に STATECAIRN_RUNNER_ROLE_ARN_PREFIX がない" >&2; exit 2 ;;
*) echo "config_env に AWS_ROLE_ARN がない（statecairn モジュールを kubernetes_auth = \"oidc\" で apply したか）" >&2; exit 2 ;;
esac
# DB のバックアップ（backup.yaml）の置き場とロール。
case "$aws" in
*STATECAIRN_BACKUP_BUCKET=*STATECAIRN_BACKUP_ROLE_ARN=* | *STATECAIRN_BACKUP_ROLE_ARN=*STATECAIRN_BACKUP_BUCKET=*) ;;
*) echo "config_env に STATECAIRN_BACKUP_BUCKET と STATECAIRN_BACKUP_ROLE_ARN がない（新しい statecairn モジュールと example-k3s で apply し直す）" >&2; exit 2 ;;
esac
{
	printf '%s\n' "$aws"
	printf 'STATECAIRN_PUBLIC_URL=https://%s:30443\n' "$host"
	printf 'STATECAIRN_RUNNER_IMAGE=%s\n' "$2"
} >local/config.env
printf 'API_IMAGE=%s\n' "$1" >local/images.env
printf '%s' "$host" >local/host

ca
# 前に別のホスト名で作った証明書を使い続けない（CLI の TLS の検証が失敗する）。
if [ ! -f local/api.crt ]; then
	issue api "$(san "$host")"
elif ! covers "$host"; then
	issue api "$(san "$host")"
	echo "local/api.crt に $host が入っていなかったので、同じ CA で発行し直した。apply の後に kubectl -n statecairn rollout restart deploy/statecairn-api" >&2
fi
[ -f local/runner-api.crt ] || issue runner-api DNS:statecairn-runner-api.statecairn.svc

# パスワードは最初の1回だけ作る（作り直すと、動いている Postgres と合わなくなる）。
db=postgres.statecairn-db.svc:5432/statecairn
#
# - toolsync: 版の登録（sync-tool-versions）のユーザー。
# - backup: DB のバックアップの読み取り専用のユーザー（backup.yaml）。
#   ユーザーは up.sh が作る。
# - migrate-password: 戻すジョブ（deploy/backup/restore-k3s.yaml）が
#   pg_restore に使う statecairn_migrate のパスワード。
# backup と migrate-password は libpq の環境変数で渡すので、接続文字列では
# なくパスワードだけを置く。
if [ ! -f local/postgres.env ]; then
	pg=$(openssl rand -hex 24)
	migrate=$(openssl rand -hex 24)
	app=$(openssl rand -hex 24)
	toolsync=$(openssl rand -hex 24)
	backup=$(openssl rand -hex 24)
	printf 'POSTGRES_PASSWORD=%s\nMIGRATE_PASSWORD=%s\nAPP_PASSWORD=%s\nTOOLSYNC_PASSWORD=%s\nBACKUP_PASSWORD=%s\n' \
		"$pg" "$migrate" "$app" "$toolsync" "$backup" >local/postgres.env
	# 1 ノードのクラスタの中だけの通信で、Postgres は TLS を設定していない。
	printf 'app-url=postgres://statecairn_api:%s@%s?sslmode=disable\nmigrate-url=postgres://statecairn_migrate:%s@%s?sslmode=disable\ntoolsync-url=postgres://statecairn_tools:%s@%s?sslmode=disable\nbackup-password=%s\nmigrate-password=%s\n' \
		"$app" "$db" "$migrate" "$db" "$toolsync" "$db" "$backup" "$migrate" >local/database.env
fi

echo "local/ を作った。次: kubectl apply -k $(pwd)（動いている API の証明書を入れ替えたときは、続けて rollout restart）"
