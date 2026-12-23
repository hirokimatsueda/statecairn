output "cluster_name" {
  description = "kubeconfig の取得: aws eks update-kubeconfig --region <region> --name <cluster_name>"
  value       = aws_eks_cluster.this.name
}

output "region" {
  value = var.region
}

output "vpc_cidr" {
  description = "ランナーの NetworkPolicy の除外に入っていること"
  value       = aws_vpc.this.cidr_block
}

output "nat_public_ip" {
  description = "ノードからの外向きの IP（クラスタ外での利用を拒否する条件の確認に使う）"
  value       = aws_eip.nat.public_ip
}

output "ecr_repository_urls" {
  value = { for k, v in aws_ecr_repository.this : k => v.repository_url }
}

output "config" {
  description = "ConfigMap statecairn-config に書く値（オーバーレイ）"
  value       = module.statecairn.config
}

output "api_role_arn" {
  value = module.statecairn.api_role_arn
}

output "kms_key_arns" {
  value = module.statecairn.kms_key_arns
}

output "bucket_arns" {
  value = module.statecairn.bucket_arns
}

output "probe_bucket" {
  value = aws_s3_bucket.probe.id
}

output "runner_role_arns" {
  description = "runner-roles を作った後だけ"
  value       = local.runner_roles ? module.runner_roles[0].role_arns : {}
}

# overlay/prepare.sh が overlay/local/config.env に書く（statecairn-config に
# マージする値）。ランナーのイメージは push の後に prepare.sh が足す。
output "config_env" {
  description = "statecairn-config に足す値（KEY=VALUE の行）"
  value = join("\n", [for k, v in merge(module.statecairn.config, {
    # kubectl port-forward で localhost:8443 に出し、API 自身が TLS を話す。
    STATECAIRN_PUBLIC_URL    = "https://localhost:8443"
    STATECAIRN_TLS_CERT_FILE = "/etc/statecairn/api-tls/tls.crt"
    STATECAIRN_TLS_KEY_FILE  = "/etc/statecairn/api-tls/tls.key"
  }) : "${k}=${v}"])
}
