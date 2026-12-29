#!/bin/sh
# kind の検証環境のクラスタとローカルのレジストリを作る（
# README §2）。手順は kind のドキュメント「Local Registry」に従う。
#
#   ./create-cluster.sh
#
# 環境変数:
#   KIND          kind のコマンド（既定: kind）
#   KIND_CLUSTER  クラスタの名前（既定: statecairn）
#   HOST_PORT     CLI 用の API を出す手元のポート（既定: 18443。127.0.0.1 だけ）
#
# レジストリ（コンテナ kind-registry）は手元の 127.0.0.1:5001 で待ち受け、
# docker のネットワーク kind にもつなぐ。すでに動いていれば作り直さない。
set -eu
export MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*'
cd "$(dirname "$0")"

KIND=${KIND:-kind}
KIND_CLUSTER=${KIND_CLUSTER:-statecairn}
HOST_PORT=${HOST_PORT:-18443}
# docs/about/dependencies.md「コンテナイメージと CI の道具」。
REGISTRY_IMAGE=registry@sha256:82f6ff4a7f982960c8aa51617fea3aabc485df6e55cce80d22deb1de36f1bc3c
REG_NAME=kind-registry
REG_PORT=5001

if [ "$(docker inspect -f '{{.State.Running}}' "$REG_NAME" 2>/dev/null || true)" != 'true' ]; then
	docker run -d --restart=always -p "127.0.0.1:${REG_PORT}:5000" --network bridge --name "$REG_NAME" "$REGISTRY_IMAGE"
fi

# NodePort 30443 の Service（overlay/api-kind.yaml）を手元の HOST_PORT に出す。
sed "s/__HOST_PORT__/${HOST_PORT}/" cluster.yaml | "$KIND" create cluster --name "$KIND_CLUSTER" --config -

# ノードの containerd が localhost:5001 をレジストリのコンテナに向けるように
# する（ノードの中の localhost は手元の localhost ではないため）。
for node in $("$KIND" get nodes --name "$KIND_CLUSTER"); do
	docker exec "$node" mkdir -p "/etc/containerd/certs.d/localhost:${REG_PORT}"
	printf '[host."http://%s:5000"]\n' "$REG_NAME" | docker exec -i "$node" cp /dev/stdin "/etc/containerd/certs.d/localhost:${REG_PORT}/hosts.toml"
done

if [ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "$REG_NAME")" = 'null' ]; then
	docker network connect kind "$REG_NAME"
fi

# ランナーの plan 用と apply 用のノード（cluster.yaml）。ランナーの Pod の
# nodeSelector に合わせてラベルを付ける。taint は付けない（検証環境なので、
# ほかの Pod が同じノードに来てもよい）。
kubectl --context "kind-${KIND_CLUSTER}" label node "${KIND_CLUSTER}-worker" statecairn.hirokimatsueda.github.io/node-pool=runner-plan --overwrite
kubectl --context "kind-${KIND_CLUSTER}" label node "${KIND_CLUSTER}-worker2" statecairn.hirokimatsueda.github.io/node-pool=runner-apply --overwrite

# レジストリの場所を書いておく（KEP 1755 の慣習。kind のドキュメントのとおり）。
kubectl --context "kind-${KIND_CLUSTER}" apply -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: local-registry-hosting
  namespace: kube-public
data:
  localRegistryHosting.v1: |
    host: "localhost:${REG_PORT}"
    help: "https://kind.sigs.k8s.io/docs/user/local-registry/"
EOF

echo "クラスタ kind-${KIND_CLUSTER} とレジストリ localhost:${REG_PORT} を作った。次: ./build-images.sh"
