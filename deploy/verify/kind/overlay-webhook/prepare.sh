#!/bin/sh
# overlay-webhook の local/ を作る（README §11）。
# local/ にはホスト名と webhook のシークレットが入るのでコミットしない（.gitignore）。
#
#   ./prepare.sh <Tunnel の ID> <ホスト名>
#
# <Tunnel の ID> は cloudflared tunnel create が出す UUID、<ホスト名> は
# cloudflared tunnel route dns で Tunnel に向けた名前（例 webhook-kind.<ドメイン>）。
# 先に ../overlay/prepare.sh を実行しておく（CA を使う）。
#
# webhook のシークレットは、なければ作る（local/webhook-secret）。その中身を
# GitHub App の Webhook の Secret に貼る。作り直すときは local/webhook-secret を消す。
set -eu
cd "$(dirname "$0")"
[ $# -eq 2 ] || { sed -n '2,12p' "$0" >&2; exit 2; }
tunnel=$1
host=$2
echo "$tunnel" | grep -Eq '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' || {
	echo "Tunnel の ID は UUID（cloudflared tunnel list の ID）: $tunnel" >&2
	exit 2
}
echo "$host" | grep -Eq '^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$' || {
	echo "ホスト名の形が違う: $host" >&2
	exit 2
}
[ -f ../overlay/local/ca.crt ] || {
	echo "../overlay/local/ca.crt がない。先に ../overlay/prepare.sh を実行する" >&2
	exit 2
}

umask 077
mkdir -p local
cp ../overlay/local/ca.crt local/ca.crt
# 改行を付けない（GitHub の画面に貼る値と、API が読むファイルを同じにする）。
[ -f local/webhook-secret ] || printf '%s' "$(openssl rand -hex 32)" >local/webhook-secret

# /webhooks/github と、Project 用の App の /webhooks/github/apps/<名前>
# だけを API に転送し、ほかは 404。正規表現は両端を明示する
# （暗黙に全体の一致を求めるかはドキュメントにない）。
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
echo "次: Secret statecairn-cloudflared を作り（README §11）、../deploy.sh webhook"
