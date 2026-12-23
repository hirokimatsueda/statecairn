#!/bin/sh
# k3s のオーバーレイを当て、デプロイの Job の完了と API の入れ替えまでを待つ。
# 先に ./prepare.sh で local/ を作っておく。
#
#   ./up.sh
#
# 1. 前のデプロイの Job（migrate、sync-tool-versions）を消す（Job は同じ名前の
#    まま中身を変えられないため）。
# 2. kubectl apply -k。../k3s-github/local/github.env があれば、GitHub App の
#    オーバーレイ（../k3s-github）を当てる（このオーバーレイだけを当てると、
#    GitHub の設定が外れるため）。Secret statecairn-slack があれば、Slack への
#    通知の部品（../components/slack）も足す（../local/k3s/ に作るオーバーレイ）。
# 3. Postgres を待ち、バックアップのユーザーがなければ作る。migrate、
#    sync-tool-versions を待つ。Job が失敗したら、その
#    ログを出して止まる。
# 4. API（と、GitHub App のオーバーレイでは cloudflared）を入れ替える。
#    ConfigMap と Secret の名前は変わらないので、apply だけでは設定の変更を
#    読まない。
#
# kubectl の接続先は、いまのコンテキスト（KUBECONFIG）。ノードが 1 つでなければ
# 止まる（context.sh）。
set -eu
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
[ $# -eq 0 ] || { sed -n '2,21p' "$(basename "$0")" >&2; exit 2; }
[ -f local/config.env ] || { echo "local/ がない。先に ./prepare.sh を実行する" >&2; exit 2; }
. ./context.sh

overlay=.
github=false
if [ -f ../k3s-github/local/github.env ]; then
	overlay=../k3s-github
	github=true
fi

# Slack への通知（docs/operations/notifications.md）。Secret statecairn-slack が
# あれば、通知の部品（../components/slack）を足したオーバーレイを
# ../local/k3s/ に作って当てる。kustomize は、オーバーレイが自分を含む
# ディレクトリを参照するのを循環として拒むので、deploy/k3s の外に置く。
# Secret を消してから up.sh を実行すれば、通知の設定が外れる。Secret が
# あるかを確かめられないとき（API の誤り、権限）は、黙って通知の設定を外さず
# に止まる。キー webhooks.json がなければ、API が起動できないので止まる。
slack=false
# 中身は読み出さず、キーがあれば ok とだけ出させる。
if out=$(kubectl -n statecairn get secret statecairn-slack -o 'go-template={{with .data}}{{if index . "webhooks.json"}}ok{{end}}{{end}}' 2>&1); then
	[ "$out" = ok ] || { echo "Secret statecairn-slack にキー webhooks.json がない（--from-file=webhooks.json=<ファイル> で作る。docs/operations/notifications.md §3）" >&2; exit 2; }
	slack=true
else
	case "$out" in
	*NotFound* | *"not found"*) ;;
	*) echo "Secret statecairn-slack があるかを確かめられない: $out" >&2; exit 1 ;;
	esac
fi
unset out
if [ "$slack" = true ]; then
	base=k3s
	[ "$github" = false ] || base=k3s-github
	mkdir -p ../local/k3s
	cat >../local/k3s/kustomization.yaml <<EOF
# deploy/k3s/up.sh が作る（コミットしない）。
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../../$base]
components: [../../components/slack]
EOF
	overlay=../local/k3s
fi

# 証明書の期限（prepare.sh は 30 日前から止まる。ここでは知らせるだけ）。
for f in local/api.crt local/runner-api.crt; do
	[ -f "$f" ] || continue
	openssl x509 -in "$f" -noout -checkend 2592000 >/dev/null 2>&1 ||
		echo "注意: $f の期限が 30 日以内に切れる。./prepare.sh --renew-certs で発行し直す" >&2
done

# wait_job <名前>: Job が完了するまで待つ（5 分まで）。失敗したらログを出す。
wait_job() {
	i=0
	while [ "$i" -lt 150 ]; do
		s=$(kubectl -n statecairn get job "$1" -o jsonpath='{.status.succeeded}/{.status.failed}')
		case "$s" in
		1/*)
			echo "$1: 完了"
			return 0
			;;
		*/[1-9]*)
			echo "$1: 失敗。ログ:" >&2
			kubectl -n statecairn logs "job/$1" >&2 || true
			exit 1
			;;
		esac
		i=$((i + 1))
		sleep 2
	done
	echo "$1: 5 分たっても終わらない（kubectl -n statecairn describe job $1）" >&2
	exit 1
}

kubectl -n statecairn delete job statecairn-migrate statecairn-sync-tool-versions --ignore-not-found
kubectl apply -k "$overlay"
kubectl -n statecairn-db rollout status statefulset/postgres --timeout=5m

# DB のバックアップの読み取り専用のユーザー（backup.yaml）。
# pg_read_all_data のメンバーで、表を読む
# ことだけができる。init.sh は検証環境と共通なので、ここで作る。
backup_pw=$(sed -n 's/^BACKUP_PASSWORD=//p' local/postgres.env)
case "$backup_pw" in
"" | *[!0-9a-f]*) echo "local/postgres.env に BACKUP_PASSWORD がない。./prepare.sh を実行し直す" >&2; exit 2 ;;
esac
kubectl -n statecairn-db wait pod/postgres-0 --for=condition=Ready --timeout=5m >/dev/null
kubectl -n statecairn-db exec -i postgres-0 -- psql -v ON_ERROR_STOP=1 -q -U postgres -d postgres <<SQL
DO \$\$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'statecairn_backup') THEN
    CREATE ROLE statecairn_backup LOGIN PASSWORD '$backup_pw' IN ROLE pg_read_all_data;
    RAISE NOTICE 'バックアップのユーザー statecairn_backup を作った';
  END IF;
END
\$\$;
SQL
unset backup_pw

wait_job statecairn-migrate
wait_job statecairn-sync-tool-versions

kubectl -n statecairn rollout restart deploy/statecairn-api
if [ "$github" = true ]; then
	kubectl -n statecairn rollout restart deploy/statecairn-cloudflared
fi
kubectl -n statecairn rollout status deploy/statecairn-api --timeout=5m
if [ "$github" = true ]; then
	kubectl -n statecairn rollout status deploy/statecairn-cloudflared --timeout=5m
fi

echo "デプロイした（$overlay）。CLI: https://$(cat local/host):30443、UI: https://$(cat local/host):30443/app/"
