# 管理系のホストの前に、authentik とは別の 2 枚目の認証として Cloudflare Access を置く。
# IdP を authentik にすると、authentik の認証を迂回されたときに Access も通ってしまうので、
# Zero Trust に標準で用意されている Cloudflare アカウントのログインを使う。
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

  cloudflare_idp_id = one([
    for idp in data.cloudflare_zero_trust_access_identity_providers.all.result : idp.id
    if idp.type == "cloudflare"
  ])
}

data "cloudflare_zero_trust_access_identity_providers" "all" {
  account_id = var.cloudflare_account_id
}

# メールアドレスは変わりうるので条件にせず、Cloudflare アカウントのメンバーであることを条件にする。
# アカウントにメンバーを足すと、そのメンバーも通れるようになる。
resource "cloudflare_zero_trust_access_policy" "admin" {
  account_id = var.cloudflare_account_id
  name       = "Admin"
  decision   = "allow"

  include = [{
    cloudflare_account_member = {
      account_id = var.cloudflare_account_id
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

  allowed_idps              = [local.cloudflare_idp_id]
  auto_redirect_to_identity = true

  policies = [{
    id         = cloudflare_zero_trust_access_policy.admin.id
    precedence = 1
  }]
}
