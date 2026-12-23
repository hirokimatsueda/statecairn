# EKS。

data "aws_iam_policy_document" "cluster_trust" {
  statement {
    actions = ["sts:AssumeRole", "sts:TagSession"]
    principals {
      type        = "Service"
      identifiers = ["eks.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "cluster" {
  name               = "${var.name}-cluster"
  assume_role_policy = data.aws_iam_policy_document.cluster_trust.json
}

resource "aws_iam_role_policy_attachment" "cluster" {
  role       = aws_iam_role.cluster.name
  policy_arn = "arn:${local.partition}:iam::aws:policy/AmazonEKSClusterPolicy"
}

# 認証はアクセスエントリ（API）。terraform を実行した主体にクラスタの管理を
# 与える（作業する人と作る人は同じ）。
resource "aws_eks_cluster" "this" {
  name     = var.name
  version  = var.kubernetes_version
  role_arn = aws_iam_role.cluster.arn

  access_config {
    authentication_mode                         = "API"
    bootstrap_cluster_creator_admin_permissions = true
  }

  vpc_config {
    subnet_ids              = aws_subnet.private[*].id
    endpoint_private_access = true
    endpoint_public_access  = true
  }

  depends_on = [aws_iam_role_policy_attachment.cluster]
}

# ノードのロール: EKS ユーザーガイド「Amazon EKS node IAM role」が必須と
# する AmazonEKSWorkerNodePolicy（Pod Identity エージェントの
# eks-auth:AssumeRoleForPodIdentity を含む）と AmazonEC2ContainerRegistryPullOnly。
# VPC CNI の AmazonEKS_CNI_Policy は、ガイドが認める「このロールに付ける」方を
# とる（推奨は aws-node の ServiceAccount 用の別のロール）。検証の日だけの
# 環境で、ノードの起動の順序の問題を避けるため。hop limit 1 なので、
# hostNetwork でない Pod（ランナー）からはノードのロールを使えない。
data "aws_iam_policy_document" "node_trust" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["ec2.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "node" {
  name               = "${var.name}-node"
  assume_role_policy = data.aws_iam_policy_document.node_trust.json
}

resource "aws_iam_role_policy_attachment" "node" {
  for_each = toset(["AmazonEKSWorkerNodePolicy", "AmazonEC2ContainerRegistryPullOnly", "AmazonEKS_CNI_Policy"])

  role       = aws_iam_role.node.name
  policy_arn = "arn:${local.partition}:iam::aws:policy/${each.value}"
}

# ランナーのノードは IMDSv2 必須、hop limit 1（運用手順書 §3、I-10）。
# API のノードも同じにする（Pod から IMDS を使うものはない）。
resource "aws_launch_template" "node" {
  name_prefix = "${var.name}-node-"

  metadata_options {
    http_endpoint               = "enabled"
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
  }

  tag_specifications {
    resource_type = "instance"
    tags          = { Name = "${var.name}-node", Project = "statecairn", Purpose = "eks-verify" }
  }
}

locals {
  # T3: plan と apply を別のノードに置く（運用手順書 §3）。
  node_groups = {
    api          = { labels = {}, taint = null }
    runner-plan  = { labels = { "statecairn.hirokimatsueda.github.io/node-pool" = "runner-plan" }, taint = "runner-plan" }
    runner-apply = { labels = { "statecairn.hirokimatsueda.github.io/node-pool" = "runner-apply" }, taint = "runner-apply" }
  }
}

resource "aws_eks_node_group" "this" {
  for_each = local.node_groups

  cluster_name    = aws_eks_cluster.this.name
  node_group_name = each.key
  node_role_arn   = aws_iam_role.node.arn
  subnet_ids      = aws_subnet.private[*].id
  ami_type        = "AL2023_x86_64_STANDARD"
  capacity_type   = "SPOT"
  instance_types  = var.instance_types
  labels          = each.value.labels

  launch_template {
    id      = aws_launch_template.node.id
    version = aws_launch_template.node.latest_version
  }

  scaling_config {
    desired_size = 1
    min_size     = 1
    max_size     = 1
  }

  dynamic "taint" {
    for_each = each.value.taint == null ? [] : [each.value.taint]
    content {
      key    = "statecairn.hirokimatsueda.github.io/node-pool"
      value  = taint.value
      effect = "NO_SCHEDULE"
    }
  }

  depends_on = [
    aws_iam_role_policy_attachment.node,
    aws_eks_addon.vpc_cni,
    aws_route_table_association.private,
  ]
}

# アドオン。VPC CNI はネットワークポリシーを有効にする（EKS ユーザーガイド
# 「Restrict Pod network traffic with Kubernetes network policies」の
# enableNetworkPolicy）。
resource "aws_eks_addon" "vpc_cni" {
  cluster_name                = aws_eks_cluster.this.name
  addon_name                  = "vpc-cni"
  resolve_conflicts_on_create = "OVERWRITE"
  configuration_values        = jsonencode({ enableNetworkPolicy = "true" })
}

resource "aws_eks_addon" "pod_identity" {
  cluster_name                = aws_eks_cluster.this.name
  addon_name                  = "eks-pod-identity-agent"
  resolve_conflicts_on_create = "OVERWRITE"
}

resource "aws_eks_addon" "kube_proxy" {
  cluster_name                = aws_eks_cluster.this.name
  addon_name                  = "kube-proxy"
  resolve_conflicts_on_create = "OVERWRITE"
}

# CoreDNS はノードがないと起動しないので、ノードグループの後に入れる。
resource "aws_eks_addon" "coredns" {
  cluster_name                = aws_eks_cluster.this.name
  addon_name                  = "coredns"
  resolve_conflicts_on_create = "OVERWRITE"

  depends_on = [aws_eks_node_group.this]
}
