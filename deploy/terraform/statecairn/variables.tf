variable "name_prefix" {
  description = "リソース名の接頭辞。バケット名に使うので、英小文字・数字・ハイフンで 3〜15 文字"
  type        = string
  default     = "statecairn"

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,13}[a-z0-9]$", var.name_prefix))
    error_message = "name_prefix は英小文字・数字・ハイフンで 3〜15 文字にする（先頭と末尾は英小文字か数字）。"
  }
}

variable "cluster_name" {
  description = "statecairn を動かす既存の EKS クラスタの名前（kubernetes_auth が pod_identity のとき）"
  type        = string
  default     = ""
}

variable "kubernetes_auth" {
  description = "API とランナーが AWS の認証情報を得る方法。pod_identity（EKS）か oidc（k3s。ServiceAccount のトークンを IAM の OIDC プロバイダに信頼させる）"
  type        = string
  default     = "pod_identity"

  validation {
    condition     = contains(["pod_identity", "oidc"], var.kubernetes_auth)
    error_message = "kubernetes_auth は pod_identity か oidc にする。"
  }
}

variable "oidc_jwks" {
  description = "kubernetes_auth が oidc のとき、k3s の ServiceAccount のトークンの公開鍵（kubectl get --raw /openid/v1/jwks の出力の JSON）。発行者の情報の置き場（S3）に置く（k3s.md §4）。空のときは鍵のない JWKS を置く（k3s を入れる前の 1 回目の apply で、発行者の URL を得るため）"
  type        = string
  default     = ""

  validation {
    condition     = var.oidc_jwks == "" || can(length(jsondecode(var.oidc_jwks).keys) > 0)
    error_message = "oidc_jwks は keys の配列を持つ JWKS の JSON にする。"
  }
}

variable "api_namespace" {
  description = "API の namespace（deploy/base の statecairn）"
  type        = string
  default     = "statecairn"
}

variable "api_service_account" {
  description = "API の ServiceAccount（deploy/base の statecairn-api）"
  type        = string
  default     = "statecairn-api"
}

variable "state_noncurrent_days" {
  description = "State 用バケットで、古い版（上書き・削除された版）を消すまでの日数"
  type        = number
  default     = 30

  validation {
    condition     = var.state_noncurrent_days >= 1 && floor(var.state_noncurrent_days) == var.state_noncurrent_days
    error_message = "state_noncurrent_days は 1 以上の整数にする。"
  }
}

variable "audit_retention_days" {
  description = "監査ログの Object Lock（コンプライアンスモード）の保持日数。書き込んだログは、この日数が過ぎるまで誰も消せない"
  type        = number
  default     = 365

  validation {
    condition     = var.audit_retention_days >= 1 && floor(var.audit_retention_days) == var.audit_retention_days
    error_message = "audit_retention_days は 1 以上の整数にする。"
  }
}

variable "key_admin_arns" {
  description = "KMS の鍵を管理できる IAM の主体の ARN（鍵の説明・ポリシーの変更・削除の予約など）。空なら、アカウントの IAM ポリシーで与えた主体だけ"
  type        = list(string)
  default     = []
}

variable "break_glass_arns" {
  description = "API のロールのほかに、State と秘密の復号・暗号化と、State 用バケットのオブジェクトの読み書きを許す IAM の主体の ARN（障害時の復旧用）。ワイルドカードを使える（ArnLike で照合する）。空なら API のロールだけ"
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for a in var.break_glass_arns : can(regex("^arn:[a-z-]+:iam::[0-9]{12}:", a))])
    error_message = "break_glass_arns には IAM の主体の ARN（arn:<partition>:iam::<アカウント ID>:…）を書く。"
  }
}

variable "gcp_credentials" {
  description = "Google Cloud の認証に使う、トークンの署名用の KMS の鍵を作るか"
  type        = bool
  default     = false
}

