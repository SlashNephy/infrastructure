package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/coreos/go-oidc/v3/oidc"
)

type config struct {
	ListenAddr string `env:"LISTEN_ADDR" envDefault:":8080"`
	// 検証済みのリクエストを転送する MCP サーバー。
	UpstreamURL url.URL `env:"UPSTREAM_URL,required"`
	// アクセストークンの発行者。ディスカバリ文書と JWKS はここから取得する。
	IssuerURL string `env:"ISSUER_URL,required"`
	// アクセストークンの aud。空にすると aud を検査しない。
	Audience string `env:"AUDIENCE"`
	// クライアントが接続する MCP エンドポイントの URL。Protected Resource Metadata の resource になる。
	ResourceURL  url.URL  `env:"RESOURCE_URL,required"`
	ResourceName string   `env:"RESOURCE_NAME" envDefault:"MCP Server"`
	Scopes       []string `env:"SCOPES" envDefault:"openid,profile,offline_access"`
	// 検証したアクセストークンを上流へ渡すヘッダー。空にすると上流へトークンを渡さない。
	TokenHeader string `env:"TOKEN_HEADER"`
	// クライアントから受け取っても上流へ渡さないヘッダー。
	StripHeaders []string `env:"STRIP_HEADERS"`
	// 上流が固定の Bearer トークンを要求するとき、その値を書いたファイル。上流へのリクエストの Authorization に載せる。
	UpstreamBearerTokenFile string `env:"UPSTREAM_BEARER_TOKEN_FILE"`
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	if err := run(); err != nil {
		slog.Error("failed to run", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := env.ParseAs[config]()
	if err != nil {
		return err
	}

	upstreamBearerToken, err := readUpstreamBearerToken(cfg.UpstreamBearerTokenFile)
	if err != nil {
		return err
	}

	provider, err := oidc.NewProvider(ctx, cfg.IssuerURL)
	if err != nil {
		return err
	}
	verifier := provider.Verifier(&oidc.Config{
		ClientID:          cfg.Audience,
		SkipClientIDCheck: cfg.Audience == "",
	})

	g, err := newGateway(provider, verifier, &gatewayConfig{
		Upstream:     &cfg.UpstreamURL,
		Resource:     &cfg.ResourceURL,
		ResourceName: cfg.ResourceName,
		Scopes:       cfg.Scopes,
		TokenHeader:  cfg.TokenHeader,
		StripHeaders: cfg.StripHeaders,

		UpstreamBearerToken: upstreamBearerToken,
	})
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           g.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", slog.String("addr", cfg.ListenAddr))
		errCh <- server.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// readUpstreamBearerToken は上流に渡す固定のトークンを読む。path が空なら、上流へ Authorization を渡さない。
func readUpstreamBearerToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read upstream bearer token: %w", err)
	}
	token := strings.TrimSpace(string(content))
	if token == "" {
		return "", fmt.Errorf("upstream bearer token file is empty: %s", path)
	}
	return token, nil
}
