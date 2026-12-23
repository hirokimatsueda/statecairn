#!/bin/sh
# API、ランナー、credbridge のイメージを作ってローカルのレジストリに push し、
# ダイジェストを overlay/local/images.env に書く（
# README §3）。ランナーの Job は、VAP が許すダイジェストのイメージでしか作れない。
#
#   ./build-images.sh
#
# 先に ./create-cluster.sh でレジストリ（localhost:5001）を作っておく。
# イメージは手元の Docker の既定のプラットフォーム（kind のノードと同じ）で作る。
set -eu
export MSYS_NO_PATHCONV=1
cd "$(dirname "$0")"
root=../../..
reg=localhost:5001
umask 077
mkdir -p overlay/local

push() { # <名前> <docker build の引数>...
	name=$1
	shift
	docker build -q "$@" -t "$reg/$name:kind" "$root" >/dev/null
	docker push -q "$reg/$name:kind" >/dev/null
	# push した後の RepoDigests に、レジストリでのダイジェストが入る。
	docker image inspect "$reg/$name:kind" --format '{{range .RepoDigests}}{{println .}}{{end}}' | grep "^$reg/$name@sha256:" | head -n 1
}

api=$(push statecairn-api --target api)
runner=$(push statecairn-runner --target runner)
credbridge=$(push statecairn-credbridge -f "$root/deploy/verify/kind/credbridge/Dockerfile")
for v in "$api" "$runner" "$credbridge"; do
	case "$v" in
	*@sha256:*) ;;
	*)
		echo "ダイジェストを取れなかった: $v" >&2
		exit 1
		;;
	esac
done
printf 'API_IMAGE=%s\nRUNNER_IMAGE=%s\nCREDBRIDGE_IMAGE=%s\n' "$api" "$runner" "$credbridge" >overlay/local/images.env
cat overlay/local/images.env
echo "次: overlay/prepare.sh"
