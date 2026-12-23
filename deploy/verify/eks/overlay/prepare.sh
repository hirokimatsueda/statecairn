#!/bin/sh
# EKS 検証環境のオーバーレイの local/ を作る（
# README §3）。local/ には ARN、パスワード、証明書の鍵が入るのでコミットしない
# （.gitignore）。
#
#   ./prepare.sh <API のイメージ@sha256:…> <ランナーのイメージ@sha256:…>
#       local/ を作る（CA と証明書は、なければ作る）
#   ./prepare.sh --renew-runner-cert
#       同じ CA でランナー API の証明書を発行し直す（運用手順書 §9 の
#       「証明書の更新」）。続けて kubectl apply -k .
#
# 必要なもの: openssl（3.x）、terraform（../infra を apply 済み）。
# CONFIG_ENV にファイルを渡すと、terraform output の代わりに使う（kind での確認用）。
set -eu
# Git Bash で -subj "/CN=…" がパスに変換されないように。
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
umask 077
mkdir -p local

ca() {
	[ -f local/ca.key ] && return 0
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-keyout local/ca.key -out local/ca.crt -days 3 -subj "/CN=statecairn-verify-ca" \
		-addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
}

# issue <名前> <DNS 名>: CA で TLS のサーバー証明書を発行する（3日）。
issue() {
	printf 'basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:%s\n' "$2" >"local/$1.ext"
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-keyout "local/$1.key" -out "local/$1.csr" -subj "/CN=$2" 2>/dev/null
	openssl x509 -req -in "local/$1.csr" -CA local/ca.crt -CAkey local/ca.key \
		-set_serial "0x$(openssl rand -hex 16)" -days 3 -extfile "local/$1.ext" -out "local/$1.crt" 2>/dev/null
	rm -f "local/$1.csr" "local/$1.ext"
}

# fresh <ファイル>…: 残っている CA と証明書が、あと1日以上有効かを確かめる。
# CA と証明書は「なければ作る」ので、前回の確認の local/ が残っていると、
# 期限の切れたものをそのまま使ってしまう（2026-11-30 の確認で起きた）。
fresh() {
	for f in "$@"; do
		[ -f "local/$f" ] || continue
		openssl x509 -in "local/$f" -noout -checkend 86400 >/dev/null && continue
		echo "local/$f の期限が切れている（か1日以内に切れる）。local/ の ca.*、api.*、runner-api.* を消してから実行し直す（postgres.env と database.env は、動いている Postgres と合わせるため消さない）" >&2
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

if [ "${1:-}" = "--renew-runner-cert" ]; then
	[ -f local/ca.key ] || { echo "local/ca.key がない。先に通常の prepare.sh を実行する" >&2; exit 2; }
	fresh ca.crt
	issue runner-api statecairn-runner-api.statecairn.svc
	openssl x509 -in local/runner-api.crt -noout -serial -enddate
	exit 0
fi

[ $# -eq 2 ] || { sed -n '2,13p' "$0" >&2; exit 2; }
digest "$1"
digest "$2"
fresh ca.crt api.crt runner-api.crt

if [ -n "${CONFIG_ENV:-}" ]; then
	cp "$CONFIG_ENV" local/config.env
else
	terraform -chdir=../infra output -raw config_env >local/config.env
fi
printf '\nSTATECAIRN_RUNNER_IMAGE=%s\n' "$2" >>local/config.env
printf 'API_IMAGE=%s\n' "$1" >local/images.env

ca
[ -f local/api.crt ] || issue api localhost
[ -f local/runner-api.crt ] || issue runner-api statecairn-runner-api.statecairn.svc

# パスワードは最初の1回だけ作る（作り直すと、動いている Postgres と合わなくなる）。
db=postgres.statecairn-db.svc:5432/statecairn
if [ ! -f local/postgres.env ]; then
	pg=$(openssl rand -hex 24)
	migrate=$(openssl rand -hex 24)
	app=$(openssl rand -hex 24)
	# 版の登録（sync-tool-versions）のユーザー。
	toolsync=$(openssl rand -hex 24)
	printf 'POSTGRES_PASSWORD=%s\nMIGRATE_PASSWORD=%s\nAPP_PASSWORD=%s\nTOOLSYNC_PASSWORD=%s\n' "$pg" "$migrate" "$app" "$toolsync" >local/postgres.env
	# クラスタの中だけの通信で、Postgres は TLS を設定していない（検証用）。
	printf 'app-url=postgres://statecairn_api:%s@%s?sslmode=disable\nmigrate-url=postgres://statecairn_migrate:%s@%s?sslmode=disable\ntoolsync-url=postgres://statecairn_tools:%s@%s?sslmode=disable\n' \
		"$app" "$db" "$migrate" "$db" "$toolsync" "$db" >local/database.env
fi

echo "local/ を作った。次: kubectl apply -k $(pwd)"
