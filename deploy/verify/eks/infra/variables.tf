variable "region" {
  description = "リソースを作る Region"
  type        = string
  default     = "ap-northeast-1"
}

variable "name" {
  description = "クラスタなどの名前（statecairn のモジュールの name_prefix にも使う）。英小文字・数字・ハイフンで 3〜15 文字"
  type        = string
  default     = "sc-verify"

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,13}[a-z0-9]$", var.name))
    error_message = "name は英小文字・数字・ハイフンで 3〜15 文字にする。"
  }
}

variable "kubernetes_version" {
  description = "EKS の Kubernetes の版。作る日に EKS ユーザーガイドの「Kubernetes versions」で標準サポートの最新を確かめて指定する（1.30 以上）"
  type        = string

  validation {
    condition     = can(regex("^1\\.[0-9]+$", var.kubernetes_version)) && tonumber(split(".", var.kubernetes_version)[1]) >= 30
    error_message = "kubernetes_version は 1.30 以上（例 1.37）にする。"
  }
}

variable "vpc_cidr" {
  description = "VPC の CIDR。ランナーの NetworkPolicy が拒否する範囲（10/8 など）の中にする"
  type        = string
  default     = "10.0.0.0/16"
}

variable "instance_types" {
  description = "ノードのインスタンスの種類（スポット。どれかが空いていれば起動する）。ランナーの requests（CPU 500m、メモリ 1Gi）が入る大きさにする"
  type        = list(string)
  default     = ["t3.medium", "t3a.medium"]
}

variable "break_glass_arns" {
  description = "statecairn のモジュールの break_glass_arns。State 用バケットを空にして消すため、作業する主体（ロール）の ARN を入れる。IAM Identity Center のロールはパスを含むので、ワイルドカードで書ける"
  type        = list(string)
}

variable "plan_service_account" {
  description = "ランナーの plan 用の ServiceAccount の名前（statecairn-api runner-service-accounts が出すもの）。空なら runner-roles を作らない（当日、Project を作った後に指定して2回目の apply をする）"
  type        = string
  default     = ""
}

variable "apply_service_account" {
  description = "ランナーの apply 用の ServiceAccount の名前。plan_service_account と一緒に指定する"
  type        = string
  default     = ""
}
