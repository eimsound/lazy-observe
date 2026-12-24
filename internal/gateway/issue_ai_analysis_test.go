package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/alert"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
)

func TestIssueAIProjectConfig(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "Config", "ai-config")
	if err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "config-admin", "password", meta.RoleAdmin)
	viewer := projectSessionCookie(t, store, p.ID, "config-viewer", "password", meta.ProjectRoleViewer)
	member := projectSessionCookie(t, store, p.ID, "config-member", "password", meta.ProjectRoleMember)
	path := fmt.Sprintf("/api/projects/%d/ai-config", p.ID)
	cfg := Config{Tokens: store, Store: store}
	gw := newMetadataTestGateway(store, cfg)
	read := func(g *Gateway, cookie *http.Cookie) map[string]any {
		t.Helper()
		resp, body := requestJSON(t, g, http.MethodGet, path, cookie, nil)
		var data map[string]any
		if resp.StatusCode != 200 || json.Unmarshal(body, &data) != nil || data["project_id"] != float64(p.ID) ||
			data["notify_on_automatic_analysis"] == nil {
			t.Fatalf("GET status=%d body=%s", resp.StatusCode, body)
		}
		return data
	}
	for _, cookie := range []*http.Cookie{viewer, member} {
		got := read(gw, cookie)
		if len(got) != 4 || got["notify_on_automatic_analysis"] != false ||
			got["automatic_issue_analysis_enabled"] != false ||
			got["automatic_daily_limit"] != float64(20) {
			t.Fatalf("defaults=%v", got)
		}
		resp, _ := requestJSON(
			t,
			gw,
			http.MethodPut,
			path,
			cookie,
			map[string]any{"notify_on_automatic_analysis": true},
		)
		if resp.StatusCode != 403 {
			t.Fatalf("non-admin PUT status=%d", resp.StatusCode)
		}
	}
	invalid := []string{
		`{"notify_on_automatic_analysis":null}`,
		`{"notify_on_automatic_analysis":"true"}`,
		`{"notify_on_automatic_analysis":0}`,
		`{"auto_` + `analysis_enabled":true}`,
		`{"daily_` + `budget":20}`,
		`{"unknown":false}`,
		`{"automatic_daily_limit":null}`,
		`{"automatic_issue_analysis_enabled":null}`,
		`{"automatic_daily_limit":0}`,
		`{"automatic_daily_limit":-1}`,
		`{"automatic_daily_limit":10001}`,
		`{"automatic_daily_limit":2} {}`,
		`{"automatic_daily_limit":2} garbage`,
		`null`,
	}
	for _, body := range invalid {
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
		req.AddCookie(admin)
		req.Header.Set("Content-Type", "application/json")
		resp := mustTestRequest(t, gw.App(), req)
		_ = resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("invalid PUT %s status=%d", body, resp.StatusCode)
		}
	}
	for _, payload := range []map[string]any{
		{"notify_on_automatic_analysis": true}, {"automatic_daily_limit": 1}, {"automatic_issue_analysis_enabled": true}, {"automatic_daily_limit": 10000},
	} {
		resp, body := requestJSON(t, gw, http.MethodPut, path, admin, payload)
		var data map[string]any
		if resp.StatusCode != 200 || json.Unmarshal(body, &data) != nil || len(data) != 6 ||
			data["updated_by"] != "config-admin" ||
			data["updated_at"] == nil ||
			data["notify_on_automatic_analysis"] != true {
			t.Fatalf("PUT status=%d body=%s", resp.StatusCode, body)
		}
		if payload["automatic_issue_analysis_enabled"] == true && data["automatic_daily_limit"] != float64(1) {
			t.Fatalf("lost limit: %s", body)
		}
	}
	saved, err := store.GetProjectAIConfig(ctx, p.ID)
	if err != nil || !saved.NotifyOnAutomaticAnalysis || !saved.AutomaticIssueAnalysisEnabled ||
		saved.AutomaticDailyLimit != 10000 {
		t.Fatalf("saved=%+v err=%v", saved, err)
	}
	if err := gw.Shutdown(); err != nil {
		t.Fatal(err)
	}
	restarted := newMetadataTestGateway(store, cfg)
	defer func() { _ = restarted.Shutdown() }()
	got := read(restarted, viewer)
	if got["notify_on_automatic_analysis"] != true || got["automatic_issue_analysis_enabled"] != true ||
		got["automatic_daily_limit"] != float64(10000) ||
		got["updated_by"] != "config-admin" ||
		got["updated_at"] == nil {
		t.Fatalf("after restart=%v", got)
	}
	audits, err := store.ListAudit(
		ctx,
		meta.AuditListOptions{Action: "project_ai_config.update", ProjectID: p.ID, Limit: 100},
	)
	if err != nil {
		t.Fatal(err)
	}
	successes, failures := 0, 0
	for _, a := range audits {
		if a.TargetType != "project_ai_config" || a.TargetID != p.ID || a.ProjectSlug != p.Slug ||
			a.ActorUsername != "config-admin" {
			t.Fatalf("audit=%+v", a)
		}
		if a.Success &&
			(a.ChangedFields == "notify_on_automatic_analysis" || a.ChangedFields == "automatic_daily_limit" || a.ChangedFields == "automatic_issue_analysis_enabled") {
			successes++
		}
		if !a.Success && a.FailureReason != "" {
			failures++
		}
	}
	if successes != 4 || failures != len(invalid) {
		t.Fatalf("audits=%+v", audits)
	}
}

