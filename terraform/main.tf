terraform {
  required_version = "~> 1.17.0"

  cloud {
    organization = "StarryBlueSky"
    workspaces {
      name = "infrastructure"
    }
  }
}

module "starry-blue" {
  source = "./modules/starry-blue"

  cloudflare_account_id           = var.cloudflare_account_id
  cloudflare_api_token            = var.cloudflare_api_token
  cloudflare_access_allowed_email = var.cloudflare_access_allowed_email
  cloudflare_access_github_idp_id = var.cloudflare_access_github_idp_id
}
