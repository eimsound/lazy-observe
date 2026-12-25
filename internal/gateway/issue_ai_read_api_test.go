package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/query"
)

func (f *manualFixture) checkWaiting(location, status string, waiting bool) {
	f.t.Helper()
	detail := strings.TrimSuffix(f.path, "/ai-analysis")
	for path, field := range map[string]string{
		location: "", f.path: "active_job", detail: "active_ai_job",
		strings.Replace(detail, "/api/", "/api/v1/", 1): "active_ai_job",
	} {
		data := f.get(path)
		if field != "" {
			if status == "succeeded" {
				if data[field] != nil {
					f.t.Fatalf("%s: unexpected active job %v", path, data[field])
				}
				continue
			}
			data, _ = data[field].(map[string]any)
		}
		if data["status"] != status || data["waiting_for_agent"] != waiting {
			f.t.Fatalf("%s: want %s waiting=%v, got %v", path, status, waiting, data)
		}
	}
}

func TestIssueAIWaitingForAgent(t *testing.T) {
	f := newManualFixture(t, Config{})
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	f.store.SetDatabaseClockForTest(func() time.Time { return now })
	setAutomaticAI(t, f.store, f.project.ID, true)
	created, err := f.store.CreateAutomaticIssueAIJob(ctx, meta.CreateAutomaticIssueAIJobInput{
		ProjectID: f.project.ID, IssueID: f.id, LifecycleEventID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	location := fmt.Sprint("/api/issue-ai/jobs/", created.Job.ID)
	f.checkWaiting(location, "pending", false)
	now = now.Add(10 * time.Second)
	f.checkWaiting(location, "pending", true)
	_, err = f.store.RegisterOrHeartbeatAIAgent(ctx, meta.RegisterAIAgentInput{
		InstanceID:      "one",
		Name:            "agent",
		Mode:            meta.AIAgentModeEmbedded,
		Version:         "1",
		ProtocolVersion: "v1",
		Concurrency:     1,
	})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(90 * time.Second)
	f.checkWaiting(location, "pending", false)
	now = now.Add(time.Millisecond)
	f.checkWaiting(location, "pending", true)
}

type readFaultStore struct{ IssueAIJobStore }

func (readFaultStore) IsIssueAIJobWaitingForAgent(context.Context, int) (bool, error) {
	return true, errors.New("private-store-error")
}

func TestIssueAIWaitingForAgentUnavailable(t *testing.T) {
	var logs bytes.Buffer
	f := newManualFixture(t, Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	location := fmt.Sprint("/api/issue-ai/jobs/", f.post("wait", 202)["job_id"])
	f.gw.issueAIJobs = readFaultStore{f.store}
	detail := strings.TrimSuffix(f.path, "/ai-analysis")
	for _, path := range []string{location, f.path, detail, strings.Replace(detail, "/api/", "/api/v1/", 1)} {
		logs.Reset()
		if path == location || path == f.path {
			got := f.request("GET", path, "", "manual", f.admin, 503)
			if got["code"] != "service_unavailable" || strings.Contains(fmt.Sprint(got), "private-store-error") {
				t.Fatal(got)
			}
		} else {
			job, _ := f.get(path)["active_ai_job"].(map[string]any)
			if job["waiting_for_agent"] != false || job["status"] != "pending" {
				t.Fatal(job)
			}
		}
		if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "job_id=") {
			t.Fatalf("%s missing warning: %s", path, logs.String())
		}
	}
}

type readTelemetry struct{}

func (readTelemetry) Query(
	_ context.Context,
	_ meta.ProjectInfo,
	signal query.Signal,
	_ string,
	_ url.Values,
) ([]byte, error) {
	if signal != query.SignalLogs {
		return nil, errors.New("unavailable metrics")
	}
	return []byte(
		`{"timestamp":"2025-01-02T03:04:05Z","symbolicated_event":"{\"event_id\":\"fp\",\"message\":\"evidence\"}"}`,
	), nil
}

func TestIssueAIReadAPI(t *testing.T) {
	f := newManualFixture(t, Config{})
	ctx := t.Context()
	viewer := projectSessionCookie(t, f.store, f.project.ID, "reader", "password", meta.ProjectRoleViewer)
	const key = "secret-test-provider-key"
	const usage = `{"prompt_tokens":17, "custom":9007199254740993123456789}`
	var llmCalls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{}, 1)
	signalStarted := sync.OnceFunc(func() { close(started) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if llmCalls.Add(1) != 1 {
			t.Error("unexpected extra provider call")
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("missing provider key")
		}
		signalStarted()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "provider-id")
		content := `{"summary":"summary ` + key + `","probable_causes":[{"cause":"timeout","confidence":"high","evidence":"trace"}],"suggested_actions":["check"]}`
		_, _ = fmt.Fprintf(
			w,
			`{"choices":[{"message":{"content":%q,"reasoning_content":"reasoning %s"},"finish_reason":"stop"}],"usage":%s}`,
			content,
			key,
			usage,
		)
	}))
	defer provider.Close()
	defer close(release)
	settings := meta.DefaultAISettings()
	settings.Enabled, settings.Provider, settings.Model = true, "deepseek", "model"
	settings.BaseURL, settings.APIKeyCiphertext = provider.URL, "private-cipher"
	settings.UpdatedAt, settings.UpdatedBy = time.Now().UTC(), "admin"
	if err := f.store.UpsertAISettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	builder, err := issueai.NewContextSnapshotBuilder(issueai.ContextSnapshotBuilderConfig{
		Store: f.store, Querier: readTelemetry{}, VisibilityWait: new(time.Duration),
	})
	if err != nil {
		t.Fatal(err)
	}
	port, err := issueai.NewPlatformPort(issueai.PlatformPortConfig{
		Store: f.store, Registry: issueai.NewMetaAgentRegistry(f.store), Snapshots: builder,
		Decrypt: func(string) (string, error) { return key, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := issueai.NewAgent(issueai.AgentConfig{
		Port: port, InstanceID: f.gw.InstanceID(),
		Executor: ai.NewExecutor(ai.ExecutorConfig{Outbound: outbound.Policy{AllowPrivate: true}}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.gw.AttachIssueAIRuntime(agent); err != nil {
		t.Fatal(err)
	}
	id := f.post("read", 202)["job_id"]
	location := fmt.Sprint("/api/issue-ai/jobs/", id)
	agent.Start(ctx)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("provider not called", f.get(location))
	}
	f.checkWaiting(location, "running", false)
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for f.get(location)["status"] != "succeeded" {
		if time.Now().After(deadline) {
			t.Fatal(f.get(location))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls := llmCalls.Swap(0); calls != 1 {
		t.Fatal(calls)
	}
	f.checkWaiting(location, "succeeded", false)
	get := func(path string) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		req.AddCookie(viewer)
		req.Header.Set("X-LO-Project", "manual")
		resp := mustTestRequest(t, f.gw.App(), req)
		body := readBody(resp)
		assertIssueAIReaderSafe(t, body)
		for _, secret := range []string{
			key, "private-cipher", "api_key_ciphertext", "Authorization", "claim_epoch", "claim_owner", "lease_until",
		} {
			if bytes.Contains(body, []byte(secret)) {
				t.Fatalf("%s exposed private data", path)
			}
		}
		var data map[string]any
		if resp.StatusCode != 200 || json.Unmarshal(body, &data) != nil {
			t.Fatal(path, resp.StatusCode, string(body))
		}
		return data
	}
	detail := strings.TrimSuffix(f.path, "/ai-analysis")
	get(detail)
	get(strings.Replace(detail, "/api/", "/api/v1/", 1))
	get(f.path)
	get(location)
	list := get(location + "/attempts")
	attempts, _ := list["attempts"].([]any)
	if list["job_id"] != id || len(attempts) != 1 {
		t.Fatal(list)
	}
	a := attempts[0].(map[string]any)
	if a["job_id"] != id || a["seq"] != float64(1) || a["status"] != "succeeded" || a["raw_usage"] != usage ||
		a["input_tokens"] != float64(17) || !strings.Contains(fmt.Sprint(a["response_reasoning"]), "reasoning") ||
		!strings.Contains(fmt.Sprint(a["response_content"]), "summary") || a["finish_reason"] != "stop" ||
		a["http_status"] != float64(200) || a["provider_request_id"] != "provider-id" || a["finished_at"] == nil {
		t.Fatal(a)
	}
	for _, field := range []string{
		"output_tokens", "total_tokens", "reasoning_tokens", "cache_read_tokens", "cache_creation_tokens",
	} {
		if a[field] != nil {
			t.Fatal(field, a[field])
		}
	}
	inv := get(location + "/attempts/1/invocation")
	if inv["attempt_id"] == nil || inv["attempt_id"] != a["id"] || inv["provider"] != "deepseek" ||
		inv["model"] != "model" || inv["system_prompt"] == nil || inv["messages"] == nil ||
		inv["response_content"] != nil || a["system_prompt"] != nil || a["messages"] != nil {
		t.Fatal(inv)
	}
	for _, field := range []string{
		"job_id", "seq", "provider", "model", "protocol", "base_url", "thinking_config", "model_params",
		"connect_timeout_seconds", "total_timeout_seconds", "max_response_bytes", "started_at",
	} {
		if inv[field] == nil || !reflect.DeepEqual(inv[field], a[field]) {
			t.Fatal(field, inv[field], a[field])
		}
	}
	snapshot := get(location + "/context")
	text, _ := snapshot["context_text"].(string)
	if snapshot["job_id"] != id || text == "" || snapshot["context_bytes"] != float64(len(text)) ||
		snapshot["digest"] != issueai.ComputeContextDigest(text) || snapshot["created_at"] == nil {
		t.Fatal(snapshot)
	}
	raw, err := json.Marshal(snapshot["omission_manifest"])
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := issueai.ParseContextOmissionManifest(raw)
	if err != nil || issueai.ValidateContextOmissionManifest(manifest) != nil || manifest.TotalBytes != len(text) {
		t.Fatal(manifest, err)
	}
	f.checkReadAccess(location)
	if llmCalls.Load() != 0 {
		t.Fatal("reads called provider")
	}
}

func (f *manualFixture) checkReadAccess(location string) {
	t := f.t
	t.Helper()
	ctx := t.Context()
	if _, err := f.store.CreateProject(ctx, "Second", "second"); err != nil {
		t.Fatal(err)
	}
	admin, err := f.store.UserByUsername(ctx, "manual-admin")
	if err != nil {
		t.Fatal(err)
	}
	_, scoped, err := f.store.CreateScopedUserAPIToken(
		ctx,
		admin.ID,
		"read",
		meta.TokenScopeSelectedProjects,
		[]int{f.project.ID},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"/attempts", "/attempts/1/invocation", "/context"} {
		path := location + suffix
		f.request("GET", path, "", "second", f.admin, 404)
		for _, access := range []struct {
			token, project string
			status         int
			code           string
		}{
			{scoped, "manual", 200, ""},
			{scoped, "second", 403, "project_forbidden"},
			{"lo_test", "manual", 403, "ingest_only_token"},
			{"los_test", "manual", 403, "upload_only_token"},
			{"loa_test", "manual", 403, "agent_only_token"},
		} {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("X-LO-Project", access.project)
			req.Header.Set("Authorization", "Bearer "+access.token)
			resp := mustTestRequest(t, f.gw.App(), req)
			body := readBody(resp)
			if resp.StatusCode != access.status || !bytes.Contains(body, []byte(access.code)) {
				t.Fatalf("%s %s: %d %s", access.project, path, resp.StatusCode, body)
			}
		}
	}
}

func TestIssueAIReadAPIBoundaries(t *testing.T) {
	f := newManualFixture(t, Config{})
	location := fmt.Sprint("/api/issue-ai/jobs/", f.post("pending", 202)["job_id"])
	list, ok := f.get(location + "/attempts")["attempts"].([]any)
	if !ok || len(list) != 0 {
		t.Fatal("expected empty array")
	}
	for _, suffix := range []string{"/context", "/attempts/1/invocation"} {
		f.request("GET", location+suffix, "", "manual", f.admin, 404)
	}
	for _, suffix := range []string{"/attempts", "/attempts/1/invocation", "/context"} {
		f.request("GET", "/api/issue-ai/jobs/9999"+suffix, "", "manual", f.admin, 404)
		for _, bad := range []string{"0", "-1", "abc"} {
			f.request("GET", "/api/issue-ai/jobs/"+bad+suffix, "", "manual", f.admin, 400)
		}
	}
	for _, bad := range []string{"0", "-1", "abc"} {
		f.request("GET", location+"/attempts/"+bad+"/invocation", "", "manual", f.admin, 400)
	}
	for _, route := range f.gw.App().GetRoutes(true) {
		if strings.HasPrefix(route.Path, "/api/issue-ai/jobs/") &&
			(strings.Contains(route.Path, "/events") || strings.Contains(route.Path, "/stream")) {
			t.Fatal("unexpected streaming endpoint", route.Path)
		}
	}
}

type materialFaultStore struct {
	IssueAIJobStore
	manifest string
}

func (materialFaultStore) ListIssueAIAttempts(context.Context, int) ([]meta.IssueAIAttempt, error) {
	return nil, errors.New("private-store-error")
}

func (s materialFaultStore) GetIssueAIContextSnapshot(context.Context, int) (meta.IssueAIContextSnapshot, bool, error) {
	if s.manifest == "" {
		return meta.IssueAIContextSnapshot{}, false, errors.New("private-store-error")
	}
	return meta.IssueAIContextSnapshot{
		ContextText: "private-evidence", ContextBytes: len("private-evidence"),
		OmissionManifest: json.RawMessage(s.manifest),
	}, true, nil
}

func TestIssueAIReadAPIUnavailable(t *testing.T) {
	var logs bytes.Buffer
	f := newManualFixture(t, Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	location := fmt.Sprint("/api/issue-ai/jobs/", f.post("bad", 202)["job_id"])
	unavailable := func(suffix string) {
		t.Helper()
		data := f.request("GET", location+suffix, "", "manual", f.admin, 503)
		if data["code"] != "service_unavailable" || data["error"] != "issue AI analysis unavailable" || len(data) != 2 {
			t.Fatal(data)
		}
	}
	for _, store := range []IssueAIJobStore{nil, &manualFaultStore{}, materialFaultStore{IssueAIJobStore: f.store}} {
		f.gw.issueAIJobs = store
		unavailable("/attempts")
		unavailable("/attempts/1/invocation")
		unavailable("/context")
	}
	for _, raw := range []string{
		`{"version":1,"digest_algorithm":"sha256","categories":[{"category":"trace_and_logs","reason":"none"}]}`,
		`{`, `{"version":2,"digest_algorithm":"sha256"}`,
		`{"version":1,"digest_algorithm":"sha256","categories":[{"category":"unknown","reason":"none"}]}`,
		`{"version":1,"digest_algorithm":"sha256","categories":[{"category":"trace_and_logs","reason":"unknown"}]}`,
	} {
		logs.Reset()
		f.gw.issueAIJobs = materialFaultStore{f.store, raw}
		unavailable("/context")
		if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "manifest") ||
			!strings.Contains(logs.String(), "error=") {
			t.Fatal(logs.String())
		}
	}
}
