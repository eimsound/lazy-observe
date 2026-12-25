package gateway

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/alert"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/secret"
)

const (
	e2eAIKey     = "fake-deepseek-key-issue-ai"
	e2eAIUsage   = `{ "prompt_tokens": 17, "vendor_detail": [1, 2] }`
	e2eAITrace   = "11111111111111111111111111111111"
	e2eAIConsole = "https://console.example.com"
)

func assertIssueAIDisabled(t *testing.T, client *http.Client, base string, admin *e2eSession, id int) {
	t.Helper()
	var status map[string]any
	jsonAPI(t, client, "GET", base+"/api/ai/status", admin, nil, &status, 200)
	if status["enabled"] != false {
		t.Fatal(status)
	}
	postAnalysisE2E(
		t,
		client,
		fmt.Sprintf("%s/api/issues/%d/ai-analysis", base, id),
		admin,
		"disabled",
		409,
		"ai_disabled",
	)
}

func postAnalysisE2E(
	t *testing.T,
	client *http.Client,
	target string,
	admin *e2eSession,
	key string,
	want int,
	code string,
) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	addSessionCookies(req, admin)
	req.Header.Set(csrfHeaderName, admin.csrfValue())
	req.Header.Set("X-LO-Project", "default")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result struct {
		ID   int `json:"job_id"`
		Code string
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != want || result.Code != code {
		t.Fatalf("POST %s: status=%d want=%d result=%+v err=%v", target, resp.StatusCode, want, result, err)
	}
	if want == 202 && (result.ID <= 0 || resp.Header.Get("Location") != jobPathE2E(result.ID)) {
		t.Fatal(result, resp.Header.Get("Location"))
	}
	return result.ID
}

func jobPathE2E(id int) string {
	return "/api/issue-ai/jobs/" + strconv.Itoa(id)
}

// Each barrier is released only after the gateway has answered the corresponding
// request. The handler deliberately ignores client cancellation for the late reply.
type issueAIProvider struct {
	calls                atomic.Int32
	retry, late, replied chan struct{}
}

func newIssueAIProvider(t *testing.T) (*issueAIProvider, string) {
	t.Helper()
	p := &issueAIProvider{retry: make(chan struct{}), late: make(chan struct{}), replied: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := p.calls.Add(1)
		body, err := io.ReadAll(r.Body)
		var req struct {
			Thinking struct{ Type string }
			Effort   string `json:"reasoning_effort"`
			Stream   *bool
			Model    string
			Messages []struct{ Role, Content string }
		}
		if err != nil || json.Unmarshal(body, &req) != nil || r.URL.Path != "/v1/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer "+e2eAIKey || req.Model != "deepseek-chat" ||
			req.Stream == nil || *req.Stream || req.Thinking.Type != "enabled" || req.Effort != "high" || len(req.Messages) == 0 {
			t.Errorf("invalid DeepSeek request %d", n)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Request-ID", fmt.Sprintf("provider-%d", n))
		summary := "automatic summary"
		switch n {
		case 1:
			if !bytes.Contains(body, []byte("pong")) {
				t.Error("missing connectivity probe")
			}
		case 2:
			prompt := req.Messages[len(req.Messages)-1]
			for _, evidence := range []string{"checkout.Investigate", "trace-linked-warning", "checkout-operation"} {
				if prompt.Role != "user" || !strings.Contains(prompt.Content, evidence) {
					t.Errorf("prompt missing %s", evidence)
				}
			}
		case 3:
			select {
			case <-p.retry:
			case <-t.Context().Done():
				return
			}
			http.Error(w, "retry", http.StatusServiceUnavailable)
			return
		case 4:
			summary = "refreshed summary"
		case 5:
			http.Error(w, "unauthorized "+e2eAIKey, http.StatusUnauthorized)
			return
		case 6:
			defer close(p.replied)
			select {
			case <-p.late:
			case <-t.Context().Done():
				return
			}
			summary = "late summary"
		default:
			t.Errorf("unexpected provider call %d", n)
			http.Error(w, "unexpected call", http.StatusBadRequest)
			return
		}
		content := fmt.Sprintf(
			`{"summary":%q,"probable_causes":[{"cause":"database latency","confidence":"high","evidence":"trace warning"}],"suggested_actions":["inspect latency"]}`,
			summary,
		)
		if n == 1 {
			content = "pong"
		}
		// Keep whitespace and a provider-specific usage field to catch re-encoding.
		fmt.Fprintf(
			w,
			`{"model":"deepseek-chat","choices":[{"message":{"content":%q,"reasoning_content":"reasoning evidence"},"finish_reason":"stop"}],"usage":%s}`,
			content,
			e2eAIUsage,
		)
	}))
	t.Cleanup(server.Close)
	return p, server.URL
}

