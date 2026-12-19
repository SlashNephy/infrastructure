package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newEvent(username, verb string, ref *ObjectRef, code int) *Event {
	return &Event{
		AuditID:        "test",
		Stage:          "ResponseComplete",
		Verb:           verb,
		User:           UserInfo{Username: username},
		ObjectRef:      ref,
		ResponseStatus: &ResponseStatus{Code: code},
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()

	privileged := true
	hostPathPod := &PodObject{Kind: "Pod", Spec: PodSpec{Volumes: []Volume{{Name: "host", HostPath: &struct{}{}}}}}
	privilegedPod := &PodObject{Kind: "Pod", Spec: PodSpec{Containers: []Container{{Name: "app", SecurityContext: &SecurityContext{Privileged: &privileged}}}}}
	plainPod := &PodObject{Kind: "Pod", Spec: PodSpec{Containers: []Container{{Name: "app"}}}}

	withBody := func(event *Event, body *PodObject) *Event {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		event.RequestObject = raw
		return event
	}
	withRawBody := func(event *Event, raw string) *Event {
		event.RequestObject = json.RawMessage(raw)
		return event
	}
	withStage := func(event *Event, stage string) *Event {
		event.Stage = stage
		return event
	}
	impersonating := func(event *Event, as string) *Event {
		event.ImpersonatedUser = &UserInfo{Username: as}
		return event
	}

	pods := &ObjectRef{Resource: "pods", Namespace: "default", Name: "app"}
	exec := &ObjectRef{Resource: "pods", Namespace: "default", Name: "app", Subresource: "exec"}
	clusterRoleBinding := &ObjectRef{Resource: "clusterrolebindings", APIGroup: "rbac.authorization.k8s.io", Name: "evil"}
	secret := &ObjectRef{Resource: "secrets", Namespace: "authentik", Name: "authentik"}
	configMap := &ObjectRef{Resource: "configmaps", Namespace: "default", Name: "app"}

	tests := []struct {
		name     string
		event    *Event
		expected Rule
		matched  bool
	}{
		{name: "匿名で成功したアクセスを通知する", event: newEvent("system:anonymous", "get", nil, 200), expected: RuleAnonymous, matched: true},
		{name: "匿名で拒否されたアクセスは通知しない", event: newEvent("system:anonymous", "get", nil, 403)},
		{name: "exec を通知する", event: newEvent("kubernetes-admin", "create", exec, 101), expected: RuleExec, matched: true},
		{name: "ServiceAccount による exec も通知する", event: newEvent("system:serviceaccount:ns:sa", "get", exec, 101), expected: RuleExec, matched: true},
		{name: "拒否された exec は人による変更として通知する", event: newEvent("kubernetes-admin", "create", exec, 403), expected: RuleHumanWrite, matched: true},
		{name: "ServiceAccount による RBAC の変更を通知する", event: newEvent("system:serviceaccount:argo-cd:controller", "create", clusterRoleBinding, 201), expected: RuleRBAC, matched: true},
		{name: "kube-apiserver 自身による RBAC の更新は通知しない", event: newEvent("system:apiserver", "update", clusterRoleBinding, 200)},
		{name: "失敗した ServiceAccount の RBAC 変更は通知しない", event: newEvent("system:serviceaccount:ns:sa", "create", clusterRoleBinding, 403)},
		{name: "hostPath 付きの Pod を直接作ったら通知する", event: withBody(newEvent("system:serviceaccount:ns:sa", "create", pods, 201), hostPathPod), expected: RuleHostPod, matched: true},
		{name: "特権の Pod を直接作ったら通知する", event: withBody(newEvent("system:serviceaccount:ns:sa", "create", pods, 201), privilegedPod), expected: RuleHostPod, matched: true},
		{name: "コントローラが作るホストアクセスの Pod は通知しない", event: withBody(newEvent("system:serviceaccount:kube-system:daemonset-controller", "create", pods, 201), privilegedPod)},
		{name: "ServiceAccount が作る普通の Pod は通知しない", event: withBody(newEvent("system:serviceaccount:ns:sa", "create", pods, 201), plainPod)},
		{name: "人による Secret の読み取りを通知する", event: newEvent("kubernetes-admin", "get", secret, 200), expected: RuleSecretRead, matched: true},
		{name: "ServiceAccount による Secret の読み取りは通知しない", event: newEvent("system:serviceaccount:traefik:traefik", "list", secret, 200)},
		{name: "人による変更を通知する", event: newEvent("kubernetes-admin", "patch", configMap, 200), expected: RuleHumanWrite, matched: true},
		{name: "authentik のユーザーによる拒否された変更も通知する", event: newEvent("authentik:nocturna", "delete", configMap, 403), expected: RuleHumanWrite, matched: true},
		{name: "人による読み取りは通知しない", event: newEvent("kubernetes-admin", "get", configMap, 200)},
		{name: "ServiceAccount による変更は通知しない", event: newEvent("system:serviceaccount:ns:sa", "patch", configMap, 200)},
		{name: "人が ServiceAccount になりすました変更も人による変更として通知する", event: impersonating(newEvent("kubernetes-admin", "patch", configMap, 200), "system:serviceaccount:ns:sa"), expected: RuleHumanWrite, matched: true},
		{name: "ServiceAccount が人になりすました Secret の読み取りを通知する", event: impersonating(newEvent("system:serviceaccount:ns:sa", "get", secret, 200), "kubernetes-admin"), expected: RuleSecretRead, matched: true},
		{name: "kube-apiserver になりすました RBAC の変更は除外しない", event: impersonating(newEvent("system:serviceaccount:ns:sa", "create", clusterRoleBinding, 201), "system:apiserver"), expected: RuleRBAC, matched: true},
		{name: "コントローラになりすましたホストアクセスの Pod の作成は除外しない", event: impersonating(withBody(newEvent("system:serviceaccount:ns:sa", "create", pods, 201), privilegedPod), "system:serviceaccount:kube-system:daemonset-controller"), expected: RuleHostPod, matched: true},
		{name: "人がなりすました読み取りを通知する", event: impersonating(newEvent("kubernetes-admin", "get", configMap, 200), "system:serviceaccount:ns:sa"), expected: RuleImpersonation, matched: true},
		{name: "本文を読めない Pod の作成は通知する", event: withRawBody(newEvent("system:serviceaccount:ns:sa", "create", pods, 201), `{"spec":"broken"}`), expected: RuleHostPod, matched: true},
		{name: "完了していないステージは見ない", event: withStage(newEvent("kubernetes-admin", "create", exec, 101), "ResponseStarted")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rule, matched := Classify(tt.event)
			assert.Equal(t, tt.matched, matched)
			assert.Equal(t, tt.expected, rule)
		})
	}
}

