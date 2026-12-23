#!/bin/sh
# kind の検証環境にオーバーレイを適用する（README §4）。初めての適用では、
# Postgres → migrate → sync-tool-versions → API の順に待つ（同時に作ると、migrate が
# Postgres より先に、sync が migrate より先に走って失敗する。運用手順書 §6.2）。
# Job は作り直せないので、毎回消してから適用する。
#
#   ./deploy.sh              # overlay
#   ./deploy.sh github       # overlay-github（GitHub でのログインを足す。README §8）
#   ./deploy.sh webhook      # overlay-webhook（GitHub の webhook も足す。README §11）
#
# 環境変数: KIND_CLUSTER（既定 statecairn）
set -eu
cd "$(dirname "$0")"
KIND_CLUSTER=${KIND_CLUSTER:-statecairn}
dir=overlay
case "${1:-}" in
github) dir=overlay-github ;;
webhook) dir=overlay-webhook ;;
esac
k() { kubectl --context "kind-${KIND_CLUSTER}" "$@"; }

k -n statecairn delete job statecairn-migrate statecairn-sync-tool-versions --ignore-not-found >/dev/null 2>&1 || true
# 1回目: Postgres を作る（Job は失敗してもよい。下で消して作り直す）。
k apply -k "$dir" >/dev/null
k -n statecairn-db rollout status statefulset/postgres --timeout=5m
k -n statecairn delete job statecairn-migrate statecairn-sync-tool-versions --ignore-not-found >/dev/null
k apply -k "$dir" >/dev/null
k -n statecairn wait --for=condition=complete job/statecairn-migrate --timeout=5m
k -n statecairn delete job statecairn-sync-tool-versions >/dev/null
k apply -k "$dir" >/dev/null
k -n statecairn wait --for=condition=complete job/statecairn-sync-tool-versions --timeout=5m
k -n statecairn rollout restart deploy/statecairn-api >/dev/null
k -n statecairn rollout status deploy/statecairn-api --timeout=5m
echo "適用した。次: ./admin.sh bootstrap -organization <名前>"