func (f storageGatewayFixture) ingestAIError(t *testing.T, kind, eventID string) int {
	t.Helper()
	event := map[string]any{
		"event_id": eventID, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"platform": "go", "release": "v-ai-e2e", "level": "error", "message": kind,
		"exception": map[string]any{
			"type": kind, "value": "database warning",
			"stacktrace": map[string]any{"frames": []any{
				map[string]any{
					"function": "checkout.Investigate",
					"filename": "/srv/checkout/investigate.go",
					"lineno":   42,
					"in_app":   true,
				},
			}},
		},
		"contexts": map[string]any{"trace": map[string]string{"trace_id": e2eAITrace, "span_id": "0102030405060708"}},
	}
	postJSONTokenE2E(t, f.client, f.base+"/api/events/errors", f.token, map[string]any{"events": []any{event}})
	var issues struct{ Issues []struct{ ID int } }
	waitFor(t, 15*time.Second, func() bool {
		jsonProjectAPI(t, f.client, "GET", f.base+"/api/issues?q="+kind, f.admin, "default", nil, &issues, 200)
		return len(issues.Issues) == 1 && issues.Issues[0].ID > 0
	})
	return issues.Issues[0].ID
}

func (f storageGatewayFixture) configureIssueAI(t *testing.T, db *sql.DB, provider, webhook string) {
	t.Helper()
	settings := map[string]any{
		"enabled": true, "provider": "deepseek", "model": "deepseek-chat", "base_url": provider, "api_key": e2eAIKey,
		"provider_settings":          map[string]string{"thinking.type": "enabled", "reasoning_effort": "high"},
		"issue_analysis_retry_count": 1,
	}
	var saved map[string]any
	jsonAPI(t, f.client, "PUT", f.base+"/api/ai/settings", f.admin, settings, &saved, 200)
	inherited, _ := saved["issue_analysis_inherited_history_retention_seconds"].(float64)
	if saved["enabled"] != true || saved["has_api_key"] != true || saved["issue_analysis_retry_count"] != float64(1) ||
		inherited <= 0 ||
		strings.Contains(fmt.Sprint(saved), e2eAIKey) {
		t.Fatal("invalid or unsafe settings response")
	}
	var sealed string
	if err := db.QueryRow("SELECT api_key_ciphertext FROM ai_settings WHERE id=1").Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	box, err := secret.Load(filepath.Join(f.dataDir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if key, err := box.Decrypt(sealed); err != nil || key != e2eAIKey || strings.Contains(sealed, e2eAIKey) {
		t.Fatal("provider key is not sealed with the platform key")
	}
	var probe map[string]any
	jsonAPI(t, f.client, "POST", f.base+"/api/ai/test", f.admin, nil, &probe, 200)
	if probe["executed_from"] != "gateway" || probe["finish_reason"] != "stop" ||
		probe["provider_request_id"] != "provider-1" ||
		probe["echo"] != "pong" ||
		strings.Contains(fmt.Sprint(probe), e2eAIKey) {
		t.Fatal("invalid or unsafe connectivity response")
	}

	project := fmt.Sprintf("%s/api/projects/%d", f.base, f.projectID)
	var channel notificationChannelResponse
	jsonProjectAPI(t, f.client, "POST", f.base+"/api/channels", f.admin, "default", map[string]any{
		"type": "webhook", "name": "issue-ai", "config": map[string]string{"url": webhook},
	}, &channel, 201)
	id, err := strconv.Atoi(channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	jsonAPI(t, f.client, "PUT", project+"/alert-config", f.admin, map[string]any{
		"new_issue": true, "channel_ids": []int{id}, "error_rate_threshold_per_min": 0, "regression": false,
	}, nil, 200)
	for _, enable := range []bool{false, true} {
		var cfg map[string]any
		method := "GET"
		var payload any
		if enable {
			method = "PUT"
			payload = map[string]bool{"automatic_issue_analysis_enabled": true, "notify_on_automatic_analysis": true}
		}
		jsonAPI(t, f.client, method, project+"/ai-config", f.admin, payload, &cfg, 200)
		if cfg["automatic_issue_analysis_enabled"] != enable || cfg["notify_on_automatic_analysis"] != enable ||
			cfg["automatic_daily_limit"] != float64(20) {
			t.Fatal(cfg)
		}
	}
	jsonAPI(
		t,
		f.client,
		"PUT",
		project+"/ai-config",
		f.admin,
		map[string]any{"notify_on_automatic_analysis": nil},
		nil,
		400,
	)
	var agents []meta.AIAgentInfo
	waitFor(t, 10*time.Second, func() bool {
		jsonAPI(t, f.client, "GET", f.base+"/api/ai/agents", f.admin, nil, &agents, 200)
		return len(agents) == 1 && agents[0].Mode == "embedded" && agents[0].Alive
	})
}

func (f storageGatewayFixture) viewerRead(t *testing.T, path string, out any) {
	t.Helper()
	body := authorizedGet(t, f.client, f.base+path, e2eReader{token: f.readerToken, project: "default"})
	if bytes.Contains(body, []byte(e2eAIKey)) {
		t.Fatal("provider key exposed to viewer")
	}
	assertIssueAIReaderSafe(t, body)
	if err := json.Unmarshal(body, out); err != nil {
		t.Fatalf("viewer GET %s: %v", path, err)
	}
}

func (f storageGatewayFixture) awaitAIJob(t *testing.T, id int, want string) issueAIJobDTO {
	t.Helper()
	var job issueAIJobDTO
	waitFor(t, 75*time.Second, func() bool {
		job = issueAIJobDTO{}
		f.viewerRead(t, jobPathE2E(id), &job)
		return job.Status != "running" && job.Status != "pending"
	})
	if job.ID != id || string(job.Status) != want {
		t.Fatalf("want %s, got %+v", want, job)
	}
	return job
}

func (f storageGatewayFixture) attempts(t *testing.T, id int, statuses ...string) []map[string]any {
	t.Helper()
	var list struct{ Attempts []map[string]any }
	f.viewerRead(t, jobPathE2E(id)+"/attempts", &list)
	if len(list.Attempts) != len(statuses) {
		t.Fatalf("attempts: %v", list)
	}
	for i, a := range list.Attempts {
		if a["seq"] != float64(i+1) || a["status"] != statuses[i] {
			t.Fatal(a)
		}
	}
	return list.Attempts
}

func (f storageGatewayFixture) verifyAutoJob(t *testing.T, id int) {
	t.Helper()
	job := f.awaitAIJob(t, id, "succeeded")
	if job.MaxAttempts != 2 || job.Trigger != "automatic" || !job.EligibleAt.Equal(job.CreatedAt.Add(10*time.Second)) ||
		!job.ContextCutoffAt.Equal(job.EligibleAt) || job.StartedAt == nil || job.StartedAt.Before(job.EligibleAt) {
		t.Fatal(job)
	}
	a := f.attempts(t, id, "succeeded")[0]
	if a["response_reasoning"] != "reasoning evidence" || a["raw_usage"] != e2eAIUsage ||
		a["input_tokens"] != float64(17) ||
		a["provider_request_id"] != "provider-2" ||
		a["finish_reason"] != "stop" {
		t.Fatal(a)
	}
	for _, key := range []string{"output_tokens", "total_tokens", "reasoning_tokens", "cache_read_tokens", "cache_creation_tokens"} {
		if value, ok := a[key]; !ok || value != nil {
			t.Fatalf("expected null %s: %v", key, a)
		}
	}
	var invocation map[string]any
	f.viewerRead(t, jobPathE2E(id)+"/attempts/1/invocation", &invocation)
	if invocation["provider"] != "deepseek" || invocation["model"] != "deepseek-chat" ||
		!strings.Contains(fmt.Sprint(invocation["messages"]), "trace-linked-warning") {
		t.Fatal(invocation)
	}
	var snapshot struct {
		Text     string                          `json:"context_text"`
		Bytes    int                             `json:"context_bytes"`
		Manifest issueai.ContextOmissionManifest `json:"omission_manifest"`
		Digest   string
	}
	f.viewerRead(t, jobPathE2E(id)+"/context", &snapshot)
	if err := issueai.ValidateContextOmissionManifest(
		snapshot.Manifest,
	); err != nil || snapshot.Manifest.TotalBytes != snapshot.Bytes ||
		snapshot.Bytes != len(snapshot.Text) ||
		snapshot.Digest != issueai.ComputeContextDigest(snapshot.Text) ||
		!strings.Contains(snapshot.Text, "checkout.Investigate") {
		t.Fatalf("invalid context snapshot: %v", err)
	}
}

// TestIssueAIEmbeddedE2E runs separately from the AI-disabled storage journey.
func TestIssueAIEmbeddedE2E(t *testing.T) {
	t.Setenv("LO_EXTERNAL_URL", e2eAIConsole)
	f := startStorageGatewayE2E(t, false)
	other := f.ingestAIError(t, "DisabledError", "disabled-1")
	assertIssueAIDisabled(t, f.client, f.base, f.admin, other)

	p, provider := newIssueAIProvider(t)
	notices := make(chan alert.Notification, 8)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		var n alert.Notification
		if err != nil || json.Unmarshal(raw, &n) != nil {
			t.Error("invalid webhook")
			w.WriteHeader(400)
			return
		}
		for _, forbidden := range []string{e2eAIKey, "probable_causes", "suggested_actions", "database latency", "inspect latency"} {
			if bytes.Contains(raw, []byte(forbidden)) {
				t.Error("private analysis leaked into notification")
			}
		}
		select {
		case notices <- n:
		default:
			t.Error("too many notifications")
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(webhook.Close)
	db, err := sql.Open(
		"sqlite",
		"file:"+filepath.Join(f.dataDir, "meta", "lazy-observe.db")+"?mode=ro&_pragma=busy_timeout(5000)",
	)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	f.configureIssueAI(t, db, provider, webhook.URL)
	postData(
		t,
		f.client,
		f.base+"/v1/traces",
		f.token,
		"application/json",
		tracePayload(e2eAITrace, "checkout", "checkout-operation"),
	)
	postProto(t, f.client, f.base+"/v1/logs", f.token, traceLogsPayload(e2eAITrace, "trace-linked-warning"))
	id := f.ingestAIError(t, "AIInvestigationError", "issue-ai-1")
	path := fmt.Sprintf("/api/issues/%d/ai-analysis", id)
	link := fmt.Sprintf("%s/issues/%d?project=default", e2eAIConsole, id)
	first := waitNotification(t, notices, 10*time.Second)
	if first.Rule != "new_issue" || first.URL != link || p.calls.Load() != 1 {
		t.Fatalf("expected new_issue before analysis, got %+v", first)
	}
	read := func() (*issueAIAnalysisPayload, *issueAIJobDTO) {
		t.Helper()
		var state struct {
			Analysis *issueAIAnalysisPayload
			Active   *issueAIJobDTO `json:"active_job"`
		}
		f.viewerRead(t, path, &state)
		return state.Analysis, state.Active
	}
	var auto *issueAIJobDTO
	waitFor(t, 10*time.Second, func() bool { _, auto = read(); return auto != nil })
	f.verifyAutoJob(t, auto.ID)
	analysis, active := read()
	if active != nil || analysis == nil || analysis.JobID == nil || *analysis.JobID != auto.ID ||
		analysis.Summary != "automatic summary" ||
		analysis.Stale ||
		p.calls.Load() != 2 {
		t.Fatal(analysis, active, p.calls.Load())
	}
	notice := waitNotification(t, notices, 45*time.Second)
	if notice.Rule != "issue_ai_analysis" || notice.URL != link || len(notice.Alerts) != 1 ||
		notice.Alerts[0].URL != link ||
		len(notice.Alerts[0].Annotations) != 1 ||
		notice.Alerts[0].Annotations["ai_summary"] != analysis.Summary {
		t.Fatal(notice)
	}
	t.Log("automatic analysis, cross-signal context, viewer diagnostics and summary-only notification passed")

	f.ingestAIError(t, "AIInvestigationError", "issue-ai-2")
	waitFor(t, 15*time.Second, func() bool { a, _ := read(); return a != nil && a.Stale })
	post := func(key string) int {
		t.Helper()
		return postAnalysisE2E(t, f.client, f.base+path, f.admin, key, 202, "")
	}
	postAnalysisE2E(t, f.client, f.base+path, f.admin, "", 400, "idempotency_key_required")
	refresh := post("refresh")
	waitFor(t, 45*time.Second, func() bool { return p.calls.Load() == 3 })
	if post("refresh") != refresh {
		t.Fatal("idempotent replay returned different job")
	}
	postAnalysisE2E(
		t,
		f.client,
		fmt.Sprintf("%s/api/issues/%d/ai-analysis", f.base, other),
		f.admin,
		"refresh",
		409,
		"idempotency_key_conflict",
	)
	if a, running := read(); running == nil || running.ID != refresh || running.Status != "running" || a == nil ||
		!a.Stale {
		t.Fatal(a, running)
	}
	close(p.retry)
	f.awaitAIJob(t, refresh, "succeeded")
	if attempts := f.attempts(t, refresh, "failed", "succeeded"); attempts[0]["http_status"] != float64(503) {
		t.Fatal(attempts)
	}
	updated, active := read()
	if active != nil || updated == nil || updated.JobID == nil || *updated.JobID != refresh || updated.Stale ||
		updated.Summary != "refreshed summary" {
		t.Fatal(updated, active)
	}

	projection := func() [2]string {
		t.Helper()
		var state struct{ Analysis json.RawMessage }
		f.viewerRead(t, path, &state)
		var stored string
		if err := db.QueryRow("SELECT ai_analysis FROM issues WHERE id = ?", id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		return [2]string{string(state.Analysis), stored}
	}
	published := projection()
	failed := post("failed")
	f.awaitAIJob(t, failed, "failed")
	if a := f.attempts(t, failed, "failed")[0]; a["http_status"] != float64(401) ||
		a["error_class"] != "authentication_failed" ||
		projection() != published {
		t.Fatal(a)
	}
	t.Log("async acceptance, idempotency, stale refresh, retry and failure preservation passed")

	cancelled := post("cancel")
	waitFor(t, 45*time.Second, func() bool { return p.calls.Load() == 6 })
	setEnabled := func(enabled bool) {
		t.Helper()
		var saved map[string]any
		jsonAPI(
			t,
			f.client,
			"PUT",
			f.base+"/api/ai/settings",
			f.admin,
			map[string]bool{"enabled": enabled},
			&saved,
			200,
		)
		if saved["enabled"] != enabled || strings.Contains(fmt.Sprint(saved), e2eAIKey) {
			t.Fatal("unsafe or failed settings change")
		}
	}
	checkCancelled := func() {
		t.Helper()
		job := f.awaitAIJob(t, cancelled, "cancelled")
		f.attempts(t, cancelled, "cancelled")
		if _, active := read(); active != nil || job.TerminalReason == nil || *job.TerminalReason != "ai_disabled" ||
			projection() != published {
			t.Fatal(job, active)
		}
	}
	setEnabled(false)
	checkCancelled()
	close(p.late)
	select {
	case <-p.replied:
	case <-time.After(5 * time.Second):
		t.Fatal("late response blocked")
	}
	setEnabled(true)
	checkCancelled()
	if p.calls.Load() != 6 || len(notices) != 0 || strings.Contains(f.output.String(), e2eAIKey) {
		t.Fatal("unexpected call, notice or leaked key")
	}
	t.Log("disable cancelled the in-flight attempt and re-enable preserved the previous publication")
}