type failingProjectAIConfigStore struct {
	ProjectAIConfigStore
	readErr, writeErr error
}

func (s failingProjectAIConfigStore) GetProjectAIConfig(ctx context.Context, id int) (meta.ProjectAIConfig, error) {
	if s.readErr != nil {
		return meta.ProjectAIConfig{}, s.readErr
	}
	return s.ProjectAIConfigStore.GetProjectAIConfig(ctx, id)
}

func (s failingProjectAIConfigStore) PatchProjectAIConfig(
	context.Context,
	meta.ProjectAIConfigPatch,
) (meta.ProjectAIConfig, error) {
	return meta.ProjectAIConfig{}, s.writeErr
}

func TestIssueAIProjectConfigStorageErrors(t *testing.T) {
	store := testStore(t)
	p, err := store.CreateProject(t.Context(), "Unavailable", "unavailable")
	if err != nil {
		t.Fatal(err)
	}
	admin := sessionCookie(t, store, "config-admin", "password", meta.RoleAdmin)
	path := fmt.Sprintf("/api/projects/%d/ai-config", p.ID)
	missing := &meta.NotFoundError{Label: "project"}
	unavailable := fmt.Errorf("private detail")
	for _, tc := range []struct {
		store    ProjectAIConfigStore
		get, put int
	}{
		{nil, 503, 503},
		{failingProjectAIConfigStore{readErr: missing, writeErr: missing}, 404, 404},
		{failingProjectAIConfigStore{readErr: unavailable, writeErr: unavailable}, 503, 503},
		{failingProjectAIConfigStore{ProjectAIConfigStore: store, writeErr: missing}, 200, 404},
		{failingProjectAIConfigStore{ProjectAIConfigStore: store, writeErr: unavailable}, 200, 503},
	} {
		gw := newTestGateway(
			Config{
				Store:            store,
				Tokens:           store,
				Account:          testAccount(store, account.Options{}),
				ProjectAIConfigs: tc.store,
			},
		)
		for method, want := range map[string]int{http.MethodGet: tc.get, http.MethodPut: tc.put} {
			var payload any
			if method == http.MethodPut {
				payload = map[string]any{"automatic_daily_limit": 10}
			}
			resp, body := requestJSON(t, gw, method, path, admin, payload)
			if resp.StatusCode != want || bytes.Contains(body, []byte("private detail")) ||
				want == 503 && !bytes.Contains(body, []byte("project AI configuration unavailable")) {
				t.Fatalf("%s status=%d want=%d body=%s", method, resp.StatusCode, want, body)
			}
		}
		_ = gw.Shutdown()
	}
}

type manualFixture struct {
	t       *testing.T
	store   *meta.Store
	gw      *Gateway
	admin   *http.Cookie
	project *meta.Project
	id      int
	path    string
}

func seedManualIssue(t *testing.T, store *meta.Store, projectID int, fp string) int {
	t.Helper()
	now := time.Now().UTC().Add(-time.Minute)
	changes, err := store.ApplyIssueDeltas(t.Context(), []errortrack.IssueDelta{
		{
			ProjectID:   projectID,
			Fingerprint: fp,
			Title:       "private-evidence",
			Level:       "error",
			Count:       1,
			FirstSeen:   now,
			LastSeen:    now,
			AcceptedAt:  now,
			AppliedAt:   now,
			LastEventID: fp,
		},
	})
	if err != nil || len(changes) != 1 {
		t.Fatal(changes, err)
	}
	return changes[0].IssueID
}

