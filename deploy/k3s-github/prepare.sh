#!/bin/sh
# k3s の GitHub App のオーバーレイの local/ を作る。
# local/ にはホスト名と webhook のシークレットが入るのでコミットしない（.gitignore）。
#
#   ./prepare.sh <Tunnel の ID> <webhook のホスト名> <GitHub App の Client ID> <許す Organization（login:id）>
#
# <Tunnel の ID> は cloudflared tunnel create が出す UUID、<webhook のホスト名> は
# cloudflared tunnel route dns で Tunnel に向けた名前。<許す Organization> は
# STATECAIRN_GITHUB_ALLOWED_ORGS の値（運用手順書 github-app.md）。先に ../k3s/prepare.sh
# を実行しておく（CA を使う）。
#
# webhook のシークレットは、なければ作る（local/webhook-secret）。その中身を
# 運用者が GitHub App の Webhook の Secret に貼る（このスクリプトは表示しない）。
# 作り直すときは local/webhook-secret を消す。
set -eu
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
[ $# -eq 4 ] || { sed -n '2,14p' "$(basename "$0")" >&2; exit 2; }
tunnel=$1 host=$2 client_id=$3 orgs=$4
echo "$tunnel" | grep -Eq '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' || {
	echo "Tunnel の ID は UUID（cloudflared tunnel list の ID）: $tunnel" >&2
	exit 2
}
echo "$host" | grep -Eq '^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$' || {
	echo "ホスト名の形が違う: $host" >&2
	exit 2
}
echo "$client_id" | grep -Eq '^[A-Za-z0-9.]+$' || {
	echo "Client ID の形が違う: $client_id" >&2
	exit 2
}
echo "$orgs" | grep -Eq '^[A-Za-z0-9-]+:[0-9]+(,[A-Za-z0-9-]+:[0-9]+)*$' || {
	echo "許す Organization は login:id（複数はカンマ区切り）: $orgs" >&2
	exit 2
}
[ -f ../k3s/local/ca.crt ] || {
	echo "../k3s/local/ca.crt がない。先に ../k3s/prepare.sh を実行する" >&2
	exit 2
}

umask 077
mkdir -p local
cp ../k3s/local/ca.crt local/ca.crt
# 改行を付けない（GitHub の画面に貼る値と、API が読むファイルを同じにする）。
[ -s local/webhook-secret ] || printf '%s' "$(openssl rand -hex 32)" >local/webhook-secret

cat >local/github.env <<EOF
STATECAIRN_GITHUB_CLIENT_ID=$client_id
STATECAIRN_GITHUB_CLIENT_SECRET_FILE=/etc/statecairn/github/client-secret
STATECAIRN_GITHUB_PRIVATE_KEY_FILE=/etc/statecairn/github/private-key.pem
STATECAIRN_GITHUB_ALLOWED_ORGS=$orgs
STATECAIRN_GITHUB_WEBHOOK_SECRET_FILE=/etc/statecairn/github-webhook/webhook-secret
EOF
# Project 用の App（運用手順書 github-app.md §7）。Secret
# statecairn-github-project-apps（キー apps.json）を作ってから、
# PROJECT_APPS=1 を付けて実行する。付けずに実行し直すと設定が外れる。
if [ "${PROJECT_APPS:-}" = 1 ]; then
	echo "STATECAIRN_GITHUB_PROJECT_APPS_FILE=/etc/statecairn/github-project-apps/apps.json" >>local/github.env
fi

# /webhooks/github と、Project 用の App の /webhooks/github/apps/<名前>
# だけを API に転送し、ほかは 404。正規表現は両端を明示する。
# API の証明書には localhost が入っている
# （../k3s/prepare.sh の san）ので、その名前で確かめる。
cat >local/config.yml <<EOF
tunnel: ${tunnel}
credentials-file: /etc/cloudflared/credentials/credentials.json
ingress:
  - hostname: ${host}
    path: ^/webhooks/github(/apps/[a-z0-9][a-z0-9-]{0,31})?\$
    service: https://statecairn.statecairn.svc:8080
    originRequest:
      caPool: /etc/cloudflared/config/ca.crt
      originServerName: localhost
  - service: http_status:404
EOF

echo "local/ を作った。webhook の URL: https://${host}/webhooks/github"
echo "次: Secret statecairn-github と statecairn-cloudflared を作り（運用手順書 k3s.md）、kubectl apply -k $(pwd)"
