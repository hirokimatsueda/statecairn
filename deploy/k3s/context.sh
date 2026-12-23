# up.sh と admin.sh が読み込む（. で）。kubectl のいまのコンテキストを表示し、
# ノードが 1 つでなければ止まる（k3s は 1 ノード）。
# EKS など別のクラスタのコンテキストのまま、k3s 用の構成を当てないため。
ctx=$(kubectl config current-context) || { echo "kubectl のコンテキストがない（KUBECONFIG）" >&2; exit 2; }
nodes=$(kubectl get nodes -o name) || { echo "コンテキスト $ctx のクラスタに届かない。k3s なら kubectl config use-context で切り替える" >&2; exit 2; }
n=$(printf '%s\n' "$nodes" | grep -c . || true)
if [ "$n" -ne 1 ]; then
	echo "コンテキスト $ctx のノードが $n 個（k3s は 1 つ）。kubectl config use-context で k3s に切り替える" >&2
	exit 2
fi
echo "kubectl のコンテキスト: $ctx（${nodes#node/}）" >&2