func newManualFixture(t *testing.T, cfg Config) *manualFixture {
	t.Helper()
	s := testStore(t)
	p, err := s.CreateProject(t.Context(), "Manual", "manual")
	if err != nil {
		t.Fatal(err)
	}
	id := seedManualIssue(t, s, p.ID, "fp")
	admin := sessionCookie(t, s, "manual-admin", "password", meta.RoleAdmin)
	backend := httptest.NewServer(&errorStorage{})
	t.Cleanup(backend.Close)
	cfg.Store = s
	cfg.Tokens = s
	cfg.Logs = backend.URL
	cfg.AISettingsStore = s
	cfg.AISettingsRefreshInterval = time.Hour
	cfg.Account = testAccount(s, account.Options{})
	wireMetadataCapabilities(&cfg)
	gw := New(cfg)
	t.Cleanup(func() { _ = gw.Shutdown() })
	f := &manualFixture{t, s, gw, admin, p, id, fmt.Sprintf("/api/issues/%d/ai-analysis", id)}
	f.enable(true)
	return f
}

func (f *manualFixture) enable(enabled bool) {
	f.t.Helper()
	settings := meta.DefaultAISettings()
	settings.Enabled = enabled
	settings.Provider = "ollama"
	settings.Model = "model"
	settings.IssueAnalysisRetryCount = 0
	settings.UpdatedAt = time.Now().UTC()
	settings.UpdatedBy = "admin"
	if err := f.store.UpsertAISettings(f.t.Context(), settings); err != nil {
		f.t.Fatal(err)
	}
}

func (f *manualFixture) request(method, path, key, project string, user *http.Cookie, want int) map[string]any {
	t := f.t
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-LO-Project", project)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	req.AddCookie(user)
	resp := mustTestRequest(t, f.gw.App(), req)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	var data map[string]any
	if err != nil || resp.StatusCode != want || json.Unmarshal(body, &data) != nil {
		t.Fatalf("%s %s got %d want %d body=%s err=%v", method, path, resp.StatusCode, want, body, err)
	}
	assertIssueAIReaderSafe(t, body)
	if want == 202 {
		id, ok := data["job_id"].(float64)
		if !ok || id <= 0 || resp.Header.Get("Location") != fmt.Sprintf("/api/issue-ai/jobs/%.0f", id) ||
			data["status"] == nil ||
			data["coalesced"] == nil {
			t.Fatal(data, resp.Header)
		}
	}
	if want == 429 {
		retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		if err != nil || retry < 1 || data["code"] != "rate_limited" {
			t.Fatal(data, resp.Header)
		}
	}
	return data
}

func assertIssueAIReaderSafe(t *testing.T, body []byte) {
	t.Helper()
	for _, field := range []string{"claim_owner", "claim_epoch", "lease_until", "lifecycle_event_id", "completion_notice_state", "api_key", "idempotency_key_value"} {
		if bytes.Contains(body, []byte(`"`+field+`"`)) {
			t.Fatalf("unexpected %s in %s", field, body)
		}
	}
}

func (f *manualFixture) post(key string, want int) map[string]any {
	f.t.Helper()
	return f.request("POST", f.path, key, "manual", f.admin, want)
}
func (f *manualFixture) get(path string) map[string]any {
	f.t.Helper()
	return f.request("GET", path, "", "manual", f.admin, 200)
}

type manualExecutor struct {
	started chan struct{}
	output  chan string
}

func (p *manualExecutor) Execute(ctx context.Context, _ ai.Invocation) (ai.ExecuteResult, error) {
	p.started <- struct{}{}
	select {
	case <-ctx.Done():
		return ai.ExecuteResult{}, ctx.Err()
	case content := <-p.output:
		return ai.ExecuteResult{
			Content:      content,
			HTTPStatus:   200,
			FinishReason: ai.FinishReason{Category: "stop", Raw: "stop"},
		}, nil
	}
}

