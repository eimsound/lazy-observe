package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/ai"
	alertpkg "github.com/eimsound/lazy-observe/internal/alert"
	"github.com/eimsound/lazy-observe/internal/blob"
	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
	"github.com/eimsound/lazy-observe/internal/scrape"
	"github.com/eimsound/lazy-observe/internal/secret"
)

func TestUnassignedUserProjectIsolationAndReadOnlyEndpoints(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	defaultProj, err := store.CreateProject(ctx, "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	selfProj, _, err := store.BootstrapSelfMonitoring(ctx, "lo_test-self-monitoring-derived-token-value")
	if err != nil {
		t.Fatal(err)
	}

	unassigned, err := store.CreateUser(ctx, "unassigned", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	unassignedCookie := &http.Cookie{
		Name:  "lo_session",
		Value: metadataSession(t, store, unassigned.ID, time.Now(), time.Now().Add(time.Hour)),
	}
	_, unassignedToken, err := store.CreateUserAPIToken(ctx, unassigned.ID, "unassigned-cli")
	if err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer upstream.Close()

	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	alerts := alertpkg.NewService(alertpkg.Config{
		Store:          store,
		GroupWait:      time.Millisecond,
		RepeatInterval: time.Hour,
	})
	t.Cleanup(alerts.Close)
	scrapes := scrape.NewService(scrape.Config{
		Store:         store,
		ConfigPath:    filepath.Join(t.TempDir(), "scrape.yml"),
		ProxySettings: testScrapeProxySettings,
	})
	fakeAI := &assistantFakeAI{responses: []string{`{"signal":"metrics","query":"up","explanation":"ok"}`}}

	gw := newMetadataTestGateway(store, Config{
		Store:       store,
		Tokens:      store,
		Management:  management.New(store),
		Profiles:    store,
		Blobs:       blobs,
		Alerts:      alerts,
		Scrapes:     scrapes,
		Metrics:     upstream.URL,
		Logs:        upstream.URL,
		Traces:      upstream.URL,
		AIEnabled:   true,
		AIClient:    fakeAI,
		RequireCSRF: true,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	doReq := func(method, target, projectSlug, body string, cookie *http.Cookie, bearer string) (int, string, string) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, reader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if projectSlug != "" {
			req.Header.Set("X-LO-Project", projectSlug)
		}
		if cookie != nil {
			req.AddCookie(cookie)
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "rbac-csrf"})
			req.Header.Set(csrfHeaderName, "rbac-csrf")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatalf("%s %s failed: %v", method, target, reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var decoded struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &decoded)
		return resp.StatusCode, decoded.Code, string(raw)
	}

	// Unassigned user sees empty project list (neither default nor lazy-observe).
	for _, cred := range []struct {
		name   string
		cookie *http.Cookie
		bearer string
	}{
		{"cookie", unassignedCookie, ""},
		{"token", nil, unassignedToken},
	} {
		status, _, body := doReq(http.MethodGet, "/api/projects", "", "", cred.cookie, cred.bearer)
		if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
			t.Fatalf("%s GET /api/projects status=%d body=%s want=[]", cred.name, status, body)
		}
	}

	// Unassigned user with 0 projects still reads system info and /api/auth/* own routes.
	for _, tc := range []struct {
		target string
		cookie *http.Cookie
		bearer string
	}{
		{"/api/system/info", unassignedCookie, ""},
		{"/api/system/info", nil, unassignedToken},
		{"/api/auth/me", unassignedCookie, ""},
		{"/api/auth/me", nil, unassignedToken},
		{"/api/auth/tokens", unassignedCookie, ""},
		{"/api/auth/sessions", unassignedCookie, ""},
	} {
		status, _, body := doReq(http.MethodGet, tc.target, "", "", tc.cookie, tc.bearer)
		if status != http.StatusOK {
			t.Fatalf("GET %s failed: status=%d body=%s", tc.target, status, body)
		}
	}

	// Project-scoped routes return 403 project_forbidden (never 401) for both default and lazy-observe.
	projectRoutes := []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, "/api/v1/query?query=up", ""},
		{http.MethodGet, "/api/v1/logs/query?query=*", ""},
		{http.MethodGet, "/api/traces/services", ""},
		{http.MethodGet, "/api/issues", ""},
		{http.MethodGet, "/api/issue-ai/jobs/1", ""},
		{http.MethodGet, "/api/issue-ai/jobs/1/attempts", ""},
		{http.MethodGet, "/api/issue-ai/jobs/1/attempts/1/invocation", ""},
		{http.MethodGet, "/api/issue-ai/jobs/1/context", ""},
		{http.MethodGet, "/api/issues/1/ai-analysis", ""},
		{http.MethodPost, "/api/issues/1/ai-analysis", ""},
		{http.MethodGet, "/api/replay/sessions", ""},
		{http.MethodGet, "/api/profiles", ""},
		{http.MethodGet, "/api/v1/performance/endpoints", ""},
		{http.MethodGet, "/api/v1/performance/vitals", ""},
		{http.MethodGet, "/api/hosts", ""},
		{http.MethodGet, "/api/scrape-targets", ""},
		{http.MethodGet, "/api/scrape-targets/health", ""},
		{http.MethodGet, "/api/alerts", ""},
		{http.MethodGet, "/api/channels", ""},
		{http.MethodPost, "/api/ai/assistant/query", `{"question":"q"}`},
		{http.MethodPost, "/api/ai/assistant/explain", `{"signal":"metrics","query":"up"}`},
	}
	for _, slug := range []string{defaultProj.Slug, selfProj.Slug} {
		for _, rt := range projectRoutes {
			status, code, body := doReq(rt.method, rt.target, slug, rt.body, unassignedCookie, "")
			if status != http.StatusForbidden || code != "project_forbidden" {
				t.Fatalf(
					"cookie %s %s (%s): status=%d code=%q body=%s",
					rt.method, rt.target, slug, status, code, body,
				)
			}
			status, code, body = doReq(rt.method, rt.target, slug, rt.body, nil, unassignedToken)
			if status != http.StatusForbidden || code != "project_forbidden" {
				t.Fatalf(
					"token %s %s (%s): status=%d code=%q body=%s",
					rt.method, rt.target, slug, status, code, body,
				)
			}
		}
		mcpBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
		status, code, body := doReq(http.MethodPost, "/mcp", slug, mcpBody, nil, unassignedToken)
		if status != http.StatusForbidden || code != "project_forbidden" {
			t.Fatalf("MCP (%s) status=%d code=%q body=%s", slug, status, code, body)
		}
	}

	// /api/projects/:id* returns 403 project_forbidden for both default and lazy-observe.
	for _, pid := range []int{defaultProj.ID, selfProj.ID} {
		for _, path := range []string{
			"/api/projects/" + strconv.Itoa(pid),
			"/api/projects/" + strconv.Itoa(pid) + "/tokens",
			"/api/projects/" + strconv.Itoa(pid) + "/ai-config",
			"/api/projects/" + strconv.Itoa(pid) + "/alert-config",
		} {
			status, code, body := doReq(http.MethodGet, path, "", "", unassignedCookie, "")
			if status != http.StatusForbidden || code != "project_forbidden" {
				t.Fatalf("cookie GET %s status=%d code=%q body=%s", path, status, code, body)
			}
		}
	}

	// Nonexistent project returns 404 project_not_found.
	for _, missing := range []struct {
		method string
		target string
		slug   string
		cookie *http.Cookie
		bearer string
	}{
		{http.MethodGet, "/api/v1/query?query=up", "does-not-exist", unassignedCookie, ""},
		{http.MethodGet, "/api/issues", "does-not-exist", nil, unassignedToken},
		{http.MethodGet, "/api/channels", "does-not-exist", unassignedCookie, ""},
		{http.MethodPost, "/mcp", "does-not-exist", nil, unassignedToken},
		{http.MethodGet, "/api/projects/999999", "", unassignedCookie, ""},
		{http.MethodGet, "/api/projects/999999/tokens", "", nil, unassignedToken},
	} {
		bodyPayload := ""
		if missing.method == http.MethodPost {
			bodyPayload = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
		}
		status, code, body := doReq(
			missing.method,
			missing.target,
			missing.slug,
			bodyPayload,
			missing.cookie,
			missing.bearer,
		)
		if status != http.StatusNotFound || code != "project_not_found" {
			t.Fatalf(
				"missing project %s %s status=%d code=%q body=%s",
				missing.method,
				missing.target,
				status,
				code,
				body,
			)
		}
	}
}

