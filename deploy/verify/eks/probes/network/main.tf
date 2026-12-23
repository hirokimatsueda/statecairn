# ランナーの Pod からの外向きの通信（運用手順書 §9 の
# NetworkPolicy・IMDS）。宛先ごとに -var url=… で plan する
# （README §6）。届かない宛先は、タイムアウトか接続の拒否で plan が失敗する。
terraform {
  cloud {
    organization = "verify"
    workspaces {
      name = "probe-network"
    }
  }

  required_providers {
    http = {
      source  = "hashicorp/http"
      version = "~> 3.4"
    }
  }
}

variable "url" {
  description = "要求する URL"
  type        = string
}

data "http" "probe" {
  url                = var.url
  request_timeout_ms = 5000
}

output "status_code" {
  value = data.http.probe.status_code
}
