package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAudience = "test-client"

// testIssuer はディスカバリ文書と JWKS を返す、最小限の OIDC プロバイダ。
type testIssuer struct {
	server *httptest.Server
	key    *ecdsa.PrivateKey
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	issuer := &testIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                issuer.server.URL,
			"authorization_endpoint":                issuer.server.URL + "/authorize",
			"token_endpoint":                        issuer.server.URL + "/token",
			"jwks_uri":                              issuer.server.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"ES256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &key.PublicKey, KeyID: "test", Algorithm: "ES256", Use: "sig"},
		}})
	})
	issuer.server = httptest.NewServer(mux)
	t.Cleanup(issuer.server.Close)

	return issuer
}

func (i *testIssuer) sign(t *testing.T, key *ecdsa.PrivateKey, claims *jwt.Claims) string {
	t.Helper()

	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "test"),
	)
	require.NoError(t, err)

	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(t, err)
	return token
}

func (i *testIssuer) validClaims() *jwt.Claims {
	return &jwt.Claims{
		Issuer:   i.server.URL,
		Subject:  "user",
		Audience: jwt.Audience{testAudience},
		IssuedAt: jwt.NewNumericDate(time.Now()),
		Expiry:   jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}
}

// upstreamRequest は上流が受け取ったリクエストを記録する。
type upstreamRequest struct {
	host    string
	path    string
	headers http.Header
	body    string
}

// testUpstreamToken は、上流が固定の Bearer トークンを要求するときの値。
const testUpstreamToken = "upstream-secret"

func newTestGateway(t *testing.T, issuer *testIssuer, tokenHeader string, options ...func(*gatewayConfig)) (http.Handler, <-chan *upstreamRequest) {
	t.Helper()

	config := &gatewayConfig{
		ResourceName: "Test MCP",
		Scopes:       []string{"openid", "profile"},
		TokenHeader:  tokenHeader,
		StripHeaders: []string{"X-Upstream-Base-Url"},
	}
	for _, option := range options {
		option(config)
	}

	received := make(chan *upstreamRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 固定のトークンを要求する上流は、トークンが無ければヘルスチェックにも応じない。
		if config.UpstreamBearerToken != "" && r.Header.Get("Authorization") != "Bearer "+config.UpstreamBearerToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}

		body, _ := io.ReadAll(r.Body)
		received <- &upstreamRequest{host: r.Host, path: r.URL.Path, headers: r.Header.Clone(), body: string(body)}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)

	ctx := t.Context()
	provider, err := oidc.NewProvider(ctx, issuer.server.URL)
	require.NoError(t, err)

	upstreamURL, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	resourceURL, err := url.Parse("https://mcp.example.com/mcp")
	require.NoError(t, err)

	config.Upstream = upstreamURL
	config.Resource = resourceURL
	g, err := newGateway(provider, provider.Verifier(&oidc.Config{ClientID: testAudience}), config)
	require.NoError(t, err)

	return g.handler(), received
}

