package main

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Finding は通知する 1 件。同じ key のものはまとめて数える。
type Finding struct {
	Rule     Rule
	Event    *Event
	Count    int
	LastSeen time.Time
}

// key は同じ操作の繰り返しをまとめるための識別子。
func (f *Finding) key() string {
	ref := f.Event.ObjectRef
	if ref == nil {
		ref = &ObjectRef{}
	}

	return strings.Join([]string{
		string(f.Rule), effectiveUsername(f.Event), f.Event.Verb,
		ref.APIGroup, ref.Resource, ref.Subresource, ref.Namespace, ref.Name,
	}, "\x00")
}

// Aggregator は同じ操作の通知を、suppressFor の間は 1 回にまとめる。
// 抑止した分は、期限が切れた時点で回数を添えて 1 件として送る。
type Aggregator struct {
	mu          sync.Mutex
	suppressFor time.Duration
	pending     map[string]*Finding
	sent        map[string]*sentState
}

type sentState struct {
	at         time.Time
	suppressed *Finding
}

func NewAggregator(suppressFor time.Duration) *Aggregator {
	return &Aggregator{
		suppressFor: suppressFor,
		pending:     map[string]*Finding{},
		sent:        map[string]*sentState{},
	}
}

func (a *Aggregator) Add(rule Rule, event *Event, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()

	finding := &Finding{Rule: rule, Event: event, Count: 1, LastSeen: now}
	key := finding.key()

	if existing, ok := a.pending[key]; ok {
		existing.Count++
		existing.Event = event
		existing.LastSeen = now
		return
	}

	if state, ok := a.sent[key]; ok && now.Sub(state.at) < a.suppressFor {
		if state.suppressed == nil {
			state.suppressed = finding
		} else {
			state.suppressed.Count++
			state.suppressed.Event = event
			state.suppressed.LastSeen = now
		}
		return
	}

	a.pending[key] = finding
}

// Flush は送るべき通知を、古い順に取り出す。取り出したものは送信済みとして記録する。
func (a *Aggregator) Flush(now time.Time) []*Finding {
	a.mu.Lock()
	defer a.mu.Unlock()

	findings := make([]*Finding, 0, len(a.pending))
	for key, state := range a.sent {
		if now.Sub(state.at) < a.suppressFor {
			continue
		}
		if state.suppressed != nil {
			findings = append(findings, state.suppressed)
			a.sent[key] = &sentState{at: now}
			continue
		}
		// 期限が切れて抑止したものも無い記録は捨て、メモリが増え続けないようにする
		delete(a.sent, key)
	}

	for key, finding := range a.pending {
		findings = append(findings, finding)
		a.sent[key] = &sentState{at: now}
	}
	clear(a.pending)

	slices.SortFunc(findings, func(x, y *Finding) int {
		return x.LastSeen.Compare(y.LastSeen)
	})

	return findings
}

const maxEmbedsPerMessage = 10

// BuildEmbeds は通知を Discord の embed に変換する。
func BuildEmbeds(findings []*Finding) []*discordgo.MessageEmbed {
	embeds := make([]*discordgo.MessageEmbed, 0, len(findings))
	for _, finding := range findings {
		embeds = append(embeds, buildEmbed(finding))
	}

	return embeds
}

func buildEmbed(finding *Finding) *discordgo.MessageEmbed {
	event := finding.Event
	ref := event.ObjectRef
	if ref == nil {
		ref = &ObjectRef{}
	}

	target := ref.Resource
	if ref.APIGroup != "" {
		target = ref.Resource + "." + ref.APIGroup
	}
	if ref.Subresource != "" {
		target += "/" + ref.Subresource
	}
	object := ref.Name
	if ref.Namespace != "" {
		object = ref.Namespace + "/" + ref.Name
	}

	user := event.User.Username
	if event.ImpersonatedUser != nil && event.ImpersonatedUser.Username != "" {
		user = fmt.Sprintf("%s (as %s)", event.User.Username, event.ImpersonatedUser.Username)
	}

	status := "-"
	if event.ResponseStatus != nil {
		status = fmt.Sprintf("%d", event.ResponseStatus.Code)
	}

	fields := []*discordgo.MessageEmbedField{
		{Name: "User", Value: orDash(user), Inline: true},
		{Name: "Verb", Value: orDash(event.Verb), Inline: true},
		{Name: "Status", Value: status, Inline: true},
		{Name: "Resource", Value: orDash(target), Inline: true},
		{Name: "Object", Value: orDash(object), Inline: true},
		{Name: "Count", Value: fmt.Sprintf("%d", finding.Count), Inline: true},
		{Name: "Source IP", Value: orDash(strings.Join(event.SourceIPs, ", ")), Inline: true},
		{Name: "User-Agent", Value: truncate(orDash(event.UserAgent), 200), Inline: false},
	}
	if len(event.User.Groups) > 0 {
		fields = append(fields, &discordgo.MessageEmbedField{Name: "Groups", Value: truncate(strings.Join(event.User.Groups, ", "), 300)})
	}

	color := 0xFF9900 // オレンジ
	if finding.Rule == RuleAnonymous || finding.Rule == RuleHostPod {
		color = 0xFF0000 // 赤
	}

	timestamp := event.RequestReceivedTimestamp
	if timestamp.IsZero() {
		timestamp = finding.LastSeen
	}

	return &discordgo.MessageEmbed{
		Title:     string(finding.Rule),
		Color:     color,
		Fields:    fields,
		Timestamp: timestamp.Format(time.RFC3339),
		Footer:    &discordgo.MessageEmbedFooter{Text: event.AuditID},
	}
}

func orDash(value string) string {
	if value == "" {
		return "-"
	}

	return value
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}

	return string(runes[:limit-1]) + "…"
}

// redactWebhookURL はエラーから Webhook のリクエスト URL を取り除く。
// discordgo は Webhook のトークンを URL のパスに埋め込み、*url.Error の Error() は URL を含むため、そのままログに出すとトークンが漏れる。
func redactWebhookURL(err error) error {
	var urlError *url.Error
	if !errors.As(err, &urlError) {
		return err
	}

	return fmt.Errorf("%s Discord webhook: %w", urlError.Op, urlError.Err)
}