func TestProjectMembershipAPIAndLazyObserveAccess(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	defaultProj, err := store.CreateProject(ctx, "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	selfProj, _, err := store.BootstrapSelfMonitoring(ctx, "lo_test-self-monitoring-derived-token-value")
	if err != nil {
		t.Fatal(err)
	}

	adminCookie := sessionCookie(t, store, "rbac-admin", "password-123", meta.RoleAdmin)
	adminID := mustUserID(t, store, "rbac-admin")
	bob, err := store.CreateUser(ctx, "bob", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	bobCookie := &http.Cookie{
		Name:  "lo_session",
		Value: metadataSession(t, store, bob.ID, time.Now(), time.Now().Add(time.Hour)),
	}
	alice, err := store.CreateUser(ctx, "alice", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	alerts := alertpkg.NewService(alertpkg.Config{
		Store:          store,
		GroupWait:      time.Millisecond,
		RepeatInterval: time.Hour,
	})
	t.Cleanup(alerts.Close)
	gw := newMetadataTestGateway(store, Config{
		Store:       store,
		Tokens:      store,
		Management:  management.New(store),
		Alerts:      alerts,
		AIEnabled:   true,
		AIClient:    &assistantFakeAI{},
		RequireCSRF: true,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	send := func(method, target, projectSlug, body string, cookie *http.Cookie, withCSRF bool) (int, string, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, reader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if projectSlug != "" {
			req.Header.Set("X-LO-Project", projectSlug)
		}
		if cookie != nil {
			req.AddCookie(cookie)
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "mem-csrf"})
			if withCSRF {
				req.Header.Set(csrfHeaderName, "mem-csrf")
			}
		}
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatalf("%s %s failed: %v", method, target, reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var decoded struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &decoded)
		return resp.StatusCode, decoded.Code, raw
	}

	selfMembersPath := "/api/projects/" + strconv.Itoa(selfProj.ID) + "/members"
	bobMemberPath := selfMembersPath + "/" + strconv.Itoa(bob.ID)

	// CSRF enforcement on membership mutations.
	status, code, body := send(http.MethodPut, bobMemberPath, "", `{"role":"viewer"}`, adminCookie, false)
	if status != http.StatusForbidden || code != "csrf_failed" {
		t.Fatalf("PUT member without CSRF: status=%d code=%q body=%s", status, code, body)
	}
	status, code, body = send(http.MethodDelete, bobMemberPath, "", "", adminCookie, false)
	if status != http.StatusForbidden || code != "csrf_failed" {
		t.Fatalf("DELETE member without CSRF: status=%d code=%q body=%s", status, code, body)
	}

	// Admin validation guards.
	for _, tc := range []struct {
		name   string
		target string
		body   string
		want   int
	}{
		{"global admin target", selfMembersPath + "/" + strconv.Itoa(adminID), `{"role":"member"}`, http.StatusBadRequest},
		{"invalid role", bobMemberPath, `{"role":"admin"}`, http.StatusBadRequest},
		{"unknown field", bobMemberPath, `{"role":"viewer","extra":true}`, http.StatusBadRequest},
		{"nonexistent user", selfMembersPath + "/999999", `{"role":"viewer"}`, http.StatusNotFound},
	} {
		status, _, body = send(http.MethodPut, tc.target, "", tc.body, adminCookie, true)
		if status != tc.want {
			t.Fatalf("%s: status=%d want=%d body=%s", tc.name, status, tc.want, body)
		}
	}

	// Admin grants Bob viewer membership on protected lazy-observe.
	status, _, body = send(http.MethodPut, bobMemberPath, "", `{"role":"viewer"}`, adminCookie, true)
	if status != http.StatusOK {
		t.Fatalf("grant viewer failed: status=%d body=%s", status, body)
	}
	var upserted projectMemberResponse
	if err := json.Unmarshal(body, &upserted); err != nil {
		t.Fatal(err)
	}
	if upserted.UserID != bob.ID || upserted.Username != "bob" || upserted.Role != meta.ProjectRoleViewer ||
		upserted.CreatedAt.IsZero() || upserted.UpdatedAt.IsZero() {
		t.Fatalf("unexpected upserted member DTO: %+v", upserted)
	}

	// GET /api/projects/:id/members requires admin and returns {"members":[...]}.
	status, _, body = send(http.MethodGet, selfMembersPath, "", "", bobCookie, true)
	if status != http.StatusForbidden {
		t.Fatalf("bob GET members status=%d want=403 body=%s", status, body)
	}
	status, _, body = send(http.MethodGet, selfMembersPath, "", "", adminCookie, true)
	if status != http.StatusOK {
		t.Fatalf("admin GET members status=%d body=%s", status, body)
	}
	var memberList struct {
		Members []projectMemberResponse `json:"members"`
	}
	if err := json.Unmarshal(body, &memberList); err != nil || len(memberList.Members) != 1 ||
		memberList.Members[0].UserID != bob.ID || memberList.Members[0].Role != meta.ProjectRoleViewer {
		t.Fatalf("unexpected member list: err=%v body=%s", err, body)
	}

	// Bob sees ONLY lazy-observe (with role=viewer), never default.
	status, _, body = send(http.MethodGet, "/api/projects", "", "", bobCookie, true)
	if status != http.StatusOK {
		t.Fatalf("bob GET /api/projects status=%d body=%s", status, body)
	}
	var projects []projectResponse
	if err := json.Unmarshal(body, &projects); err != nil || len(projects) != 1 ||
		projects[0].ID != strconv.Itoa(selfProj.ID) || projects[0].Role != meta.ProjectRoleViewer {
		t.Fatalf("bob project list=%s err=%v", body, err)
	}
	status, _, body = send(http.MethodGet, "/api/projects/"+strconv.Itoa(selfProj.ID), "", "", bobCookie, true)
	if status != http.StatusOK {
		t.Fatalf("bob GET self project status=%d body=%s", status, body)
	}
	var single projectResponse
	if err := json.Unmarshal(body, &single); err != nil || single.Role != meta.ProjectRoleViewer {
		t.Fatalf("bob GET self project role mismatch: %s", body)
	}
	status, code, _ = send(http.MethodGet, "/api/projects/"+strconv.Itoa(defaultProj.ID), "", "", bobCookie, true)
	if status != http.StatusForbidden || code != "project_forbidden" {
		t.Fatalf("bob GET default project status=%d code=%q want=403 project_forbidden", status, code)
	}

	// Viewer reads succeed on lazy-observe, writes fail with 403.
	if status, _, body = send(
		http.MethodGet,
		"/api/issues",
		selfProj.Slug,
		"",
		bobCookie,
		true,
	); status != http.StatusOK {
		t.Fatalf("bob viewer read issues status=%d body=%s", status, body)
	}
	if status, _, body = send(
		http.MethodGet,
		"/api/projects/"+strconv.Itoa(selfProj.ID)+"/tokens",
		"", "", bobCookie, true,
	); status != http.StatusOK {
		t.Fatalf("bob viewer read tokens status=%d body=%s", status, body)
	}
	if status, _, _ = send(
		http.MethodPut,
		"/api/projects/"+strconv.Itoa(selfProj.ID)+"/ai-config",
		"", `{"automatic_issue_analysis_enabled":false,"automatic_daily_limit":3}`, bobCookie, true,
	); status != http.StatusForbidden {
		t.Fatalf("bob viewer PUT ai-config status=%d want=403", status)
	}
	if status, _, _ = send(
		http.MethodPost,
		"/api/alert-rules",
		selfProj.Slug, `{"name":"SelfRule","signal":"metrics","expr":"up == 0"}`, bobCookie, true,
	); status != http.StatusForbidden {
		t.Fatalf("bob viewer POST alert-rule status=%d want=403", status)
	}

	// Upgrade Bob to member on lazy-observe: writes succeed, admin routes remain 403.
	status, _, body = send(http.MethodPut, bobMemberPath, "", `{"role":"member"}`, adminCookie, true)
	if status != http.StatusOK {
		t.Fatalf("upgrade to member failed: status=%d body=%s", status, body)
	}
	if status, _, body = send(
		http.MethodPut,
		"/api/projects/"+strconv.Itoa(selfProj.ID)+"/ai-config",
		"", `{"automatic_issue_analysis_enabled":false,"automatic_daily_limit":3}`, bobCookie, true,
	); status != http.StatusForbidden {
		t.Fatalf("bob member PUT ai-config status=%d body=%s", status, body)
	}
	if status, _, body = send(
		http.MethodPost,
		"/api/alert-rules",
		selfProj.Slug, `{"name":"SelfRule","signal":"metrics","expr":"up == 0"}`, bobCookie, true,
	); status != http.StatusCreated {
		t.Fatalf("bob member POST alert-rule status=%d body=%s", status, body)
	}
	for _, adminOnly := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, selfMembersPath, ""},
		{http.MethodPut, selfMembersPath + "/" + strconv.Itoa(alice.ID), `{"role":"viewer"}`},
		{http.MethodDelete, selfMembersPath + "/" + strconv.Itoa(alice.ID), ""},
		{http.MethodPost, "/api/projects/" + strconv.Itoa(selfProj.ID) + "/tokens", `{"name":"t"}`},
		{http.MethodDelete, "/api/projects/" + strconv.Itoa(selfProj.ID), ""},
	} {
		status, _, body = send(adminOnly.method, adminOnly.target, "", adminOnly.body, bobCookie, true)
		if status != http.StatusForbidden {
			t.Fatalf("bob member %s %s status=%d want=403 body=%s", adminOnly.method, adminOnly.target, status, body)
		}
	}

	// Admin removes Bob's membership -> immediate 403 project_forbidden.
	status, _, body = send(http.MethodDelete, bobMemberPath, "", "", adminCookie, true)
	if status != http.StatusNoContent {
		t.Fatalf("DELETE member failed: status=%d body=%s", status, body)
	}
	status, _, body = send(http.MethodGet, "/api/projects", "", "", bobCookie, true)
	if status != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("after removal GET /api/projects status=%d body=%s", status, body)
	}
	status, code, _ = send(http.MethodGet, "/api/issues", selfProj.Slug, "", bobCookie, true)
	if status != http.StatusForbidden || code != "project_forbidden" {
		t.Fatalf("after removal GET /api/issues status=%d code=%q want=403 project_forbidden", status, code)
	}

	// Audit records persisted for project_member.upsert and project_member.delete.
	records, err := store.ListAudit(ctx, meta.AuditListOptions{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var sawUpsert, sawDelete bool
	for _, rec := range records {
		if rec.Action == "project_member.upsert" && rec.Success && rec.TargetID == bob.ID &&
			rec.TargetName == "bob" && rec.ProjectID == selfProj.ID && rec.ProjectSlug == meta.SelfMonitoringProjectSlug {
			sawUpsert = true
		}
		if rec.Action == "project_member.delete" && rec.Success && rec.TargetID == bob.ID &&
			rec.TargetName == "bob" && rec.ProjectID == selfProj.ID && rec.ProjectSlug == meta.SelfMonitoringProjectSlug {
			sawDelete = true
		}
	}
	if !sawUpsert || !sawDelete {
		t.Fatalf("missing member audit records: upsert=%t delete=%t records=%#v", sawUpsert, sawDelete, records)
	}
}

func TestScopedUserAPITokensAndFailClosedDeletion(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateProject(ctx, "Beta", "beta")
	if err != nil {
		t.Fatal(err)
	}
	gamma, err := store.CreateProject(ctx, "Gamma", "gamma")
	if err != nil {
		t.Fatal(err)
	}

	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBox(box)

	adminCookie := sessionCookie(t, store, "scope-admin", "password-123", meta.RoleAdmin)
	alice, err := store.CreateUser(ctx, "alice", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, alpha.ID, alice.ID, meta.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, beta.ID, alice.ID, meta.ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	aliceCookie := &http.Cookie{
		Name:  "lo_session",
		Value: metadataSession(t, store, alice.ID, time.Now(), time.Now().Add(time.Hour)),
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer upstream.Close()
	alerts := alertpkg.NewService(alertpkg.Config{Store: store, GroupWait: time.Millisecond, RepeatInterval: time.Hour})
	t.Cleanup(alerts.Close)
	gw := newMetadataTestGateway(store, Config{
		Store:       store,
		Tokens:      store,
		Management:  management.New(store),
		Alerts:      alerts,
		Metrics:     upstream.URL,
		RequireCSRF: true,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	send := func(method, target, projectSlug, body string, cookie *http.Cookie, bearer string) (int, string, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, reader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if target == "/mcp" {
			req.Header.Set("Accept", "application/json, text/event-stream")
		}
		if projectSlug != "" {
			req.Header.Set("X-LO-Project", projectSlug)
		}
		if cookie != nil {
			req.AddCookie(cookie)
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "scope-csrf"})
			req.Header.Set(csrfHeaderName, "scope-csrf")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatalf("%s %s failed: %v", method, target, reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var decoded struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &decoded)
		return resp.StatusCode, decoded.Code, raw
	}

	// Token creation: default all_accessible + selected_projects with numeric and string project_ids.
	status, _, body := send(http.MethodPost, "/api/auth/tokens", "", `{"name":"default-scope"}`, aliceCookie, "")
	if status != http.StatusCreated {
		t.Fatalf("default token create status=%d body=%s", status, body)
	}
	var allTok issuedUserAPITokenResponse
	if err := json.Unmarshal(body, &allTok); err != nil ||
		allTok.ProjectScope != meta.TokenScopeAllAccessible || len(allTok.ProjectIDs) != 0 {
		t.Fatalf("unexpected all_accessible token: err=%v body=%s", err, body)
	}

	status, _, body = send(
		http.MethodPost,
		"/api/auth/tokens",
		"",
		`{"name":"alpha-num","project_scope":"selected_projects","project_ids":[`+strconv.Itoa(alpha.ID)+`]}`,
		aliceCookie,
		"",
	)
	if status != http.StatusCreated {
		t.Fatalf("selected_projects numeric create status=%d body=%s", status, body)
	}
	var alphaNumTok issuedUserAPITokenResponse
	if err := json.Unmarshal(body, &alphaNumTok); err != nil ||
		alphaNumTok.ProjectScope != meta.TokenScopeSelectedProjects ||
		len(alphaNumTok.ProjectIDs) != 1 || alphaNumTok.ProjectIDs[0] != alpha.ID ||
		!strings.HasPrefix(alphaNumTok.Value, "lou_") {
		t.Fatalf("unexpected selected_projects numeric token: err=%v body=%s", err, body)
	}

	status, _, body = send(
		http.MethodPost,
		"/api/auth/tokens",
		"",
		`{"name":"alpha-str","project_scope":"selected_projects","project_ids":["`+strconv.Itoa(alpha.ID)+`"]}`,
		aliceCookie,
		"",
	)
	if status != http.StatusCreated {
		t.Fatalf("selected_projects string create status=%d body=%s", status, body)
	}
	var alphaStrTok issuedUserAPITokenResponse
	if err := json.Unmarshal(body, &alphaStrTok); err != nil ||
		alphaStrTok.ProjectScope != meta.TokenScopeSelectedProjects ||
		len(alphaStrTok.ProjectIDs) != 1 || alphaStrTok.ProjectIDs[0] != alpha.ID {
		t.Fatalf("unexpected selected_projects string token: err=%v body=%s", err, body)
	}

	// GET /api/auth/tokens returns project_scope and project_ids.
	status, _, body = send(http.MethodGet, "/api/auth/tokens", "", "", aliceCookie, "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/auth/tokens status=%d body=%s", status, body)
	}
	var listedTokens []userAPITokenResponse
	if err := json.Unmarshal(body, &listedTokens); err != nil || len(listedTokens) != 3 {
		t.Fatalf("GET /api/auth/tokens decode err=%v body=%s", err, body)
	}
	for _, tok := range listedTokens {
		if tok.Name == "alpha-num" &&
			(tok.ProjectScope != meta.TokenScopeSelectedProjects ||
				len(tok.ProjectIDs) != 1 || tok.ProjectIDs[0] != alpha.ID) {
			t.Fatalf("listed alpha-num mismatch: %+v", tok)
		}
		if tok.Name == "default-scope" &&
			(tok.ProjectScope != meta.TokenScopeAllAccessible || len(tok.ProjectIDs) != 0) {
			t.Fatalf("listed default-scope mismatch: %+v", tok)
		}
	}

	// Validation errors and non-escalation on POST /api/auth/tokens.
	for _, bad := range []struct {
		name     string
		body     string
		want     int
		wantCode string
	}{
		{"empty selected_projects", `{"name":"x","project_scope":"selected_projects","project_ids":[]}`, http.StatusBadRequest, ""},
		{"zero project id", `{"name":"x","project_scope":"selected_projects","project_ids":[0]}`, http.StatusBadRequest, ""},
		{"negative project id", `{"name":"x","project_scope":"selected_projects","project_ids":[-1]}`, http.StatusBadRequest, ""},
		{"nonexistent project", `{"name":"x","project_scope":"selected_projects","project_ids":[999999]}`, http.StatusNotFound, "project_not_found"},
		{"unauthorized project", `{"name":"x","project_scope":"selected_projects","project_ids":[` + strconv.Itoa(gamma.ID) + `]}`, http.StatusForbidden, "project_forbidden"},
		{"all_accessible with ids", `{"name":"x","project_scope":"all_accessible","project_ids":[` + strconv.Itoa(alpha.ID) + `]}`, http.StatusBadRequest, ""},
		{"invalid project_scope", `{"name":"x","project_scope":"everything"}`, http.StatusBadRequest, ""},
		{"unknown field", `{"name":"x","extra":1}`, http.StatusBadRequest, ""},
	} {
		status, code, body := send(http.MethodPost, "/api/auth/tokens", "", bad.body, aliceCookie, "")
		if status != bad.want || (bad.wantCode != "" && code != bad.wantCode) {
			t.Fatalf("%s: status=%d code=%q want=%d %q body=%s", bad.name, status, code, bad.want, bad.wantCode, body)
		}
	}
	if status, _, _ := send(
		http.MethodPost,
		"/api/auth/tokens",
		"",
		`{"name":"escalate"}`,
		nil,
		alphaNumTok.Value,
	); status != http.StatusUnauthorized {
		t.Fatalf("lou_ bearer POST /api/auth/tokens status=%d want=401", status)
	}

	// Intersected access for Alice's [alpha] scoped token.
	status, _, body = send(http.MethodGet, "/api/projects", "", "", nil, alphaNumTok.Value)
	if status != http.StatusOK {
		t.Fatalf("scoped GET /api/projects status=%d body=%s", status, body)
	}
	var aliceProjects []projectResponse
	if err := json.Unmarshal(body, &aliceProjects); err != nil || len(aliceProjects) != 1 ||
		aliceProjects[0].ID != strconv.Itoa(alpha.ID) || aliceProjects[0].Role != meta.ProjectRoleMember {
		t.Fatalf("scoped alice projects=%s err=%v", body, err)
	}
	if status, _, _ := send(
		http.MethodGet,
		"/api/projects/"+strconv.Itoa(alpha.ID),
		"", "", nil, alphaNumTok.Value,
	); status != http.StatusOK {
		t.Fatalf("scoped GET alpha status=%d want=200", status)
	}
	if status, code, _ := send(
		http.MethodGet,
		"/api/projects/"+strconv.Itoa(beta.ID),
		"", "", nil, alphaNumTok.Value,
	); status != http.StatusForbidden || code != "project_forbidden" {
		t.Fatalf("scoped GET beta status=%d code=%q want=403 project_forbidden", status, code)
	}
	if status, code, _ := send(
		http.MethodGet,
		"/api/v1/query?query=up",
		beta.Slug, "", nil, alphaNumTok.Value,
	); status != http.StatusForbidden || code != "project_forbidden" {
		t.Fatalf("scoped query beta status=%d code=%q want=403 project_forbidden", status, code)
	}
	mcpInit := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	if status, _, body = send(
		http.MethodPost,
		"/mcp",
		alpha.Slug,
		mcpInit,
		nil,
		alphaNumTok.Value,
	); status != http.StatusOK {
		t.Fatalf("scoped MCP alpha status=%d body=%s", status, body)
	}
	if status, code, _ := send(
		http.MethodPost,
		"/mcp",
		beta.Slug, mcpInit, nil, alphaNumTok.Value,
	); status != http.StatusForbidden || code != "project_forbidden" {
		t.Fatalf("scoped MCP beta status=%d code=%q want=403 project_forbidden", status, code)
	}

	// Global admin holding a selected_projects token is also intersected on all project routes and /api/channels.
	status, _, body = send(
		http.MethodPost,
		"/api/auth/tokens",
		"",
		`{"name":"admin-alpha","project_scope":"selected_projects","project_ids":[`+strconv.Itoa(alpha.ID)+`]}`,
		adminCookie,
		"",
	)
	if status != http.StatusCreated {
		t.Fatalf("admin scoped token create status=%d body=%s", status, body)
	}
	var adminScoped issuedUserAPITokenResponse
	if err := json.Unmarshal(body, &adminScoped); err != nil {
		t.Fatal(err)
	}
	status, _, body = send(http.MethodGet, "/api/projects", "", "", nil, adminScoped.Value)
	var adminProjects []projectResponse
	if status != http.StatusOK || json.Unmarshal(body, &adminProjects) != nil ||
		len(adminProjects) != 1 || adminProjects[0].ID != strconv.Itoa(alpha.ID) ||
		adminProjects[0].Role != meta.RoleAdmin {
		t.Fatalf("admin scoped GET /api/projects status=%d body=%s", status, body)
	}
	for _, outOfScope := range []struct {
		method string
		target string
		slug   string
		body   string
	}{
		{http.MethodGet, "/api/projects/" + strconv.Itoa(beta.ID), "", ""},
		{http.MethodPatch, "/api/projects/" + strconv.Itoa(beta.ID), "", `{"name":"Beta2"}`},
		{http.MethodGet, "/api/projects/" + strconv.Itoa(beta.ID) + "/members", "", ""},
		{http.MethodGet, "/api/v1/query?query=up", beta.Slug, ""},
		{http.MethodGet, "/api/channels", beta.Slug, ""},
	} {
		status, code, respBody := send(
			outOfScope.method,
			outOfScope.target,
			outOfScope.slug,
			outOfScope.body,
			nil,
			adminScoped.Value,
		)
		if status != http.StatusForbidden || code != "project_forbidden" {
			t.Fatalf(
				"admin scoped %s %s (%s) status=%d code=%q body=%s",
				outOfScope.method, outOfScope.target, outOfScope.slug, status, code, respBody,
			)
		}
	}
	if status, _, body = send(
		http.MethodGet,
		"/api/channels",
		alpha.Slug,
		"",
		nil,
		adminScoped.Value,
	); status != http.StatusOK {
		t.Fatalf("admin scoped GET /api/channels (alpha) status=%d body=%s", status, body)
	}

	// Deleting alpha leaves selected_projects token with 0 accessible projects (strict fail-closed).
	if status, _, body = send(
		http.MethodDelete,
		"/api/projects/"+strconv.Itoa(alpha.ID),
		"", "", adminCookie, "",
	); status != http.StatusNoContent {
		t.Fatalf("delete alpha status=%d body=%s", status, body)
	}
	status, _, body = send(http.MethodGet, "/api/projects", "", "", nil, alphaNumTok.Value)
	if status != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("fail-closed GET /api/projects after project delete status=%d body=%s want=[]", status, body)
	}
	if status, code, _ := send(
		http.MethodGet,
		"/api/v1/query?query=up",
		beta.Slug, "", nil, alphaNumTok.Value,
	); status != http.StatusForbidden || code != "project_forbidden" {
		t.Fatalf("after alpha delete beta query status=%d code=%q want=403 project_forbidden", status, code)
	}
	if status, code, _ := send(
		http.MethodGet,
		"/api/v1/query?query=up",
		alpha.Slug, "", nil, alphaNumTok.Value,
	); status != http.StatusNotFound || code != "project_not_found" {
		t.Fatalf("after alpha delete alpha query status=%d code=%q want=404 project_not_found", status, code)
	}
}

func TestChannelsEndpointProjectScopedRBAC(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBox(box)

	// Project-scoped /api/channels (requires X-LO-Project / project context for all callers including global admin).
	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateProject(ctx, "Beta", "beta")
	if err != nil {
		t.Fatal(err)
	}

	adminCookie := sessionCookie(t, store, "ch-admin", "password-123", meta.RoleAdmin)
	adminID := mustUserID(t, store, "ch-admin")
	_, adminAlphaTok, err := store.CreateScopedUserAPIToken(
		ctx,
		adminID,
		"ch-admin-alpha",
		meta.TokenScopeSelectedProjects,
		[]int{alpha.ID},
	)
	if err != nil {
		t.Fatal(err)
	}
	memberCookie := projectSessionCookie(t, store, alpha.ID, "ch-member", "password-123", meta.ProjectRoleMember)
	viewerCookie := projectSessionCookie(t, store, alpha.ID, "ch-viewer", "password-123", meta.ProjectRoleViewer)
	unassignedCookie := sessionCookie(t, store, "ch-unassigned", "password-123", meta.RoleUser)

	alerts := alertpkg.NewService(alertpkg.Config{Store: store, GroupWait: time.Millisecond, RepeatInterval: time.Hour})
	t.Cleanup(alerts.Close)
	gw := newMetadataTestGateway(store, Config{Store: store, Tokens: store, Alerts: alerts})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	enabled := true
	alphaCh, err := alerts.CreateChannel(ctx, alpha.Slug, alertpkg.ChannelInput{
		Type:    "webhook",
		Name:    "Ops Hook",
		Enabled: &enabled,
		Config:  map[string]any{"url": "https://hooks.example.com/hook", "secret": "whsec_secret_value"},
	})
	if err != nil {
		t.Fatal(err)
	}

	reqChannels := func(method, path, slug string, cookie *http.Cookie, bearer string, bodyPayload string) (int, string, string) {
		t.Helper()
		var reader io.Reader
		if bodyPayload != "" {
			reader = strings.NewReader(bodyPayload)
		}
		req := httptest.NewRequest(method, path, reader)
		if bodyPayload != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if slug != "" {
			req.Header.Set("X-LO-Project", slug)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var decoded struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &decoded)
		return resp.StatusCode, decoded.Code, string(raw)
	}

	// Global admin session without "default" project gets 404 project_not_found when X-LO-Project is omitted.
	if status, code, body := reqChannels(
		http.MethodGet,
		"/api/channels",
		"",
		adminCookie,
		"",
		"",
	); status != http.StatusNotFound ||
		code != "project_not_found" {
		t.Fatalf("admin session GET /api/channels without default status=%d code=%q body=%s", status, code, body)
	}

	// Global admin session on alpha gets redacted config; on beta sees empty list.
	status, _, body := reqChannels(http.MethodGet, "/api/channels", alpha.Slug, adminCookie, "", "")
	if status != http.StatusOK || !strings.Contains(body, `"config"`) ||
		!strings.Contains(body, `[REDACTED]`) || strings.Contains(body, "whsec_secret_value") {
		t.Fatalf("admin session GET /api/channels alpha status=%d body=%s", status, body)
	}
	if status, _, betaBody := reqChannels(
		http.MethodGet,
		"/api/channels",
		beta.Slug,
		adminCookie,
		"",
		"",
	); status != http.StatusOK ||
		strings.TrimSpace(betaBody) != "[]" {
		t.Fatalf("admin session GET /api/channels beta status=%d body=%s", status, betaBody)
	}
	// Cross-project channel ID returns 404 when accessed under beta.
	if status, _, _ := reqChannels(
		http.MethodPatch, "/api/channels/"+strconv.Itoa(alphaCh.ID), beta.Slug, adminCookie, "", `{"name":"hijack"}`,
	); status != http.StatusNotFound {
		t.Fatalf("cross-project PATCH status=%d want=404", status)
	}

	// Project member on alpha gets 200 with redacted config and can mutate alpha channels.
	status, _, body = reqChannels(http.MethodGet, "/api/channels", alpha.Slug, memberCookie, "", "")
	if status != http.StatusOK || !strings.Contains(body, `"config"`) ||
		!strings.Contains(body, `[REDACTED]`) || strings.Contains(body, "whsec_secret_value") {
		t.Fatalf("member GET /api/channels status=%d body=%s", status, body)
	}
	if status, _, body = reqChannels(
		http.MethodPost, "/api/channels", alpha.Slug, memberCookie, "",
		`{"type":"webhook","name":"Member Hook","enabled":true,"config":{"url":"https://hooks.example.com/m"}}`,
	); status != http.StatusCreated {
		t.Fatalf("member POST /api/channels status=%d body=%s", status, body)
	}

	// Project viewer on alpha gets 403.
	if status, _, _ = reqChannels(
		http.MethodGet,
		"/api/channels",
		alpha.Slug,
		viewerCookie,
		"",
		"",
	); status != http.StatusForbidden {
		t.Fatalf("viewer GET /api/channels status=%d want=403", status)
	}

	// Unassigned user gets 403 project_forbidden.
	if status, code, _ := reqChannels(
		http.MethodGet,
		"/api/channels",
		alpha.Slug,
		unassignedCookie,
		"",
		"",
	); status != http.StatusForbidden ||
		code != "project_forbidden" {
		t.Fatalf("unassigned GET /api/channels status=%d code=%q want=403 project_forbidden", status, code)
	}

	// Nonexistent project returns 404 project_not_found.
	if status, code, _ := reqChannels(
		http.MethodGet,
		"/api/channels",
		"missing",
		memberCookie,
		"",
		"",
	); status != http.StatusNotFound ||
		code != "project_not_found" {
		t.Fatalf("missing GET /api/channels status=%d code=%q want=404 project_not_found", status, code)
	}

	// Global admin holding selected_projects lou_ token: alpha allowed (redacted config), beta denied.
	status, _, body = reqChannels(http.MethodGet, "/api/channels", alpha.Slug, nil, adminAlphaTok, "")
	if status != http.StatusOK || !strings.Contains(body, `"config"`) {
		t.Fatalf("admin scoped alpha GET /api/channels status=%d body=%s", status, body)
	}
	if status, code, _ := reqChannels(
		http.MethodGet,
		"/api/channels",
		beta.Slug,
		nil,
		adminAlphaTok,
		"",
	); status != http.StatusForbidden ||
		code != "project_forbidden" {
		t.Fatalf("admin scoped beta GET /api/channels status=%d code=%q want=403 project_forbidden", status, code)
	}
}

func TestProjectRBACScopedAdminTokenDeniedOnInstanceWideEndpoints(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBox(box)

	alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := store.CreateProject(ctx, "Beta", "beta")
	if err != nil {
		t.Fatal(err)
	}

	adminCookie := sessionCookie(t, store, "scoped-admin", "password-123", meta.RoleAdmin)
	adminID := mustUserID(t, store, "scoped-admin")
	_, adminAllTok, err := store.CreateUserAPIToken(ctx, adminID, "admin-all-accessible")
	if err != nil {
		t.Fatal(err)
	}
	_, adminAlphaTok, err := store.CreateScopedUserAPIToken(
		ctx,
		adminID,
		"admin-selected-alpha",
		meta.TokenScopeSelectedProjects,
		[]int{alpha.ID},
	)
	if err != nil {
		t.Fatal(err)
	}

	targetUser, err := store.CreateUser(ctx, "target-user", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	aiProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "gpt-test",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "pong"}}},
		})
	}))
	defer aiProvider.Close()

	alerts := alertpkg.NewService(alertpkg.Config{Store: store, GroupWait: time.Millisecond, RepeatInterval: time.Hour})
	t.Cleanup(alerts.Close)
	enabled := true
	ch, err := alerts.CreateChannel(ctx, alpha.Slug, alertpkg.ChannelInput{
		Type:    "webhook",
		Name:    "Primary Hook",
		Enabled: &enabled,
		Config:  map[string]any{"url": "https://hooks.example.com/hook", "secret": "whsec_secret"},
	})
	if err != nil {
		t.Fatal(err)
	}

	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          store,
		Management:      management.New(store),
		Alerts:          alerts,
		AISettingsStore: store,
		AISecretBox:     box,
		AIBuildClient:   ai.New,
		AITimeout:       time.Second,
		OutboundPolicy:  outbound.Policy{AllowPrivate: true},
		MetricsEndpoint: MetricsEndpointConfig{Enabled: true},
		RequireCSRF:     true,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	send := func(method, target, projectSlug, body string, cookie *http.Cookie, bearer string) (int, string, []byte) {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, reader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if projectSlug != "" {
			req.Header.Set("X-LO-Project", projectSlug)
		}
		if cookie != nil {
			req.AddCookie(cookie)
			req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "admin-csrf"})
			req.Header.Set(csrfHeaderName, "admin-csrf")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, reqErr := app.Test(req)
		if reqErr != nil {
			t.Fatalf("%s %s failed: %v", method, target, reqErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var decoded struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &decoded)
		return resp.StatusCode, decoded.Code, raw
	}

	// Configure AI settings via admin session so POST /api/ai/test exercises the full happy path for unscoped admins.
	aiConfigBody, err := json.Marshal(map[string]any{
		"enabled":  true,
		"provider": "openai",
		"base_url": aiProvider.URL,
		"api_key":  "sk-test-key",
		"model":    "gpt-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if status, _, body := send(
		http.MethodPut,
		"/api/ai/settings",
		"",
		string(aiConfigBody),
		adminCookie,
		"",
	); status != http.StatusOK {
		t.Fatalf("seed AI settings status=%d body=%s", status, body)
	}

	targetUserIDStr := strconv.Itoa(targetUser.ID)
	channelIDStr := strconv.Itoa(ch.ID)

	// Global admin holding a selected_projects lou_ token MUST receive 403 project_forbidden
	// on every instance-wide roleAdmin endpoint, including privilege-escalation paths.
	instanceWideAdminCalls := []struct {
		name   string
		method string
		target string
		slug   string
		body   string
	}{
		{"list users", http.MethodGet, "/api/users", "", ""},
		{"get user", http.MethodGet, "/api/users/" + targetUserIDStr, "", ""},
		{
			"create admin user escalation",
			http.MethodPost,
			"/api/users",
			"",
			`{"username":"escalated-admin","password":"password-123","role":"admin"}`,
		},
		{
			"create admin user escalation with alpha header",
			http.MethodPost,
			"/api/users",
			alpha.Slug,
			`{"username":"escalated-admin-hdr","password":"password-123","role":"admin"}`,
		},
		{"patch promote user", http.MethodPatch, "/api/users/" + targetUserIDStr, "", `{"role":"admin"}`},
		{"put promote user", http.MethodPut, "/api/users/" + targetUserIDStr, "", `{"role":"admin"}`},
		{"delete user", http.MethodDelete, "/api/users/" + targetUserIDStr, "", ""},
		{"list audit", http.MethodGet, "/api/audit", "", ""},
		{"list agent tokens", http.MethodGet, "/api/ai/agent-tokens", "", ""},
		{"create agent token", http.MethodPost, "/api/ai/agent-tokens", "", `{"name":"test"}`},
		{"revoke agent token", http.MethodDelete, "/api/ai/agent-tokens/1", "", ""},
		{"list agents", http.MethodGet, "/api/ai/agents", "", ""},
		{"get ai settings", http.MethodGet, "/api/ai/settings", "", ""},
		{"put ai settings", http.MethodPut, "/api/ai/settings", "", `{"enabled":false}`},
		{"post ai test", http.MethodPost, "/api/ai/test", "", `{}`},
		{"create project", http.MethodPost, "/api/projects", "", `{"name":"Gamma","slug":"gamma"}`},
		{
			"create project with alpha header",
			http.MethodPost,
			"/api/projects",
			alpha.Slug,
			`{"name":"Gamma","slug":"gamma"}`,
		},
		{"error inbox diagnostics", http.MethodGet, "/api/system/error-inbox", "", ""},
		{"prometheus metrics", http.MethodGet, "/metrics", "", ""},
	}
	for _, tc := range instanceWideAdminCalls {
		status, code, respBody := send(tc.method, tc.target, tc.slug, tc.body, nil, adminAlphaTok)
		if status != http.StatusForbidden || code != "project_forbidden" {
			t.Fatalf(
				"%s: status=%d code=%q want=403 project_forbidden body=%s",
				tc.name, status, code, respBody,
			)
		}
	}

	// Verify zero side effects from denied calls (no privilege escalation or mutations).
	if _, err := store.UserByUsername(ctx, "escalated-admin"); !meta.IsNotFound(err) {
		t.Fatalf("escalated-admin should not exist, err=%v", err)
	}
	if _, err := store.UserByUsername(ctx, "escalated-admin-hdr"); !meta.IsNotFound(err) {
		t.Fatalf("escalated-admin-hdr should not exist, err=%v", err)
	}
	reloadedTarget, err := store.GetUser(ctx, targetUser.ID)
	if err != nil || reloadedTarget.Role != meta.RoleUser {
		t.Fatalf("target user mutated: user=%+v err=%v", reloadedTarget, err)
	}
	if _, err := store.ProjectBySlug(ctx, "gamma"); !meta.IsNotFound(err) {
		t.Fatalf("gamma project should not exist, err=%v", err)
	}
	channels, err := alerts.ListChannels(ctx, alpha.Slug)
	if err != nil || len(channels) != 1 || channels[0].Name != "Primary Hook" {
		t.Fatalf("channels unexpectedly mutated: channels=%+v err=%v", channels, err)
	}

	// Scoped admin token still works on allowed non-admin and bound-project routes.
	if status, _, body := send(
		http.MethodGet,
		"/api/system/info",
		"",
		"",
		nil,
		adminAlphaTok,
	); status != http.StatusOK {
		t.Fatalf("scoped admin GET /api/system/info status=%d body=%s", status, body)
	}
	status, _, projectsBody := send(http.MethodGet, "/api/projects", "", "", nil, adminAlphaTok)
	var scopedProjects []projectResponse
	if status != http.StatusOK || json.Unmarshal(projectsBody, &scopedProjects) != nil ||
		len(scopedProjects) != 1 || scopedProjects[0].ID != strconv.Itoa(alpha.ID) {
		t.Fatalf("scoped admin GET /api/projects status=%d body=%s", status, projectsBody)
	}
	if status, _, body := send(
		http.MethodGet,
		"/api/projects/"+strconv.Itoa(alpha.ID),
		"", "", nil, adminAlphaTok,
	); status != http.StatusOK {
		t.Fatalf("scoped admin GET alpha status=%d body=%s", status, body)
	}
	if status, _, body := send(
		http.MethodGet,
		"/api/projects/"+strconv.Itoa(alpha.ID)+"/members",
		"", "", nil, adminAlphaTok,
	); status != http.StatusOK {
		t.Fatalf("scoped admin GET alpha members status=%d body=%s", status, body)
	}
	if status, _, body := send(
		http.MethodGet,
		"/api/channels",
		alpha.Slug,
		"",
		nil,
		adminAlphaTok,
	); status != http.StatusOK {
		t.Fatalf("scoped admin GET /api/channels (alpha) status=%d body=%s", status, body)
	}
	if status, _, body := send(
		http.MethodPatch,
		"/api/channels/"+channelIDStr,
		alpha.Slug,
		`{"name":"ScopedUpdated"}`,
		nil,
		adminAlphaTok,
	); status != http.StatusOK {
		t.Fatalf("scoped admin PATCH /api/channels (alpha) status=%d body=%s", status, body)
	}
	for _, outOfScope := range []struct {
		method string
		target string
		slug   string
		body   string
	}{
		{http.MethodGet, "/api/projects/" + strconv.Itoa(beta.ID), "", ""},
		{http.MethodGet, "/api/channels", beta.Slug, ""},
		{http.MethodPost, "/api/channels", beta.Slug, `{"type":"webhook","name":"x","config":{"url":"https://hooks.example.com/x"}}`},
		{http.MethodPatch, "/api/channels/" + channelIDStr, beta.Slug, `{"name":"x"}`},
	} {
		if status, code, body := send(
			outOfScope.method,
			outOfScope.target,
			outOfScope.slug,
			outOfScope.body,
			nil,
			adminAlphaTok,
		); status != http.StatusForbidden || code != "project_forbidden" {
			t.Fatalf(
				"scoped admin out-of-scope %s %s (%s) status=%d code=%q body=%s",
				outOfScope.method, outOfScope.target, outOfScope.slug, status, code, body,
			)
		}
	}

	// Both all_accessible admin lou_ token and admin session continue working on instance-wide admin endpoints.
	for _, caller := range []struct {
		name   string
		cookie *http.Cookie
		bearer string
	}{
		{"all_accessible admin token", nil, adminAllTok},
		{"admin session", adminCookie, ""},
	} {
		for _, target := range []string{
			"/api/users",
			"/api/audit",
			"/api/ai/settings",
			"/api/system/error-inbox",
			"/metrics",
		} {
			if status, _, body := send(
				http.MethodGet,
				target,
				"",
				"",
				caller.cookie,
				caller.bearer,
			); status != http.StatusOK {
				t.Fatalf("%s GET %s status=%d body=%s", caller.name, target, status, body)
			}
		}
		if status, _, body := send(
			http.MethodPost,
			"/api/ai/test",
			"",
			`{}`,
			caller.cookie,
			caller.bearer,
		); status != http.StatusOK {
			t.Fatalf("%s POST /api/ai/test status=%d body=%s", caller.name, status, body)
		}
	}
	if status, _, body := send(
		http.MethodPost,
		"/api/projects",
		"",
		`{"name":"Unscoped Created","slug":"unscoped-created"}`,
		nil,
		adminAllTok,
	); status != http.StatusOK {
		t.Fatalf("all_accessible admin POST /api/projects status=%d body=%s", status, body)
	}
	if status, _, body := send(
		http.MethodPost,
		"/api/users",
		"",
		`{"username":"created-by-all-tok","password":"password-123","role":"user"}`,
		nil,
		adminAllTok,
	); status != http.StatusCreated {
		t.Fatalf("all_accessible admin POST /api/users status=%d body=%s", status, body)
	}
}

