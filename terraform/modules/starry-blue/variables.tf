variable "cloudflare_account_id" {
  description = "Cloudflare account ID that owns the Access applications"
  type        = string
}

variable "cloudflare_api_token" {
  description = "Cloudflare API token with Access: Apps and Policies Edit and Access: Identity Providers Read"
  type        = string
  sensitive   = true
}
