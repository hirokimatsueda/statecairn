# EKS 検証環境。フェーズの完了確認の日だけ作り、
# その日のうちに destroy する。手順は deploy/verify/eks/README.md。
#
# 作るもの: VPC（2 AZ、プライベートサブネットと NAT ゲートウェイ1つ）、EKS、
# マネージドノードグループ3つ（api、runner-plan、runner-apply）、ECR、
# 検証用の S3 バケット、deploy/terraform のモジュール（statecairn、
# runner-roles）。Kubernetes のオブジェクトは作らない（kubectl apply -k）。

terraform {
  required_version = ">= 1.10"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.73"
    }
  }
}

provider "aws" {
  region = var.region

  default_tags {
    tags = {
      Project = "statecairn"
      Purpose = "eks-verify"
    }
  }
}

data "aws_availability_zones" "available" {
  state = "available"
}

data "aws_partition" "current" {}

data "aws_caller_identity" "current" {}

locals {
  partition = data.aws_partition.current.partition
  # EKS はクラスタの作成に、異なる AZ の2つ以上のサブネットを求める
  # （EKS ユーザーガイド「VPC and subnet requirements」）。
  azs = slice(data.aws_availability_zones.available.names, 0, 2)
}
