# 管理系のホストの前に、authentik とは別の 2 枚目の認証として Cloudflare Access を置く。
# IdP を authentik にすると、authentik の認証を迂回されたときに Access も通ってしまうので、GitHub を使う。
locals {
  # public_paths は Access を通さないパス。IngressRoute で forward-auth を外しているルートに合わせる。
  # 完全一致で判定されるので、配下も含めるときは /webhook/* のように書く。
  access_applications = {
    "traefik.starry.blue" = {
      public_paths = [
        "/ping", # 外形監視
      ]
    }
  }
}

resource "cloudflare_zero_trust_access_policy" "admin" {
  account_id = var.cloudflare_account_id
  name       = "Admin"
  decision   = "allow"

  include = [{
    email = {
      email = var.cloudflare_access_allowed_email
    }
  }]
}

resource "cloudflare_zero_trust_access_application" "admin" {
  for_each = local.access_applications

  account_id = var.cloudflare_account_id
  name       = each.key
  type       = "self_hosted"
  domain     = each.key

  destinations = [{
    type = "public"
    uri  = each.key
    overrides = [for path in each.value.public_paths : {
      behavior     = "public"
      path_pattern = path
    }]
  }]

  allowed_idps              = [var.cloudflare_access_github_idp_id]
  auto_redirect_to_identity = true

  policies = [{
    id         = cloudflare_zero_trust_access_policy.admin.id
    precedence = 1
  }]
}