variable "key_generations" {
  description = <<-EOT
    鍵ごとの世代と、その状態。
    世代は 1 から順に、抜けなく書く。current はいちばん新しい世代で、別名が
    指し、API はそれで暗号化する。old は API が復号できる（付け替えが終わる
    まで残す）。disabled は無効にした鍵で、誰も使えない（有効に戻せる）。
    deleted にすると鍵の削除が予約される（待機期間 30 日。その後は戻せない）。
    deleted にするのは、disabled にして、いちばん長いバックアップの保持期間を
    過ぎてから。世代を一覧から外すことはできない（書き間違いで鍵が
    消えないように）
  EOT
  type        = map(map(string))
  default = {
    state   = { "1" = "current" }
    secrets = { "1" = "current" }
  }

  validation {
    condition = (
      length(setsubtract(keys(var.key_generations), ["state", "secrets"])) == 0 &&
      alltrue([for k in ["state", "secrets"] : contains(keys(var.key_generations), k)])
    )
    error_message = "key_generations には state と secrets の 2 つだけを書く。"
  }
  validation {
    condition = alltrue(flatten([
      for k, gens in var.key_generations : [
        for g, s in gens : can(regex("^[1-9][0-9]{0,2}$", g)) && contains(["current", "old", "disabled", "deleted"], s)
      ]
    ]))
    error_message = "世代は 0 で始まらない 1〜3 桁の数字、状態は current・old・disabled・deleted のどれか。"
  }
  validation {
    condition     = alltrue([for k, gens in var.key_generations : length([for g, s in gens : g if s == "current"]) == 1])
    error_message = "鍵ごとに current の世代はちょうど 1 つ。"
  }
  # 世代が 1 から N まで抜けなく並び、N が current であること。世代を一覧から
  # 外すと（鍵が destroy され、削除が予約される）ここで止まる。
  validation {
    condition = alltrue([
      for k, gens in var.key_generations :
      alltrue([for g in keys(gens) : try(tonumber(g), 0) >= 1 && try(tonumber(g), 0) <= length(gens)]) &&
      lookup(gens, tostring(length(gens)), "") == "current"
    ])
    error_message = "世代は 1 から順に抜けなく書き、いちばん新しい世代を current にする。鍵を消すときは一覧から外さず、deleted にする。"
  }
}

variable "rewrap_job" {
  description = <<-EOT
    鍵の入れ替えのジョブ（statecairn-api rewrap-keys）のロールを作る。key は state か secrets、from は
    old の世代、to は current の世代。作業が終わったら null に戻し、ロールを
    消す。null ならロールを作らない
  EOT
  type = object({
    key  = string
    from = string
    to   = string
  })
  default = null

  validation {
    condition = var.rewrap_job == null ? true : (
      contains(["state", "secrets"], var.rewrap_job.key) &&
      lookup(lookup(var.key_generations, var.rewrap_job.key, {}), var.rewrap_job.from, "") == "old" &&
      lookup(lookup(var.key_generations, var.rewrap_job.key, {}), var.rewrap_job.to, "") == "current"
    )
    error_message = "rewrap_job の key は state か secrets、from はその鍵の old の世代、to は current の世代。"
  }
}

variable "rewrap_service_account" {
  description = "鍵の入れ替えのジョブの ServiceAccount の名前（api_namespace の中。deploy/rewrap）。API の ServiceAccount と同じ名前は使えない"
  type        = string
  default     = "statecairn-rewrap"

  # API と同じ名前だと、API の Pod がジョブのロールを引き受けられる。
  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.rewrap_service_account)) && var.rewrap_service_account != var.api_service_account
    error_message = "rewrap_service_account は Kubernetes の名前の形で、api_service_account と違う名前にする。"
  }
}

variable "backup_retention_days" {
  description = "k3s の DB のバックアップを消すまでの日数。上書きされた版も、前の版になってから同じ日数だけ残す。kubernetes_auth が oidc のときだけ使う"
  type        = number
  default     = 35

  validation {
    condition     = var.backup_retention_days >= 1 && floor(var.backup_retention_days) == var.backup_retention_days
    error_message = "backup_retention_days は 1 以上の整数にする。"
  }
}

variable "backup_service_account" {
  description = "k3s の DB のバックアップの CronJob の ServiceAccount の名前（api_namespace の中）。API と鍵の入れ替えの ServiceAccount と同じ名前は使えない"
  type        = string
  default     = "statecairn-backup"

  validation {
    condition     = can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.backup_service_account)) && !contains([var.api_service_account, var.rewrap_service_account], var.backup_service_account)
    error_message = "backup_service_account は Kubernetes の名前の形で、api_service_account とも rewrap_service_account とも違う名前にする。"
  }
}

variable "db_restore" {
  description = "k3s の DB をバックアップから戻す作業のロールを作る。作業が終わったら false に戻し、ロールを消す。kubernetes_auth が oidc のときだけ"
  type        = bool
  default     = false

  validation {
    condition     = !var.db_restore || var.kubernetes_auth == "oidc"
    error_message = "db_restore は kubernetes_auth が oidc（k3s）のときだけ使える。EKS では RDS の機能で戻す。"
  }
}

variable "restore_service_account" {
  description = "k3s の DB を戻すジョブの ServiceAccount の名前（api_namespace の中）。API、バックアップ、鍵の入れ替えの ServiceAccount と同じ名前は使えない"
  type        = string
  default     = "statecairn-restore"

  # バックアップと同じ名前だと、毎日動く CronJob の Pod が戻す用のロールを
  # 引き受けられる。
  validation {
    condition = (can(regex("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$", var.restore_service_account)) &&
    !contains([var.api_service_account, var.backup_service_account, var.rewrap_service_account], var.restore_service_account))
    error_message = "restore_service_account は Kubernetes の名前の形で、api・backup・rewrap の ServiceAccount と違う名前にする。"
  }
}