func TestIssueAIManualAsyncRefresh(t *testing.T) {
	f := newManualFixture(t, Config{})
	port, err := issueai.NewPlatformPort(
		issueai.PlatformPortConfig{
			Store:     f.store,
			Registry:  issueai.NewMetaAgentRegistry(f.store),
			Snapshots: &disableTestProvider{store: f.store},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	provider := &manualExecutor{make(chan struct{}, 2), make(chan string, 1)}
	agent, err := issueai.NewAgent(issueai.AgentConfig{Port: port, InstanceID: f.gw.InstanceID(), Executor: provider})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.gw.AttachIssueAIRuntime(agent); err != nil {
		t.Fatal(err)
	}
	agent.Start(t.Context())
	detail := strings.TrimSuffix(f.path, "/ai-analysis")
	initial := f.get(f.path)
	if len(initial) != 2 || initial["analysis"] != nil || initial["active_job"] != nil {
		t.Fatal(initial)
	}
	var published any
	for _, run := range []struct{ key, output, status string }{
		{"first", `{"summary":"model-text","probable_causes":[{"cause":"timeout","confidence":"high","evidence":"private-evidence"}],"suggested_actions":["check"]}`, "succeeded"},
		{"refresh", "invalid model output", "failed"},
	} {
		accepted := f.post(run.key, 202)
		id := accepted["job_id"]
		location := fmt.Sprint("/api/issue-ai/jobs/", id)
		select {
		case <-provider.started:
		case <-time.After(5 * time.Second):
			t.Fatal("provider not called", f.get(location))
		}
		job := f.get(location)
		if job["status"] != "running" || job["requested_by"] != "manual-admin" || job["trigger"] != "manual" {
			t.Fatal(job)
		}
		current := f.get(f.path)
		if current["active_job"].(map[string]any)["id"] != id ||
			f.get(detail)["active_ai_job"].(map[string]any)["id"] != id {
			t.Fatal(current)
		}
		if published != nil && current["analysis"].(map[string]any)["job_id"] != published {
			t.Fatal(current)
		}
		provider.output <- run.output
		deadline := time.Now().Add(5 * time.Second)
		for f.get(location)["status"] != run.status {
			if time.Now().After(deadline) {
				t.Fatal(f.get(location))
			}
			time.Sleep(time.Millisecond * 10)
		}
		if published == nil {
			published = id
		}
		current = f.get(f.path)
		analysis := current["analysis"].(map[string]any)
		if current["active_job"] != nil || analysis["job_id"] != published || analysis["summary"] != "model-text" ||
			analysis["stale"] != false {
			t.Fatal(current)
		}
		if _, found := f.get(detail)["active_ai_job"]; found {
			t.Fatal("terminal job in detail")
		}
	}
}

func TestIssueAIManualAdmission(t *testing.T) {
	f := newManualFixture(t, Config{})
	rt := &wakeRecorder{}
	if err := f.gw.AttachIssueAIRuntime(rt); err != nil {
		t.Fatal(err)
	}
	invalid := []string{"", "   ", strings.Repeat("界", 86), "a\xff", "a\tb", "a\u0080", "a\u009fb"}
	for i, key := range invalid {
		want := "invalid_idempotency_key"
		if i < 2 {
			want = "idempotency_key_required"
		}
		if got := f.post(key, 400); got["code"] != want {
			t.Fatal(got)
		}
	}
	const key = "secret-manual-key"
	first := f.post(key, 202)
	if first["coalesced"] != false || first["status"] != "pending" {
		t.Fatal(first)
	}
	same := f.post(key, 202)
	merged := f.post("other", 202)
	if same["job_id"] != first["job_id"] || merged["job_id"] != first["job_id"] || merged["coalesced"] != true ||
		rt.wakes.Load() != 1 {
		t.Fatal(first, same, merged)
	}
	other := seedManualIssue(t, f.store, f.project.ID, "other")
	conflict := f.request("POST", fmt.Sprintf("/api/issues/%d/ai-analysis", other), key, "manual", f.admin, 409)
	if conflict["code"] != "idempotency_key_conflict" {
		t.Fatal(conflict)
	}
	f.enable(false)
	if f.post(key, 202)["job_id"] != first["job_id"] || f.post("new", 409)["code"] != "ai_disabled" {
		t.Fatal("disabled replay")
	}
	f.post("over", 429)
	audits, err := f.store.ListAudit(
		t.Context(),
		meta.AuditListOptions{ProjectID: f.project.ID, Action: "issue_ai_analysis.request", Limit: 100},
	)
	if err != nil || len(audits) != len(invalid)+7 {
		t.Fatal(audits, err)
	}
	successes := 0
	for _, a := range audits {
		if a.TargetType != "issue" || a.TargetID <= 0 || a.ProjectSlug != "manual" ||
			a.ActorUsername != "manual-admin" ||
			a.Success != (a.FailureReason == "") {
			t.Fatal(a)
		}
		if a.Success {
			successes++
		}
	}
	raw, _ := json.Marshal(audits)
	if successes != 4 || bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte("private-evidence")) ||
		bytes.Contains(raw, []byte("model-text")) {
		t.Fatal(string(raw))
	}
}

func TestIssueAIManualLimits(t *testing.T) {
	now := time.Now()
	shared := &unavailableSharedLimiter{}
	f := newManualFixture(t, Config{Limits: shared, Now: func() time.Time { return now }})
	second, err := f.store.CreateProject(t.Context(), "Second", "second")
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/issues/%d/ai-analysis", seedManualIssue(t, f.store, second.ID, "second"))
	for range 3 {
		f.post("a", 202)
		f.request("POST", path, "b", "second", f.admin, 202)
	}
	f.post("a", 429)
	now = now.Add(time.Minute)
	for range 6 {
		f.post("a", 202)
	}
	f.post("a", 429)
	member := projectSessionCookie(t, f.store, f.project.ID, "second-user", "password", meta.ProjectRoleMember)
	for range 4 {
		f.request("POST", f.path, "c", "manual", member, 202)
	}
	f.request("POST", f.path, "c", "manual", member, 429)
	now = now.Add(time.Minute)
	f.request("POST", f.path, "c", "manual", member, 202)
	if shared.calls.Load() != 0 {
		t.Fatal("used shared limiter")
	}
}

func TestIssueAIManualIsolation(t *testing.T) {
	f := newManualFixture(t, Config{})
	id := f.post("member", 202)["job_id"]
	location := fmt.Sprint("/api/issue-ai/jobs/", id)
	viewer := projectSessionCookie(t, f.store, f.project.ID, "manual-viewer", "password", meta.ProjectRoleViewer)
	if _, err := f.store.CreateProject(t.Context(), "Second", "second"); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		method, path string
		viewer       int
	}{{"GET", location, 200}, {"GET", f.path, 200}, {"POST", f.path, 403}} {
		f.request(r.method, r.path, "test", "manual", viewer, r.viewer)
		f.request(r.method, r.path, "test", "second", f.admin, 404)
		for token, code := range map[string]string{"lo_test": "ingest_only_token", "loa_test": "agent_only_token", "los_test": "upload_only_token"} {
			req := httptest.NewRequest(r.method, r.path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-LO-Project", "manual")
			resp := mustTestRequest(t, f.gw.App(), req)
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 403 || !bytes.Contains(raw, []byte(code)) {
				t.Fatal(resp.StatusCode, string(raw))
			}
		}
	}
	f.request("GET", "/api/issue-ai/jobs/9999", "", "manual", f.admin, 404)
	csrf := newManualFixture(t, Config{RequireCSRF: true})
	if csrf.post("key", 403)["code"] != "csrf_failed" {
		t.Fatal("missing CSRF check")
	}
}

type manualFaultStore struct {
	IssueAIJobStore
	deadlocks int
}

func (s *manualFaultStore) CreateManualIssueAIJob(
	ctx context.Context,
	in meta.CreateManualIssueAIJobInput,
) (meta.CreateIssueAIJobResult, error) {
	if s.deadlocks > 0 {
		s.deadlocks--
		return meta.CreateIssueAIJobResult{}, meta.ErrIssueAIRetryableDeadlock
	}
	return s.IssueAIJobStore.CreateManualIssueAIJob(ctx, in)
}
func (*manualFaultStore) GetIssueAIJob(context.Context, int) (meta.IssueAIJob, error) {
	return meta.IssueAIJob{}, fmt.Errorf("offline")
}
func (*manualFaultStore) GetActiveIssueAIJob(context.Context, int, int) (meta.IssueAIJob, bool, error) {
	return meta.IssueAIJob{}, false, fmt.Errorf("offline")
}

type unavailableIssueStore struct{ IssueStore }

func (unavailableIssueStore) GetIssue(context.Context, int, int) (meta.IssueView, error) {
	return meta.IssueView{}, fmt.Errorf("private database failure")
}

func TestIssueAIManualRetryCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fault := &manualFaultStore{deadlocks: 4}
		var g Gateway
		g.issueAIJobs = fault
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		time.AfterFunc(5*time.Millisecond, cancel)
		_, err := g.createManualIssueAIJob(ctx, meta.CreateManualIssueAIJobInput{})
		if !errors.Is(err, context.Canceled) || fault.deadlocks != 3 || time.Since(start) != 5*time.Millisecond {
			t.Fatalf("err=%v remaining deadlocks=%d elapsed=%v", err, fault.deadlocks, time.Since(start))
		}
	})
}

