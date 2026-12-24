variable "cloudflare_account_id" {
  type = string
}

variable "cloudflare_api_token" {
  type      = string
  sensitive = true
}

variable "cloudflare_access_allowed_email" {
  type      = string
  sensitive = true
}

variable "cloudflare_access_github_idp_id" {
  type = string
}