func TestAggregator(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	configMap := &ObjectRef{Resource: "configmaps", Namespace: "default", Name: "app"}
	other := &ObjectRef{Resource: "configmaps", Namespace: "default", Name: "other"}

	type step struct {
		// add は、この時点 (base からの経過) に追加する操作。nil なら追加しない
		add *ObjectRef
		at  time.Duration
		// flush が true なら、この時点で取り出し、counts と比べる
		flush  bool
		counts []int
	}

	tests := []struct {
		name  string
		steps []step
	}{
		{
			name: "同じ間隔内の同じ操作は 1 件にまとめて数える",
			steps: []step{
				{add: configMap, at: 0},
				{add: configMap, at: time.Second},
				{at: 2 * time.Second, flush: true, counts: []int{2}},
			},
		},
		{
			name: "別の操作は別に通知する",
			steps: []step{
				{add: configMap, at: 0},
				{add: other, at: time.Second},
				{at: 2 * time.Second, flush: true, counts: []int{1, 1}},
			},
		},
		{
			name: "送った後の抑止期間中は通知せず、期限後に回数を添えて送る",
			steps: []step{
				{add: configMap, at: 0},
				{at: time.Second, flush: true, counts: []int{1}},
				{add: configMap, at: time.Minute},
				{add: configMap, at: 2 * time.Minute},
				{at: 3 * time.Minute, flush: true, counts: []int{}},
				{at: 11 * time.Minute, flush: true, counts: []int{2}},
			},
		},
		{
			name: "抑止期間が過ぎた後の操作はすぐに通知する",
			steps: []step{
				{add: configMap, at: 0},
				{at: time.Second, flush: true, counts: []int{1}},
				{at: 11 * time.Minute, flush: true, counts: []int{}},
				{add: configMap, at: 12 * time.Minute},
				{at: 12*time.Minute + time.Second, flush: true, counts: []int{1}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aggregator := NewAggregator(10 * time.Minute)
			for _, s := range tt.steps {
				now := base.Add(s.at)
				if s.add != nil {
					aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", s.add, 200), now)
				}
				if s.flush {
					counts := []int{}
					for _, finding := range aggregator.Flush(now) {
						counts = append(counts, finding.Count)
					}
					assert.Equal(t, s.counts, counts)
				}
			}
		})
	}
}

func TestHandler(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
		wantFound  int
	}{
		{
			name:   "EventList のうち通知の対象だけを溜める",
			method: http.MethodPost,
			path:   "/audit",
			body: `{"kind":"EventList","apiVersion":"audit.k8s.io/v1","items":[
				{"auditID":"a","stage":"ResponseComplete","verb":"patch","user":{"username":"kubernetes-admin"},"objectRef":{"resource":"configmaps","namespace":"default","name":"app"},"responseStatus":{"code":200}},
				{"auditID":"b","stage":"ResponseComplete","verb":"list","user":{"username":"system:serviceaccount:ns:sa"},"objectRef":{"resource":"pods"},"responseStatus":{"code":200}}
			]}`,
			wantStatus: http.StatusOK,
			wantFound:  1,
		},
		{name: "壊れた本文は 400 を返す", method: http.MethodPost, path: "/audit", body: `{`, wantStatus: http.StatusBadRequest},
		{
			name:   "形の違うイベントがあっても他のイベントは捨てない",
			method: http.MethodPost,
			path:   "/audit",
			body: `{"items":[
				{"auditID":"bad","stage":"ResponseComplete","verb":["not","a","string"]},
				{"auditID":"a","stage":"ResponseComplete","verb":"patch","user":{"username":"kubernetes-admin"},"objectRef":{"resource":"configmaps","namespace":"default","name":"app"},"responseStatus":{"code":200}}
			]}`,
			wantStatus: http.StatusOK,
			wantFound:  1,
		},
		{name: "ヘルスチェックは 200 を返す", method: http.MethodGet, path: "/healthz", wantStatus: http.StatusOK},
		{name: "audit は POST だけを受ける", method: http.MethodGet, path: "/audit", wantStatus: http.StatusMethodNotAllowed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aggregator := NewAggregator(10 * time.Minute)
			handler := newHandler(aggregator, func() time.Time { return now })

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body)))

			assert.Equal(t, tt.wantStatus, recorder.Code)
			assert.Len(t, aggregator.Flush(now), tt.wantFound)
		})
	}
}

