package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// MCP の Authorization 仕様 (RFC 9728 の Protected Resource Metadata) に沿って、
// MCP サーバーの前段で OAuth のアクセストークンを検証するゲートウェイ。
// 検証したトークンは、上流が読むヘッダーへ移し替えて渡す。
type gateway struct {
	verifier *oidc.IDTokenVerifier
	proxy    *httputil.ReverseProxy
	upstream *url.URL
	client   *http.Client
	// 上流のリクエストの Authorization に載せる値。空なら載せない。
	upstreamAuthorization string

	resource                    *url.URL
	resourceMetadata            []byte
	authorizationServerMetadata []byte
	wwwAuthenticate             string
}

type gatewayConfig struct {
	Upstream     *url.URL
	Resource     *url.URL
	ResourceName string
	Scopes       []string
	TokenHeader  string
	StripHeaders []string
	// 上流が要求する固定の Bearer トークン。空なら上流へ Authorization を渡さない。
	UpstreamBearerToken string
}

type tokenContextKey struct{}

func newGateway(provider *oidc.Provider, verifier *oidc.IDTokenVerifier, config *gatewayConfig) (*gateway, error) {
	var providerClaims struct {
		Issuer string `json:"issuer"`
	}
	if err := provider.Claims(&providerClaims); err != nil {
		return nil, fmt.Errorf("failed to read provider metadata: %w", err)
	}

	// authentik のディスカバリ文書を、そのまま認可サーバーのメタデータとして返す。
	var authorizationServerMetadata json.RawMessage
	if err := provider.Claims(&authorizationServerMetadata); err != nil {
		return nil, fmt.Errorf("failed to read provider metadata: %w", err)
	}

	resourceMetadata, err := json.Marshal(map[string]any{
		"resource":                 config.Resource.String(),
		"authorization_servers":    []string{providerClaims.Issuer},
		"scopes_supported":         config.Scopes,
		"bearer_methods_supported": []string{"header"},
		"resource_name":            config.ResourceName,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal resource metadata: %w", err)
	}

	resourceMetadataURL := config.Resource.ResolveReference(&url.URL{
		Path: "/.well-known/oauth-protected-resource" + config.Resource.Path,
	})

	var upstreamAuthorization string
	if config.UpstreamBearerToken != "" {
		upstreamAuthorization = "Bearer " + config.UpstreamBearerToken
	}

	g := &gateway{
		verifier:                    verifier,
		upstream:                    config.Upstream,
		upstreamAuthorization:       upstreamAuthorization,
		client:                      &http.Client{Timeout: 5 * time.Second},
		resource:                    config.Resource,
		resourceMetadata:            resourceMetadata,
		authorizationServerMetadata: authorizationServerMetadata,
		wwwAuthenticate: fmt.Sprintf(
			`Bearer realm=%q, resource_metadata=%q`,
			config.ResourceName,
			resourceMetadataURL.String(),
		),
	}

	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// SetURL は Host ヘッダーも上流のものに書き換える。上流が Host を検査しても通るようにする。
			r.SetURL(config.Upstream)

			// 上流は利用者のトークンを、Authorization ではなく専用のヘッダーで受け取る。
			r.Out.Header.Del("Authorization")
			// ブラウザ向けの Origin 検査は、外部の公開ホスト名を知らない上流では必ず失敗する。
			// クライアントの認証はゲートウェイが済ませている。
			r.Out.Header.Del("Origin")
			for _, header := range config.StripHeaders {
				r.Out.Header.Del(header)
			}
			// 利用者のトークンとは別に、上流が自前の認証を持つときはゲートウェイの固定のトークンで通る。
			if g.upstreamAuthorization != "" {
				r.Out.Header.Set("Authorization", g.upstreamAuthorization)
			}
			// 上流が利用者のトークンを使わない (自前の認証情報で外部の API を呼ぶ) なら、トークンを渡さない。
			if config.TokenHeader == "" {
				return
			}
			if token, ok := r.In.Context().Value(tokenContextKey{}).(string); ok {
				r.Out.Header.Set(config.TokenHeader, token)
			}
		},
		// Streamable HTTP の SSE を溜め込まずに流す。
		FlushInterval: -1,
	}

	return g, nil
}

func (g *gateway) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", g.readyz)

	// クライアントは WWW-Authenticate の resource_metadata か、RFC 9728 の既定の場所から探す。
	mux.HandleFunc("GET /.well-known/oauth-protected-resource"+g.resource.Path, g.serveJSON(g.resourceMetadata))
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", g.serveJSON(g.resourceMetadata))
	// 古い仕様のクライアントは、認可サーバーのメタデータを MCP サーバーのオリジンから取りに来る。
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", g.serveJSON(g.authorizationServerMetadata))
	mux.HandleFunc("GET /.well-known/openid-configuration", g.serveJSON(g.authorizationServerMetadata))

	mux.Handle(g.resource.Path, g.authenticate(g.proxy))

	return mux
}

func (g *gateway) serveJSON(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

// readyz は上流が応答するかを返す。上流は Pod の loopback でしか待ち受けないため、
// kubelet の probe はゲートウェイを経由して確かめる。
func (g *gateway) readyz(w http.ResponseWriter, r *http.Request) {
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, g.upstream.JoinPath("/healthz").String(), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if g.upstreamAuthorization != "" {
		request.Header.Set("Authorization", g.upstreamAuthorization)
	}

	response, err := g.client.Do(request)
	if err != nil {
		http.Error(w, "upstream is not reachable", http.StatusServiceUnavailable)
		return
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		http.Error(w, fmt.Sprintf("upstream returned %d", response.StatusCode), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (g *gateway) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", g.wwwAuthenticate)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if _, err := g.verifier.Verify(r.Context(), token); err != nil {
			slog.InfoContext(r.Context(), "rejected an invalid token", slog.String("error", err.Error()))

			// error="invalid_token" を受けたクライアントは、リフレッシュトークンで取り直す。
			w.Header().Set("WWW-Authenticate", g.wwwAuthenticate+`, error="invalid_token"`)
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenContextKey{}, token)))
	})
}

func bearerToken(header string) (string, bool) {
	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}

	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	return token, true
}
