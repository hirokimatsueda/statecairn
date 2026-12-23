output "config" {
  description = "ConfigMap statecairn-config（deploy/base/config.yaml）に書く値"
  value = merge({
    STATECAIRN_AWS_REGION         = local.region
    STATECAIRN_STATE_BUCKET       = aws_s3_bucket.state.id
    STATECAIRN_STATE_KMS_KEY_ID   = aws_kms_alias.this["state"].arn
    STATECAIRN_SECRETS_KMS_KEY_ID = aws_kms_alias.this["secrets"].arn
    STATECAIRN_AUDIT_BUCKET       = aws_s3_bucket.audit.id
  }, { for a in aws_kms_alias.token : "STATECAIRN_TOKEN_KMS_KEY_ID" => a.arn })
}

output "api_role_arn" {
  description = "API のロールの ARN"
  value       = aws_iam_role.api.arn
}

output "kms_key_arns" {
  description = "鍵の ARN（state-1 のように鍵と世代ごと。gcp_credentials が true なら token も）。runner-roles の statecairn_kms_key_arns に、values() で全部を渡す"
  value       = merge({ for k, v in aws_kms_key.this : k => v.arn }, { for v in aws_kms_key.token : "token" => v.arn })
}

output "cluster_arn" {
  description = "信頼ポリシーの条件に使ったクラスタの ARN（runner-roles に渡す。kubernetes_auth が oidc なら null）"
  value       = local.oidc ? null : local.cluster_arn
}

output "oidc" {
  description = "kubernetes_auth が oidc のとき: issuer は k3s の --service-account-issuer に、provider_arn と issuer_host は runner-roles に渡す。pod_identity なら null"
  value = local.oidc ? {
    issuer       = local.oidc_issuer
    issuer_host  = local.oidc_issuer_host
    jwks_uri     = "${local.oidc_issuer}/keys.json"
    provider_arn = aws_iam_openid_connect_provider.k3s[0].arn
  } : null
}

output "bucket_arns" {
  description = "バケットの ARN（state、audit。k3s では backup も）。runner-roles の statecairn_bucket_arns に渡す（ランナーのロールから拒否する）"
  value       = merge(local.bucket_arns, { for b in aws_s3_bucket.backup : "backup" => b.arn })
}

output "token_kms_key_arn" {
  description = "トークンの署名用の鍵の ARN（gcp_credentials が true のとき）。公開鍵は aws kms get-public-key で取り、statecairn-api gcp-jwks に渡す"
  value       = var.gcp_credentials ? aws_kms_key.token[0].arn : null
}

output "rewrap" {
  description = "rewrap_job を渡したとき: 鍵の入れ替えのジョブ（deploy/rewrap）に書く値。k3s では role_arn を AWS_ROLE_ARN に書く。rewrap_job が null なら null"
  value = local.rewrap ? {
    role_arn        = aws_iam_role.rewrap[0].arn
    service_account = var.rewrap_service_account
    key             = var.rewrap_job.key
    from_key_arn    = aws_kms_key.this["${var.rewrap_job.key}-${var.rewrap_job.from}"].arn
    to_key_arn      = aws_kms_key.this["${var.rewrap_job.key}-${var.rewrap_job.to}"].arn
  } : null
}

output "backup" {
  description = "kubernetes_auth が oidc のとき: DB のバックアップの CronJob（deploy/k3s）に書く値。role_arn は AWS_ROLE_ARN に、bucket は STATECAIRN_BACKUP_BUCKET に書く。pod_identity なら null"
  value = local.backup ? {
    bucket          = aws_s3_bucket.backup[0].id
    role_arn        = aws_iam_role.backup[0].arn
    service_account = var.backup_service_account
    retention_days  = var.backup_retention_days
  } : null
}

output "restore" {
  description = "db_restore が true のとき: 戻すジョブに書く値。作業が終わったら db_restore を false に戻す。それ以外は null"
  value = local.restore ? {
    role_arn        = aws_iam_role.restore[0].arn
    service_account = var.restore_service_account
  } : null
}