func TestBuildBatches(t *testing.T) {
	t.Parallel()

	event := newEvent("kubernetes-admin", "create", &ObjectRef{Resource: "pods", Namespace: "default", Name: "app", Subresource: "exec"}, 101)
	event.UserAgent = strings.Repeat("a", 500)
	event.SourceIPs = []string{strings.Repeat("1", 5000)}

	tests := []struct {
		name      string
		findings  []*Finding
		wantTitle string
		wantField map[string]string
	}{
		{
			name:      "操作の対象と回数を欄に出し、長い User-Agent は切り詰める",
			findings:  []*Finding{{Rule: RuleExec, Event: event, Count: 3}},
			wantTitle: string(RuleExec),
			wantField: map[string]string{
				"User":       "kubernetes-admin",
				"Resource":   "pods/exec",
				"Object":     "default/app",
				"Count":      "3",
				"Status":     "101",
				"User-Agent": strings.Repeat("a", 199) + "…",
				"Source IP":  strings.Repeat("1", 199) + "…",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			batches := BuildBatches(tt.findings)
			require.Len(t, batches, 1)
			embeds := batches[0].Embeds
			require.Len(t, embeds, 1)
			assert.Equal(t, tt.wantTitle, embeds[0].Title)

			fields := map[string]string{}
			for _, field := range embeds[0].Fields {
				fields[field.Name] = field.Value
			}
			for name, value := range tt.wantField {
				assert.Equal(t, value, fields[name], name)
			}
		})
	}
}

func TestBuildBatchesSplit(t *testing.T) {
	t.Parallel()

	finding := func(name string) *Finding {
		event := newEvent("kubernetes-admin", "patch", &ObjectRef{Resource: "configmaps", Namespace: "default", Name: name}, 200)
		event.UserAgent = strings.Repeat("a", 500)
		event.SourceIPs = []string{strings.Repeat("1", 500)}
		return &Finding{Rule: RuleHumanWrite, Event: event, Count: 1}
	}

	tests := []struct {
		name      string
		count     int
		wantSizes []int
	}{
		{name: "10 件までは 1 回で送る", count: 3, wantSizes: []int{3}},
		{name: "文字数の上限を超えないように分ける", count: 25, wantSizes: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			findings := []*Finding{}
			for i := range tt.count {
				findings = append(findings, finding(strings.Repeat("x", i+1)))
			}

			batches := BuildBatches(findings)
			total := 0
			for _, batch := range batches {
				size := 0
				for _, embed := range batch.Embeds {
					size += embedChars(embed)
				}
				assert.LessOrEqual(t, size, maxCharsPerMessage)
				assert.LessOrEqual(t, len(batch.Embeds), maxEmbedsPerMessage)
				assert.Len(t, batch.Findings, len(batch.Embeds))
				total += len(batch.Embeds)
			}
			assert.Equal(t, tt.count, total)
			if tt.wantSizes != nil {
				sizes := []int{}
				for _, batch := range batches {
					sizes = append(sizes, len(batch.Embeds))
				}
				assert.Equal(t, tt.wantSizes, sizes)
			}
		})
	}
}

