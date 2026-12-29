#!/bin/sh
# kind の検証環境で statecairn-api の管理コマンドを実行する（README §6）。
#
#   ./admin.sh bootstrap -organization demo     # トークンが標準出力に出る
#   ./admin.sh runner-service-accounts -workspace ws-…
#
# API の Pod の中で実行する（kubectl exec）。docs/admin/organization.md §1 は、本番では exec を
# 使わず手元から DB につなぐとしている。この環境は手元だけの検証用なので、
# Go を手元に入れなくて済む exec を使う。
# 環境変数: KIND_CLUSTER（既定 statecairn）
set -eu
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'
KIND_CLUSTER=${KIND_CLUSTER:-statecairn}
exec kubectl --context "kind-${KIND_CLUSTER}" -n statecairn exec deploy/statecairn-api -c api -- /statecairn-api "$@"