type unknownScopeAccountBehavior struct {
	account.Behavior
}

func (b unknownScopeAccountBehavior) AuthenticateScopedUserToken(
	ctx context.Context,
	token string,
) (account.AuthenticatedToken, error) {
	authTok, err := b.Behavior.AuthenticateScopedUserToken(ctx, token)
	if err != nil {
		return authTok, err
	}
	authTok.Subject.TokenScope = "unknown_future_scope"
	return authTok, nil
}

func TestProjectRBACUnknownTokenScopeFailsClosed(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	defaultProj, err := store.CreateProject(ctx, "Default", "default")
	if err != nil {
		t.Fatal(err)
	}
	adminUser, err := store.CreateUser(ctx, "unknown-scope-admin", "password-123", meta.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := store.CreateUserAPIToken(ctx, adminUser.ID, "unknown-scope-tok")
	if err != nil {
		t.Fatal(err)
	}

	alerts := alertpkg.NewService(alertpkg.Config{Store: store, GroupWait: time.Millisecond, RepeatInterval: time.Hour})
	t.Cleanup(alerts.Close)
	baseAccount := account.New(store, account.NewMetadataSessions(store), account.Options{
		LoginFailureDelay: noLoginFailureDelay,
	})
	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          store,
		Management:      management.New(store),
		Alerts:          alerts,
		Account:         unknownScopeAccountBehavior{Behavior: baseAccount},
		MetricsEndpoint: MetricsEndpointConfig{Enabled: true},
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	for _, target := range []string{
		"/api/users",
		"/metrics",
		"/api/channels",
		"/api/projects/" + strconv.Itoa(defaultProj.ID),
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-LO-Project", defaultProj.Slug)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", target, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var decoded struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &decoded)
		if resp.StatusCode != http.StatusForbidden || decoded.Code != "project_forbidden" {
			t.Fatalf(
				"unknown token scope GET %s status=%d code=%q want=403 project_forbidden body=%s",
				target, resp.StatusCode, decoded.Code, string(raw),
			)
		}
	}
}