func TestAggregatorRequeue(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	configMap := &ObjectRef{Resource: "configmaps", Namespace: "default", Name: "app"}

	tests := []struct {
		name       string
		addAfter   bool
		wantCounts []int
	}{
		{name: "送れなかった通知は次の取り出しで送り直す", wantCounts: []int{1}},
		{name: "戻した後に同じ操作が来たら回数を足す", addAfter: true, wantCounts: []int{2}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aggregator := NewAggregator(10 * time.Minute)
			aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", configMap, 200), now)
			findings := aggregator.Flush(now)
			require.Len(t, findings, 1)

			assert.Empty(t, aggregator.Requeue(findings))
			if tt.addAfter {
				aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", configMap, 200), now.Add(time.Second))
			}

			counts := []int{}
			for _, finding := range aggregator.Flush(now.Add(30 * time.Second)) {
				counts = append(counts, finding.Count)
			}
			assert.Equal(t, tt.wantCounts, counts)
		})
	}
}

func TestAggregatorRequeueLimits(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	configMap := &ObjectRef{Resource: "configmaps", Namespace: "default", Name: "app"}

	tests := []struct {
		name        string
		failures    int
		wantDropped int
		wantPending int
	}{
		{name: "上限未満の失敗は送り直す", failures: maxSendAttempts - 1, wantDropped: 0, wantPending: 1},
		{name: "上限に達したら諦めて返す", failures: maxSendAttempts, wantDropped: 1, wantPending: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aggregator := NewAggregator(10 * time.Minute)
			aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", configMap, 200), now)

			dropped := []*Finding{}
			for i := range tt.failures {
				findings := aggregator.Flush(now.Add(time.Duration(i) * time.Minute))
				require.Len(t, findings, 1)
				dropped = aggregator.Requeue(findings)
			}

			assert.Len(t, dropped, tt.wantDropped)
			assert.Len(t, aggregator.Flush(now.Add(time.Hour)), tt.wantPending)
		})
	}
}

func TestAggregatorRequeueKeepsSuppressed(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	configMap := &ObjectRef{Resource: "configmaps", Namespace: "default", Name: "app"}

	tests := []struct {
		name      string
		wantCount int
	}{
		{name: "送信中に抑止へ回った分も戻す通知に足す", wantCount: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aggregator := NewAggregator(10 * time.Minute)
			aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", configMap, 200), now)
			findings := aggregator.Flush(now)
			// 送信の結果が出る前に同じ操作が届き、送信済みとして抑止に回る
			aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", configMap, 200), now.Add(time.Second))
			aggregator.Requeue(findings)

			flushed := aggregator.Flush(now.Add(30 * time.Second))
			require.Len(t, flushed, 1)
			assert.Equal(t, tt.wantCount, flushed[0].Count)
		})
	}
}

func TestFlushIsolatesRejectedEmbed(t *testing.T) {
	t.Parallel()

	now := time.Now()

	tests := []struct {
		name        string
		reject      string
		wantSent    []string
		wantPending int
	}{
		{name: "拒否された 1 件だけを戻し、他は送る", reject: "bad", wantSent: []string{"good"}, wantPending: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			aggregator := NewAggregator(10 * time.Minute)
			for _, name := range []string{"good", "bad"} {
				aggregator.Add(RuleHumanWrite, newEvent("kubernetes-admin", "patch", &ObjectRef{Resource: "configmaps", Namespace: "default", Name: name}, 200), now)
			}

			sent := []string{}
			sender := func(embeds []*discordgo.MessageEmbed) error {
				for _, embed := range embeds {
					for _, field := range embed.Fields {
						if field.Name == "Object" && strings.HasSuffix(field.Value, "/"+tt.reject) {
							return errors.New("rejected")
						}
					}
				}
				for _, embed := range embeds {
					for _, field := range embed.Fields {
						if field.Name == "Object" {
							sent = append(sent, strings.TrimPrefix(field.Value, "default/"))
						}
					}
				}
				return nil
			}

			flush(t.Context(), aggregator, sender)
			assert.Equal(t, tt.wantSent, sent)
			assert.Len(t, aggregator.Flush(now.Add(time.Hour)), tt.wantPending)
		})
	}
}
