#!/bin/sh
# kind の検証環境のオーバーレイの local/ を作る（
# README §4）。local/ にはパスワード、証明書の鍵、credbridge のトークンが入るので
# コミットしない（.gitignore）。
#
#   ./prepare.sh
#
# 先に ../build-images.sh を実行して local/images.env を作っておく。
# AWS の設定は ../../aws-int の出力 kind_config_env から読む（-var kind_role=true で
# apply 済みのこと）。CONFIG_ENV にファイルを渡すと、その代わりに使う。
# HOST_PORT（既定 18443）は ../create-cluster.sh と同じにする。
#
# 2回目からは、CA・証明書・パスワード・トークンは作り直さない（config.env だけを
# 書き直す）。作り直すときは local/ を消す。CA と証明書（7日）の期限が1日を
# 切っていたら止まる。
#
# 必要なもの: openssl（3.x）。terraform（CONFIG_ENV を渡さないとき）。
set -eu
# Git Bash で -subj "/CN=…" がパスに変換されないように。
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
umask 077
mkdir -p local
HOST_PORT=${HOST_PORT:-18443}

[ -f local/images.env ] || {
	echo "local/images.env がない。先に ../build-images.sh を実行する" >&2
	exit 2
}

ca() {
	[ -f local/ca.key ] && return 0
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-keyout local/ca.key -out local/ca.crt -days 7 -subj "/CN=statecairn-kind-ca" \
		-addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
}

issue() { # <ファイル名> <SAN>
	printf 'basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=serverAuth\nsubjectAltName=%s\n' "$2" >"local/$1.ext"
	openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
		-keyout "local/$1.key" -out "local/$1.csr" -subj "/CN=$1" 2>/dev/null
	openssl x509 -req -in "local/$1.csr" -CA local/ca.crt -CAkey local/ca.key \
		-set_serial "0x$(openssl rand -hex 16)" -days 7 -extfile "local/$1.ext" -out "local/$1.crt" 2>/dev/null
	rm -f "local/$1.csr" "local/$1.ext"
}

# 残っている CA と証明書が、あと1日以上有効かを確かめる（作り直さないので、
# 期限の切れたものをそのまま使ってしまうのを防ぐ）。
for f in ca.crt api.crt runner-api.crt; do
	[ -f "local/$f" ] || continue
	openssl x509 -in "local/$f" -noout -checkend 86400 >/dev/null && continue
	echo "local/$f の期限が切れている（か1日以内に切れる）。local/ の ca.*、api.*、runner-api.* を消してから実行し直し、deploy.sh で適用し直す（postgres.env は、動いている Postgres と合わせるため消さない）" >&2
	exit 2
done

ca
[ -f local/api.crt ] || issue api "DNS:localhost,IP:127.0.0.1"
[ -f local/runner-api.crt ] || issue runner-api "DNS:statecairn-runner-api.statecairn.svc"

db=postgres.statecairn-db.svc:5432/statecairn
if [ ! -f local/postgres.env ]; then
	pg=$(openssl rand -hex 24)
	migrate=$(openssl rand -hex 24)
	app=$(openssl rand -hex 24)
	# 版の登録（sync-tool-versions）のユーザー。
	toolsync=$(openssl rand -hex 24)
	printf 'POSTGRES_PASSWORD=%s\nMIGRATE_PASSWORD=%s\nAPP_PASSWORD=%s\nTOOLSYNC_PASSWORD=%s\n' "$pg" "$migrate" "$app" "$toolsync" >local/postgres.env
	printf 'app-url=postgres://statecairn_api:%s@%s?sslmode=disable\nmigrate-url=postgres://statecairn_migrate:%s@%s?sslmode=disable\ntoolsync-url=postgres://statecairn_tools:%s@%s?sslmode=disable\n' \
		"$app" "$db" "$migrate" "$db" "$toolsync" "$db" >local/database.env
fi

# 改行を付けない（API はトークンのファイルに改行があると拒否する）。
[ -f local/credbridge-token ] || printf '%s' "$(openssl rand -hex 32)" >local/credbridge-token

if [ -n "${CONFIG_ENV:-}" ]; then
	aws=$(cat "$CONFIG_ENV")
else
	aws=$(terraform -chdir=../../aws-int output -raw kind_config_env)
fi
[ -n "$aws" ] || {
	echo "AWS の設定が空。../../aws-int を -var kind_role=true で apply したか確かめる" >&2
	exit 2
}
runner=$(sed -n 's/^RUNNER_IMAGE=//p' local/images.env)
{
	printf '%s\n' "$aws"
	printf 'STATECAIRN_PUBLIC_URL=https://localhost:%s\n' "$HOST_PORT"
	printf 'STATECAIRN_TLS_CERT_FILE=/etc/statecairn/api-tls/tls.crt\nSTATECAIRN_TLS_KEY_FILE=/etc/statecairn/api-tls/tls.key\n'
	# 雛形の値を消す: 監査ログの書き出しはしない、前段のプロキシはない。
	printf 'STATECAIRN_AUDIT_BUCKET=\nSTATECAIRN_TRUSTED_PROXY_CIDRS=\n'
	printf 'STATECAIRN_RUNNER_IMAGE=%s\n' "$runner"
} >local/config.env

echo "local/ を作った。次: ../deploy.sh"