func TestGatewayAuthentication(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	const resourceMetadata = `resource_metadata="https://mcp.example.com/.well-known/oauth-protected-resource/mcp"`

	tests := []struct {
		name          string
		authorization func(t *testing.T) string
		wantStatus    int
		// 401 のとき、WWW-Authenticate に含まれるべき文字列。
		wantChallenge []string
		// 401 のとき、WWW-Authenticate に含まれてはならない文字列。
		wantNoChallenge []string
	}{
		{
			name:            "no authorization header",
			authorization:   func(*testing.T) string { return "" },
			wantStatus:      http.StatusUnauthorized,
			wantChallenge:   []string{`Bearer realm="Test MCP"`, resourceMetadata},
			wantNoChallenge: []string{"invalid_token"},
		},
		{
			name:            "non-bearer scheme",
			authorization:   func(*testing.T) string { return "Basic dXNlcjpwYXNz" },
			wantStatus:      http.StatusUnauthorized,
			wantChallenge:   []string{resourceMetadata},
			wantNoChallenge: []string{"invalid_token"},
		},
		{
			name:          "malformed token",
			authorization: func(*testing.T) string { return "Bearer not-a-jwt" },
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: []string{resourceMetadata, `error="invalid_token"`},
		},
		{
			name: "signed by an unknown key",
			authorization: func(t *testing.T) string {
				return "Bearer " + issuer.sign(t, otherKey, issuer.validClaims())
			},
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: []string{`error="invalid_token"`},
		},
		{
			name: "issued by another issuer",
			authorization: func(t *testing.T) string {
				claims := issuer.validClaims()
				claims.Issuer = "https://evil.example.com/"
				return "Bearer " + issuer.sign(t, issuer.key, claims)
			},
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: []string{`error="invalid_token"`},
		},
		{
			name: "issued for another audience",
			authorization: func(t *testing.T) string {
				claims := issuer.validClaims()
				claims.Audience = jwt.Audience{"another-client"}
				return "Bearer " + issuer.sign(t, issuer.key, claims)
			},
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: []string{`error="invalid_token"`},
		},
		{
			name: "expired",
			authorization: func(t *testing.T) string {
				claims := issuer.validClaims()
				claims.IssuedAt = jwt.NewNumericDate(time.Now().Add(-2 * time.Hour))
				claims.Expiry = jwt.NewNumericDate(time.Now().Add(-time.Hour))
				return "Bearer " + issuer.sign(t, issuer.key, claims)
			},
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: []string{`error="invalid_token"`},
		},
		{
			name: "valid token",
			authorization: func(t *testing.T) string {
				return "Bearer " + issuer.sign(t, issuer.key, issuer.validClaims())
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "valid token with lowercase scheme",
			authorization: func(t *testing.T) string {
				return "bearer " + issuer.sign(t, issuer.key, issuer.validClaims())
			},
			wantStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler, _ := newTestGateway(t, issuer, "X-Upstream-Token")
			request := httptest.NewRequest(http.MethodPost, "https://mcp.example.com/mcp", strings.NewReader(`{}`))
			if authorization := tt.authorization(t); authorization != "" {
				request.Header.Set("Authorization", authorization)
			}
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, tt.wantStatus, recorder.Code)
			challenge := recorder.Header().Get("WWW-Authenticate")
			for _, want := range tt.wantChallenge {
				assert.Contains(t, challenge, want)
			}
			for _, unwanted := range tt.wantNoChallenge {
				assert.NotContains(t, challenge, unwanted)
			}
		})
	}
}

func TestGatewayForwardsVerifiedToken(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)

	tests := []struct {
		name        string
		tokenHeader string
		// 上流が X-Upstream-Token で受け取るべき値。空ならトークンを渡さない。
		wantForwardedToken bool
	}{
		{name: "token header configured", tokenHeader: "X-Upstream-Token", wantForwardedToken: true},
		{name: "token header omitted", tokenHeader: "", wantForwardedToken: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler, received := newTestGateway(t, issuer, tt.tokenHeader)
			token := issuer.sign(t, issuer.key, issuer.validClaims())

			request := httptest.NewRequest(http.MethodPost, "https://mcp.example.com/mcp", strings.NewReader(`{"jsonrpc":"2.0"}`))
			request.Header.Set("Authorization", "Bearer "+token)
			request.Header.Set("Origin", "https://claude.ai")
			request.Header.Set("Mcp-Protocol-Version", "2025-06-18")
			// クライアントが上流向けのヘッダーを直接送っても、上書き・除去されなければならない。
			request.Header.Set("X-Upstream-Base-Url", "https://evil.example.com")
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			got := <-received
			assert.Equal(t, "/mcp", got.path)
			assert.Equal(t, `{"jsonrpc":"2.0"}`, got.body)
			assert.True(t, strings.HasPrefix(got.host, "127.0.0.1:"), "host should be rewritten to the upstream: %s", got.host)
			assert.Empty(t, got.headers.Get("Authorization"))
			assert.Empty(t, got.headers.Get("Origin"))
			assert.Empty(t, got.headers.Get("X-Upstream-Base-Url"))
			assert.Equal(t, "2025-06-18", got.headers.Get("Mcp-Protocol-Version"))

			if tt.wantForwardedToken {
				assert.Equal(t, []string{token}, got.headers.Values("X-Upstream-Token"))
				return
			}
			// トークンはどのヘッダーにも載せない。
			for name, values := range got.headers {
				for _, value := range values {
					assert.NotContains(t, value, token, "header %s should not carry the token", name)
				}
			}
		})
	}
}

func TestGatewayOverwritesForgedTokenHeader(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)
	handler, received := newTestGateway(t, issuer, "X-Upstream-Token")
	token := issuer.sign(t, issuer.key, issuer.validClaims())

	request := httptest.NewRequest(http.MethodPost, "https://mcp.example.com/mcp", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Upstream-Token", "forged")
	recorder := httptest.NewRecorder()

	handler.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, []string{token}, (<-received).headers.Values("X-Upstream-Token"))
}

