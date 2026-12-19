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
	// Attempts は送信に失敗した回数。maxSendAttempts に達したら諦める
	Attempts int
}

// maxSendAttempts は 1 件の通知の送信を試みる上限。送れない通知が溜まり続けないようにする
const maxSendAttempts = 5

// key は同じ操作の繰り返しをまとめるための識別子。
func (f *Finding) key() string {
	ref := f.Event.ObjectRef
	if ref == nil {
		ref = &ObjectRef{}
	}

	return strings.Join([]string{
		string(f.Rule), f.Event.User.Username, effectiveUsername(f.Event), f.Event.Verb,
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

// Requeue は送れなかった通知を戻し、次の Flush で送り直す。試みた回数が上限に達したものは返す。
func (a *Aggregator) Requeue(findings []*Finding) []*Finding {
	a.mu.Lock()
	defer a.mu.Unlock()

	dropped := []*Finding{}
	for _, finding := range findings {
		finding.Attempts++
		if finding.Attempts >= maxSendAttempts {
			dropped = append(dropped, finding)
			continue
		}

		key := finding.key()
		// 送信中に届いて抑止に回った分も、戻す通知に足す
		if state, ok := a.sent[key]; ok && state.suppressed != nil {
			mergeFinding(finding, state.suppressed)
		}
		delete(a.sent, key)

		if existing, ok := a.pending[key]; ok {
			mergeFinding(existing, finding)
			continue
		}
		a.pending[key] = finding
	}

	return dropped
}

// mergeFinding は src の回数を dst に足し、新しいほうのイベントを残す。
func mergeFinding(dst, src *Finding) {
	dst.Count += src.Count
	dst.Attempts = max(dst.Attempts, src.Attempts)
	if src.LastSeen.After(dst.LastSeen) {
		dst.Event = src.Event
		dst.LastSeen = src.LastSeen
	}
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

// Discord の embed の上限。https://discord.com/developers/docs/resources/message#embed-object-embed-limits
const (
	maxEmbedsPerMessage = 10
	maxCharsPerMessage  = 6000
	maxFieldValueChars  = 1024
)

// Batch は 1 回の送信にまとめる embed と、その元になった通知。
type Batch struct {
	Embeds   []*discordgo.MessageEmbed
	Findings []*Finding
}

// BuildBatches は通知を Discord の embed に変換し、1 回の送信の上限 (件数と文字数) に収まるように分ける。
func BuildBatches(findings []*Finding) []*Batch {
	batches := []*Batch{}
	current := &Batch{}
	size := 0
	for _, finding := range findings {
		embed := buildEmbed(finding)
		embedSize := embedChars(embed)
		if len(current.Embeds) > 0 && (len(current.Embeds) >= maxEmbedsPerMessage || size+embedSize > maxCharsPerMessage) {
			batches = append(batches, current)
			current = &Batch{}
			size = 0
		}
		current.Embeds = append(current.Embeds, embed)
		current.Findings = append(current.Findings, finding)
		size += embedSize
	}
	if len(current.Embeds) > 0 {
		batches = append(batches, current)
	}

	return batches
}

func embedChars(embed *discordgo.MessageEmbed) int {
	size := len([]rune(embed.Title)) + len([]rune(embed.Description))
	if embed.Footer != nil {
		size += len([]rune(embed.Footer.Text))
	}
	for _, field := range embed.Fields {
		size += len([]rune(field.Name)) + len([]rune(field.Value))
	}

	return size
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
		{Name: "User-Agent", Value: orDash(event.UserAgent), Inline: false},
	}
	if groups := strings.Join(event.User.Groups, ", "); strings.TrimSpace(groups) != "" {
		fields = append(fields, &discordgo.MessageEmbedField{Name: "Groups", Value: groups})
	}

	// 値はリクエストを送った側が決められるので、長い値で embed が上限を超えて送れなくならないよう切り詰める
	for _, field := range fields {
		limit := 200
		if field.Name == "User" || field.Name == "Object" || field.Name == "Groups" {
			limit = 300
		}
		field.Value = truncate(field.Value, min(limit, maxFieldValueChars))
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
		Title:     truncate(string(finding.Rule), 256),
		Color:     color,
		Fields:    fields,
		Timestamp: timestamp.Format(time.RFC3339),
		Footer:    &discordgo.MessageEmbedFooter{Text: truncate(event.AuditID, 100)},
	}
}

func orDash(value string) string {
	// Discord は空白だけの値を受け付けない
	if strings.TrimSpace(value) == "" {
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
