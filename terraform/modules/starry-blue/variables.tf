variable "cloudflare_account_id" {
  description = "Cloudflare account ID that owns the Access applications"
  type        = string
}

variable "cloudflare_api_token" {
  description = "Cloudflare API token with the Access: Apps and Policies Edit permission"
  type        = string
  sensitive   = true
}

# このリポジトリは公開されているので、メールアドレスは HCP Terraform の変数で渡す。
variable "cloudflare_access_allowed_email" {
  description = "Primary email address of the GitHub account allowed to log in"
  type        = string
  sensitive   = true
}

# GitHub の client secret を state に残さないため、IdP はダッシュボードで作り、ID だけを受け取る。
variable "cloudflare_access_github_idp_id" {
  description = "ID of the GitHub identity provider in Cloudflare Zero Trust"
  type        = string
}
