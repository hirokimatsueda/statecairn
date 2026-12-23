# GitHub App の確認で GitHub の webhook を
# 受けるためのもの。webhook_host を指定したときだけ作る（1回目の確認では
# 何も作らない）。
#
# - ACM の証明書（DNS 検証）。検証用の CNAME は、出力
#   webhook_certificate_validation を自分のドメインの DNS に足す（ACM
#   ユーザーガイド「DNS validation」）。
# - AWS Load Balancer Controller のロール。Pod Identity で kube-system の
#   aws-load-balancer-controller に対応づける（コントローラの導入手順の
#   「Option B: Pod Identity」）。権限はコントローラの公式の IAM ポリシー
#   （導入手順が示す版の URL から取ったファイル）をそのまま使い、
#   リポジトリには写さない。
# コントローラ自体と Ingress は Kubernetes 側で入れる（README §7）。

variable "webhook_host" {
  description = "GitHub の webhook を受けるホスト名（自分のドメインのサブドメイン）。空なら何も作らない"
  type        = string
  default     = ""

  validation {
    condition     = var.webhook_host == "" || can(regex("^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$", var.webhook_host))
    error_message = "webhook_host は小文字の FQDN（例 statecairn-hooks.example.com）にする。"
  }
}

variable "lb_controller_policy_file" {
  description = "AWS Load Balancer Controller の公式の IAM ポリシー（JSON）のファイル。webhook_host を指定するときに要る。README §7 の版の URL から取る"
  type        = string
  default     = ""
}

locals {
  webhook = var.webhook_host != ""
  # コントローラの ServiceAccount（Helm の serviceAccount.name に渡す）。
  lb_controller_namespace       = "kube-system"
  lb_controller_service_account = "aws-load-balancer-controller"
}

resource "aws_acm_certificate" "webhook" {
  count = local.webhook ? 1 : 0

  domain_name       = var.webhook_host
  validation_method = "DNS"

  lifecycle {
    create_before_destroy = true
  }
}

data "aws_iam_policy_document" "lb_controller_trust" {
  statement {
    actions = ["sts:AssumeRole", "sts:TagSession"]
    principals {
      type        = "Service"
      identifiers = ["pods.eks.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/eks-cluster-arn"
      values   = [aws_eks_cluster.this.arn]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/kubernetes-namespace"
      values   = [local.lb_controller_namespace]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/kubernetes-service-account"
      values   = [local.lb_controller_service_account]
    }
  }
}

resource "aws_iam_role" "lb_controller" {
  count = local.webhook ? 1 : 0

  name               = "${var.name}-lb-controller"
  assume_role_policy = data.aws_iam_policy_document.lb_controller_trust.json
}

resource "aws_iam_policy" "lb_controller" {
  count = local.webhook ? 1 : 0

  name   = "${var.name}-lb-controller"
  policy = file(var.lb_controller_policy_file)

  lifecycle {
    precondition {
      condition     = var.lb_controller_policy_file != ""
      error_message = "webhook_host を指定するときは lb_controller_policy_file も指定する（README §7）。"
    }
  }
}

resource "aws_iam_role_policy_attachment" "lb_controller" {
  count = local.webhook ? 1 : 0

  role       = aws_iam_role.lb_controller[0].name
  policy_arn = aws_iam_policy.lb_controller[0].arn
}

resource "aws_eks_pod_identity_association" "lb_controller" {
  count = local.webhook ? 1 : 0

  cluster_name    = aws_eks_cluster.this.name
  namespace       = local.lb_controller_namespace
  service_account = local.lb_controller_service_account
  role_arn        = aws_iam_role.lb_controller[0].arn

  depends_on = [aws_eks_addon.pod_identity]
}

output "webhook_certificate_arn" {
  description = "Ingress の alb.ingress.kubernetes.io/certificate-arn に渡す（webhook_host を指定したときだけ）"
  value       = local.webhook ? aws_acm_certificate.webhook[0].arn : ""
}

output "webhook_certificate_validation" {
  description = "自分のドメインの DNS に足す CNAME（ACM の DNS 検証）"
  value = local.webhook ? [for o in aws_acm_certificate.webhook[0].domain_validation_options : {
    name = o.resource_record_name, type = o.resource_record_type, value = o.resource_record_value
  }] : []
}

output "lb_controller_helm_values" {
  description = "AWS Load Balancer Controller の Helm の値。ノードの IMDS はポッドから届かない（ホップ数 1）ので、Region と VPC を渡す"
  value = local.webhook ? {
    clusterName           = aws_eks_cluster.this.name
    region                = var.region
    vpcId                 = aws_vpc.this.id
    "serviceAccount.name" = local.lb_controller_service_account
  } : {}
}
