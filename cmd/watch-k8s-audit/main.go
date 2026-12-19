// watch-k8s-audit は kube-apiserver の audit webhook を受け、権限昇格などの重要な操作を Discord に通知する。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/caarlos0/env/v11"
)

type Config struct {
	DiscordWebhookID    string        `env:"DISCORD_WEBHOOK_ID,notEmpty"`
	DiscordWebhookToken string        `env:"DISCORD_WEBHOOK_TOKEN,notEmpty"`
	ListenAddress       string        `env:"LISTEN_ADDRESS" envDefault:":8080"`
	FlushInterval       time.Duration `env:"FLUSH_INTERVAL" envDefault:"30s"`
	SuppressFor         time.Duration `env:"SUPPRESS_FOR" envDefault:"10m"`
}

// maxBodyBytes は 1 回のリクエストで受け付ける本文の上限。kube-apiserver の batch の既定 (最大 400 件) に余裕を持たせる。
const maxBodyBytes = 32 << 20

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	config, err := env.ParseAs[Config]()
	if err != nil {
		slog.ErrorContext(ctx, "failed to parse environment variables", slog.String("error", err.Error()))
		os.Exit(1)
	}

	session, err := discordgo.New("")
	if err != nil {
		slog.ErrorContext(ctx, "failed to create Discord session", slog.String("error", err.Error()))
		os.Exit(1)
	}

	aggregator := NewAggregator(config.SuppressFor)
	sender := func(embeds []*discordgo.MessageEmbed) error {
		_, err := session.WebhookExecute(config.DiscordWebhookID, config.DiscordWebhookToken, false, &discordgo.WebhookParams{Embeds: embeds})
		return redactWebhookURL(err)
	}

	go runFlusher(ctx, aggregator, config.FlushInterval, sender)

	server := &http.Server{
		Addr:              config.ListenAddress,
		Handler:           newHandler(aggregator, time.Now),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	slog.InfoContext(ctx, "listening for audit events", slog.String("address", config.ListenAddress))
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.ErrorContext(ctx, "server stopped", slog.String("error", err.Error()))
		os.Exit(1)
	}

	// 終了前に溜まっている通知を送る
	flush(context.WithoutCancel(ctx), aggregator, sender)
}

func newHandler(aggregator *Aggregator, now func() time.Time) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /audit", func(w http.ResponseWriter, r *http.Request) {
		var list EventList
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&list); err != nil {
			slog.WarnContext(r.Context(), "failed to decode audit events", slog.String("error", err.Error()))
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}

		matched, invalid := 0, 0
		for _, raw := range list.Items {
			var event Event
			if err := json.Unmarshal(raw, &event); err != nil {
				invalid++
				continue
			}
			if rule, ok := Classify(&event); ok {
				aggregator.Add(rule, &event, now())
				matched++
			}
		}
		if invalid > 0 {
			slog.WarnContext(r.Context(), "skipped audit events that could not be decoded", slog.Int("invalid", invalid))
		}
		if matched > 0 {
			slog.InfoContext(r.Context(), "audit events matched", slog.Int("received", len(list.Items)), slog.Int("matched", matched))
		}

		w.WriteHeader(http.StatusOK)
	})

	return mux
}

func runFlusher(ctx context.Context, aggregator *Aggregator, interval time.Duration, sender func([]*discordgo.MessageEmbed) error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			flush(ctx, aggregator, sender)
		}
	}
}

func flush(ctx context.Context, aggregator *Aggregator, sender func([]*discordgo.MessageEmbed) error) {
	for _, batch := range BuildBatches(aggregator.Flush(time.Now())) {
		if err := sender(batch.Embeds); err == nil {
			continue
		} else if len(batch.Embeds) == 1 {
			requeue(ctx, aggregator, batch.Findings, err)
			continue
		}

		// 1 件の embed が拒否されただけで他の通知まで止まらないよう、1 件ずつ送り直す
		for i, embed := range batch.Embeds {
			if err := sender([]*discordgo.MessageEmbed{embed}); err != nil {
				requeue(ctx, aggregator, batch.Findings[i:i+1], err)
			}
		}
	}
}

// requeue は送れなかった通知を戻す。試みた回数が上限に達したものは、捨てたことをログに残す。
func requeue(ctx context.Context, aggregator *Aggregator, findings []*Finding, err error) {
	slog.ErrorContext(ctx, "failed to send Discord notification", slog.String("error", err.Error()), slog.Int("findings", len(findings)))
	for _, finding := range aggregator.Requeue(findings) {
		slog.ErrorContext(ctx, "dropped audit notification after retries",
			slog.String("rule", string(finding.Rule)),
			slog.String("user", finding.Event.User.Username),
			slog.String("verb", finding.Event.Verb),
			slog.String("auditID", finding.Event.AuditID),
			slog.Int("count", finding.Count),
		)
	}
}