func TestIssueAIManualUnavailable(t *testing.T) {
	var logs bytes.Buffer
	f := newManualFixture(t, Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	fault := &manualFaultStore{f.store, 3}
	f.gw.issueAIJobs = fault
	f.post("retry", 202)
	fault.deadlocks = 4
	for _, store := range []IssueAIJobStore{fault, nil} {
		f.gw.issueAIJobs = store
		f.post("failure", 503)
		f.request("GET", f.path, "", "manual", f.admin, 503)
		f.request("GET", "/api/issue-ai/jobs/1", "", "manual", f.admin, 503)
		logs.Reset()
		if _, ok := f.get(strings.TrimSuffix(f.path, "/ai-analysis"))["active_ai_job"]; ok {
			t.Fatal("unexpected active job")
		}
		if store != nil && !strings.Contains(logs.String(), `level=WARN msg="read active issue AI job failed"`) {
			t.Fatalf("missing active job warning in %s", logs.String())
		}
	}

	f.gw.issueAIJobs = f.store
	f.gw.issues = unavailableIssueStore{f.store}
	got := f.request("GET", f.path, "", "manual", f.admin, 503)
	if len(got) != 2 || got["code"] != "service_unavailable" || got["error"] != "issue AI analysis unavailable" {
		t.Fatalf("unexpected issue store error response: %v", got)
	}
}

func TestIssueAIDisabledIngestionAndAlerts(t *testing.T) {
	ctx := t.Context()
	store := testStore(t)
	p, err := store.CreateProject(ctx, "Disabled", "disabled")
	if err != nil {
		t.Fatal(err)
	}
	setAutomaticAI(t, store, p.ID, false)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer hook.Close()
	alerts := alert.NewService(
		alert.Config{Store: store, OutboundPolicy: outbound.Policy{AllowPrivate: true}, GroupWait: time.Hour},
	)
	defer alerts.Close()
	channel, err := alerts.CreateChannel(
		ctx,
		p.Slug,
		alert.ChannelInput{Type: "webhook", Name: "hook", Config: map[string]any{"url": hook.URL}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alerts.PutProjectAlertConfig(
		ctx,
		p.ID,
		alert.ProjectAlertConfigInput{NewIssue: true, ChannelIDs: []int{channel.ID}},
	); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(&errorStorage{})
	defer upstream.Close()
	gw := newMetadataTestGateway(store, Config{Store: store, Tokens: store, Logs: upstream.URL, Alerts: alerts})
	defer gw.Shutdown()
	token, err := store.CreateProjectAPIToken(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	postErrorsTest(
		t,
		gw.App(),
		token,
		[]any{
			errortrack.Event{
				EventID:   "disabled",
				Timestamp: time.Now().UTC(),
				Platform:  "go",
				Level:     "error",
				Exception: errortrack.Exception{Type: "Error", Value: "boom"},
			},
		},
		200,
	)
	waitFor(t, 5*time.Second, func() bool {
		rows, err := store.ListNotificationOutbox(ctx, meta.NotificationOutboxListOptions{ProjectID: p.ID, Limit: 10})
		return err == nil && len(rows) == 1 && rows[0].ChannelID == channel.ID
	})
	issues, err := store.ListIssues(ctx, p.ID, meta.IssueListOptions{})
	if err != nil || len(issues) != 1 {
		t.Fatal(issues, err)
	}
	if _, active, err := store.GetActiveIssueAIJob(ctx, p.ID, issues[0].ID); err != nil || active {
		t.Fatal(active, err)
	}
}