func TestGatewayMetadata(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)
	handler, _ := newTestGateway(t, issuer, "X-Upstream-Token")

	tests := []struct {
		name string
		path string
		want map[string]any
	}{
		{
			name: "protected resource metadata for the endpoint",
			path: "/.well-known/oauth-protected-resource/mcp",
			want: map[string]any{
				"resource":                 "https://mcp.example.com/mcp",
				"authorization_servers":    []any{issuer.server.URL},
				"scopes_supported":         []any{"openid", "profile"},
				"bearer_methods_supported": []any{"header"},
				"resource_name":            "Test MCP",
			},
		},
		{
			name: "protected resource metadata at the root",
			path: "/.well-known/oauth-protected-resource",
			want: map[string]any{
				"resource":                 "https://mcp.example.com/mcp",
				"authorization_servers":    []any{issuer.server.URL},
				"scopes_supported":         []any{"openid", "profile"},
				"bearer_methods_supported": []any{"header"},
				"resource_name":            "Test MCP",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://mcp.example.com"+tt.path, nil))

			require.Equal(t, http.StatusOK, recorder.Code)
			assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			var got map[string]any
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &got))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGatewayAuthorizationServerMetadata(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)
	handler, _ := newTestGateway(t, issuer, "X-Upstream-Token")

	tests := []struct {
		name string
		path string
	}{
		{name: "RFC 8414", path: "/.well-known/oauth-authorization-server"},
		{name: "OpenID Connect Discovery", path: "/.well-known/openid-configuration"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://mcp.example.com"+tt.path, nil))

			require.Equal(t, http.StatusOK, recorder.Code)
			var got map[string]any
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &got))
			assert.Equal(t, issuer.server.URL, got["issuer"])
			assert.Equal(t, issuer.server.URL+"/authorize", got["authorization_endpoint"])
		})
	}
}

func TestGatewayRejectsUnknownPaths(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)
	handler, _ := newTestGateway(t, issuer, "X-Upstream-Token")
	token := issuer.sign(t, issuer.key, issuer.validClaims())

	tests := []struct {
		name string
		path string
	}{
		{name: "upstream path other than the endpoint", path: "/messages"},
		{name: "sub path of the endpoint", path: "/mcp/extra"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			request := httptest.NewRequest(http.MethodPost, "https://mcp.example.com"+tt.path, nil)
			request.Header.Set("Authorization", "Bearer "+token)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			assert.Equal(t, http.StatusNotFound, recorder.Code)
		})
	}
}

func TestGatewayReadiness(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)

	tests := []struct {
		name                string
		upstreamBearerToken string
	}{
		{name: "upstream without authentication", upstreamBearerToken: ""},
		{name: "upstream requiring a bearer token", upstreamBearerToken: testUpstreamToken},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler, _ := newTestGateway(t, issuer, "X-Upstream-Token", func(c *gatewayConfig) {
				c.UpstreamBearerToken = tt.upstreamBearerToken
			})

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://mcp.example.com/readyz", nil))

			assert.Equal(t, http.StatusOK, recorder.Code)
		})
	}
}

func TestGatewayForwardsUpstreamBearerToken(t *testing.T) {
	t.Parallel()

	issuer := newTestIssuer(t)

	tests := []struct {
		name        string
		tokenHeader string
	}{
		{name: "user token withheld", tokenHeader: ""},
		{name: "user token in a dedicated header", tokenHeader: "X-Upstream-Token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler, received := newTestGateway(t, issuer, tt.tokenHeader, func(c *gatewayConfig) {
				c.UpstreamBearerToken = testUpstreamToken
			})
			token := issuer.sign(t, issuer.key, issuer.validClaims())

			request := httptest.NewRequest(http.MethodPost, "https://mcp.example.com/mcp", strings.NewReader(`{}`))
			request.Header.Set("Authorization", "Bearer "+token)
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			got := <-received
			// 利用者のトークンではなく、ゲートウェイの固定のトークンを Authorization に載せる。
			assert.Equal(t, []string{"Bearer " + testUpstreamToken}, got.headers.Values("Authorization"))
			if tt.tokenHeader != "" {
				assert.Equal(t, []string{token}, got.headers.Values(tt.tokenHeader))
			}
		})
	}
}

func TestReadUpstreamBearerToken(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content *string
		want    string
		wantErr bool
	}{
		{name: "not configured", content: nil, want: ""},
		{name: "trailing newline is trimmed", content: new("secret\n"), want: "secret"},
		{name: "empty file", content: new("\n"), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var path string
			if tt.content != nil {
				path = filepath.Join(t.TempDir(), "token")
				require.NoError(t, os.WriteFile(path, []byte(*tt.content), 0o600))
			}

			got, err := readUpstreamBearerToken(path)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadUpstreamBearerTokenMissingFile(t *testing.T) {
	t.Parallel()

	_, err := readUpstreamBearerToken(filepath.Join(t.TempDir(), "missing"))

	assert.Error(t, err)
}
