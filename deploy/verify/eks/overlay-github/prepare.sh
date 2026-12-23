#!/bin/sh
# EKS 検証環境の GitHub App の確認のオーバーレイの local/ を作る（README §7）。
#
#   ./prepare.sh <webhook のホスト名> <GitHub App の Client ID> <許す Organization（login:id）>
#
# 先に用意するもの（README §7）:
#   - ../overlay/local/（1回目の ../overlay/prepare.sh）
#   - ../infra を webhook_host 付きで apply 済み（証明書の ARN を読む）
#   - local/client-secret と local/private-key.pem（GitHub App の Client secret と
#     秘密鍵。運用者が置く。このスクリプトは中身を読まない）
#   - curl と jq（GitHub の webhook の送信元の範囲を GET /meta で読む。/meta は
#     認証なしで読めるので、gh のログインは要らない。ログインしたトークンは
#     その人が入っているすべての Organization に届くので、ここでは使わない）
#
# local/webhook-secret がなければ作る。App の webhook の Secret には、その
# ファイルの中身を運用者が自分で貼る（このスクリプトは表示しない）。
set -eu
cd "$(dirname "$0")"
umask 077
mkdir -p local

[ $# -eq 3 ] || { sed -n '2,15p' "$0" >&2; exit 2; }
host=$1 client_id=$2 orgs=$3

for f in client-secret private-key.pem; do
	[ -s "local/$f" ] || { echo "local/$f がない。GitHub App の値を置く（README §7）" >&2; exit 2; }
done
[ -s local/webhook-secret ] || openssl rand -hex 32 >local/webhook-secret

cert=$(terraform -chdir=../infra output -raw webhook_certificate_arn)
[ -n "$cert" ] || { echo "証明書の ARN が空。../infra を -var webhook_host=$host で apply する" >&2; exit 2; }

# GitHub が webhook を送る IPv4 の範囲（GET /meta の hooks）。範囲は変わり
# うるので、確認の日に読む。ALB は IPv4 だけで作るので IPv6 は除く。
cidrs=$(curl -fsS -H 'Accept: application/vnd.github+json' https://api.github.com/meta |
	jq -r '[.hooks[] | select(contains(":") | not)] | join(",")')
[ -n "$cidrs" ] || { echo "GET /meta の hooks が読めない" >&2; exit 2; }

cat >local/github.env <<EOF
STATECAIRN_GITHUB_CLIENT_ID=$client_id
STATECAIRN_GITHUB_CLIENT_SECRET_FILE=/etc/statecairn/github/client-secret
STATECAIRN_GITHUB_PRIVATE_KEY_FILE=/etc/statecairn/github/private-key.pem
STATECAIRN_GITHUB_ALLOWED_ORGS=$orgs
STATECAIRN_GITHUB_WEBHOOK_SECRET_FILE=/etc/statecairn/github/webhook-secret
EOF

# webhook の経路だけを公開する（CLI 用の経路は引き続き port-forward）。
# 注釈は AWS Load Balancer Controller の「Ingress annotations」による。API は
# 自己署名の証明書で TLS を話す（ALB は対象の証明書を検証しない）。
# /healthz は 204 を返す。
cat >local/webhook-ingress.yaml <<EOF
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: statecairn-webhook
  namespace: statecairn
  annotations:
    alb.ingress.kubernetes.io/scheme: internet-facing
    alb.ingress.kubernetes.io/target-type: ip
    alb.ingress.kubernetes.io/certificate-arn: $cert
    alb.ingress.kubernetes.io/listen-ports: '[{"HTTPS": 443}]'
    alb.ingress.kubernetes.io/ssl-policy: ELBSecurityPolicy-TLS13-1-2-Res-PQ-2025-09
    alb.ingress.kubernetes.io/backend-protocol: HTTPS
    alb.ingress.kubernetes.io/healthcheck-protocol: HTTPS
    alb.ingress.kubernetes.io/healthcheck-path: /healthz
    alb.ingress.kubernetes.io/success-codes: "204"
    alb.ingress.kubernetes.io/inbound-cidrs: "$cidrs"
spec:
  ingressClassName: alb
  rules:
    - host: $host
      http:
        paths:
          - path: /webhooks/github
            pathType: Exact
            backend:
              service:
                name: statecairn
                port:
                  name: http
          # Project 用の App。名前は API が確かめる。
          - path: /webhooks/github/apps
            pathType: Prefix
            backend:
              service:
                name: statecairn
                port:
                  name: http
EOF

echo "local/ を作った。次: kubectl apply -k $(pwd)"
