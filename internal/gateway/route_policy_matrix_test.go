package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/eimsound/lazy-observe/internal/blob"
	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
	"github.com/gofiber/fiber/v3"
)

func TestAllRegisteredRoutesHaveExplicitDeclarativePolicy(t *testing.T) {
	modes := []struct {
		name            string
		metricsEndpoint MetricsEndpointConfig
		wantMetricsAuth *authMode
		wantMetricsRole routeRole
	}{
		{
			name:            "metrics-disabled",
			metricsEndpoint: MetricsEndpointConfig{},
		},
		{
			name:            "metrics-admin-default",
			metricsEndpoint: MetricsEndpointConfig{Enabled: true},
			wantMetricsAuth: ptrAuthMode(authUser),
			wantMetricsRole: roleAdmin,
		},
		{
			name: "metrics-bearer-token",
			metricsEndpoint: MetricsEndpointConfig{
				Enabled:     true,
				BearerToken: "declarative-scrape-token",
			},
			wantMetricsAuth: ptrAuthMode(authMetricsScrapeToken),
		},
		{
			name: "metrics-allow-unauthenticated",
			metricsEndpoint: MetricsEndpointConfig{
				Enabled:              true,
				AllowUnauthenticated: true,
			},
			wantMetricsAuth: ptrAuthMode(authPublic),
		},
	}

	ui := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>SPA</html>")}}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			gw := newMetadataTestGateway(store, Config{
				Store:           store,
				Tokens:          store,
				Management:      management.New(store),
				WebUI:           ui,
				MetricsEndpoint: tc.metricsEndpoint,
			})
			t.Cleanup(func() { _ = gw.Shutdown() })

			fiberRoutes := gw.App().GetRoutes(true)
			if len(fiberRoutes) == 0 {
				t.Fatal("expected registered Fiber routes")
			}

			seen := make(map[string]bool)
			for _, r := range fiberRoutes {
				if r.Method == "USE" {
					continue
				}
				key := r.Method + " " + r.Path
				allKey := routeMethodAll + " " + r.Path
				_, exactOK := gw.registeredIndex[key]
				_, allOK := gw.registeredIndex[allKey]
				if !exactOK && !allOK {
					t.Errorf("Fiber route %s %s is missing from declarative registeredIndex", r.Method, r.Path)
				}
				seen[key] = true
				seen[allKey] = true
			}

			for _, reg := range gw.registeredRoutes {
				key := reg.method + " " + reg.path
				if !seen[key] {
					t.Errorf("declarative route %s was not registered on Fiber app", key)
				}
				if reg.path == "/api/projects/:id" || strings.HasPrefix(reg.path, "/api/projects/:id/") {
					if !reg.policy.projectIDParam {
						t.Errorf("route %s %s must declare projectIDParam: true", reg.method, reg.path)
					}
				}
			}

			policy, ok := gw.registeredIndex[fiber.MethodGet+" /metrics"]
			if tc.wantMetricsAuth == nil {
				if ok {
					t.Fatalf("GET /metrics should not be registered when disabled, got %+v", policy)
				}
			} else if !ok || policy.auth != *tc.wantMetricsAuth || policy.role != tc.wantMetricsRole {
				t.Fatalf(
					"GET /metrics policy=%+v ok=%v want auth=%v role=%v",
					policy,
					ok,
					*tc.wantMetricsAuth,
					tc.wantMetricsRole,
				)
			}
		})
	}
}

func ptrAuthMode(m authMode) *authMode { return &m }

func TestRoutePolicyValidationPanicsOnInvalidCombinations(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		policy routePolicy
	}{
		{"agent with role", fiber.MethodPost, "/bad/:id", routePolicy{auth: authAgentToken, role: roleAdmin}},
		{"agent with csrf", fiber.MethodPost, "/bad/:id", routePolicy{auth: authAgentToken, csrf: true}},
		{
			"agent with projectScope",
			fiber.MethodPost,
			"/bad/:id",
			routePolicy{auth: authAgentToken, projectScope: true},
		},
		{
			"agent with projectIDParam",
			fiber.MethodPost,
			"/bad/:id",
			routePolicy{auth: authAgentToken, projectIDParam: true},
		},
		{
			"agent with allowWhenMustChange",
			fiber.MethodPost,
			"/bad/:id",
			routePolicy{auth: authAgentToken, allowWhenMustChange: true},
		},
		{
			"agent with browserIngestCORS",
			fiber.MethodPost,
			"/bad/:id",
			routePolicy{auth: authAgentToken, browserIngestCORS: true},
		},
		{
			"agent with hasIngestSignal",
			fiber.MethodPost,
			"/bad/:id",
			routePolicy{auth: authAgentToken, hasIngestSignal: true},
		},
		{
			name:   "role on public route",
			method: fiber.MethodGet,
			path:   "/bad",
			policy: routePolicy{auth: authPublic, role: roleAdmin},
		},
		{
			name:   "csrf on project token route",
			method: fiber.MethodPost,
			path:   "/bad",
			policy: routePolicy{auth: authProjectToken, csrf: true},
		},
		{
			name:   "mutating session-only route without csrf",
			method: fiber.MethodPost,
			path:   "/bad",
			policy: routePolicy{auth: authSessionOnly, csrf: false},
		},
		{
			name:   "allowWhenMustChange on public route",
			method: fiber.MethodGet,
			path:   "/bad",
			policy: routePolicy{auth: authPublic, allowWhenMustChange: true},
		},
		{
			name:   "projectScope on project token route",
			method: fiber.MethodPost,
			path:   "/bad",
			policy: routePolicy{auth: authProjectToken, projectScope: true},
		},
		{
			name:   "browserIngestCORS on user route",
			method: fiber.MethodPost,
			path:   "/bad",
			policy: routePolicy{auth: authUser, browserIngestCORS: true},
		},
		{
			name:   "project token route missing ingestSignal",
			method: fiber.MethodPost,
			path:   "/bad",
			policy: routePolicy{auth: authProjectToken},
		},
		{
			name:   "metrics scrape token route with role",
			method: fiber.MethodGet,
			path:   "/bad",
			policy: routePolicy{auth: authMetricsScrapeToken, role: roleAdmin},
		},
		{
			name:   "metrics scrape token route with projectScope",
			method: fiber.MethodGet,
			path:   "/bad",
			policy: routePolicy{auth: authMetricsScrapeToken, projectScope: true},
		},
		{
			name:   "both projectScope and projectIDParam",
			method: fiber.MethodGet,
			path:   "/api/projects/:id",
			policy: routePolicy{auth: authUser, projectScope: true, projectIDParam: true},
		},
		{
			name:   "projectIDParam without user auth",
			method: fiber.MethodPost,
			path:   "/api/projects/:id",
			policy: routePolicy{
				auth:            authProjectToken,
				projectIDParam:  true,
				ingestSignal:    selfmetrics.SignalMetrics,
				hasIngestSignal: true,
			},
		},
		{
			name:   "projectIDParam without :id parameter",
			method: fiber.MethodGet,
			path:   "/api/other",
			policy: routePolicy{auth: authUser, projectIDParam: true},
		},
		{
			name:   "/api/projects/:id without projectIDParam",
			method: fiber.MethodGet,
			path:   "/api/projects/:id",
			policy: routePolicy{auth: authUser},
		},
		{
			name:   "/api/projects/:id/* without projectIDParam",
			method: fiber.MethodGet,
			path:   "/api/projects/:id/members",
			policy: routePolicy{auth: authUser, role: roleAdmin},
		},
		{
			name:   "roleMember without project scope",
			method: fiber.MethodPost,
			path:   "/api/no-project",
			policy: routePolicy{auth: authUser, role: roleMember},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for invalid policy %+v", tc.policy)
				}
			}()
			validateRoutePolicy(tc.method, tc.path, tc.policy)
		})
	}
}

func samplePathForRoute(pattern string, projectID, missingProjectID, userID int) string {
	idValue := "999999"
	if strings.Contains(pattern, "/api/projects/:id") {
		if missingProjectID > 0 {
			idValue = strconv.Itoa(missingProjectID)
		} else {
			idValue = strconv.Itoa(projectID)
		}
	}
	replacer := strings.NewReplacer(
		":id", idValue,
		":userID", strconv.Itoa(userID),
		":tokenID", "999999",
		":release", "v1.0.0",
		":session_id", "session-1",
		":seq", "0",
		":name", "service",
		":svc", "api",
		":traceID", "0123456789abcdef",
		":event_id", "evt-1",
	)
	return replacer.Replace(pattern)
}

func TestFullRoutePermissionMatrix(t *testing.T) {
	t.Run("metrics-disabled", func(t *testing.T) {
		runFullRoutePermissionMatrix(t, MetricsEndpointConfig{}, "")
	})
	t.Run("default-with-admin-metrics", func(t *testing.T) {
		runFullRoutePermissionMatrix(t, MetricsEndpointConfig{Enabled: true}, "")
	})
	t.Run("metrics-bearer-token", func(t *testing.T) {
		const scrapeToken = "matrix-scrape-secret"
		runFullRoutePermissionMatrix(t, MetricsEndpointConfig{
			Enabled:     true,
			BearerToken: scrapeToken,
		}, scrapeToken)
	})
	t.Run("metrics-allow-unauthenticated", func(t *testing.T) {
		runFullRoutePermissionMatrix(t, MetricsEndpointConfig{
			Enabled:              true,
			AllowUnauthenticated: true,
		}, "")
	})
}

func runFullRoutePermissionMatrix(t *testing.T, metricsCfg MetricsEndpointConfig, scrapeToken string) {
	store := testStore(t)
	ctx := t.Context()

	// Bootstrap must run on an empty store so it creates the "default" project
	// and the generated bootstrap admin flagged with must_change_password=true.
	bootstrapPassword := bootstrapGeneratedAdmin(t, store)
	flaggedID := mustUserID(t, store, meta.BootstrapAdminUsername)
	_, flaggedToken, err := store.CreateUserAPIToken(ctx, flaggedID, "matrix-flagged-tok")
	if err != nil {
		t.Fatal(err)
	}

	project, err := store.ProjectBySlug(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	disposableProject, err := store.CreateProject(ctx, "Matrix Disposable Token", "matrix-disposable-token")
	if err != nil {
		t.Fatal(err)
	}
	disposableSessionProject, err := store.CreateProject(ctx, "Matrix Disposable Session", "matrix-disposable-session")
	if err != nil {
		t.Fatal(err)
	}
	disposableScopedAdminProject, err := store.CreateProject(
		ctx,
		"Matrix Disposable Scoped Admin",
		"matrix-disposable-scoped-admin",
	)
	if err != nil {
		t.Fatal(err)
	}
	isolatedProject, err := store.CreateProject(ctx, "Matrix Isolated", "matrix-isolated")
	if err != nil {
		t.Fatal(err)
	}
	projectToken, err := store.CreateProjectAPIToken(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, uploadToken, err := store.CreateSourceMapUploadToken(ctx, project.ID, "matrix-ci")
	if err != nil {
		t.Fatal(err)
	}

	_, agentToken, err := store.CreateAIAgentToken(ctx, "matrix-agent", "admin")
	if err != nil {
		t.Fatal(err)
	}
	viewerCookie := projectSessionCookie(t, store, project.ID, "matrix-viewer", "password-123", meta.ProjectRoleViewer)
	memberCookie := projectSessionCookie(t, store, project.ID, "matrix-member", "password-123", meta.ProjectRoleMember)
	unassignedCookie := sessionCookie(t, store, "matrix-unassigned", "password-123", meta.RoleUser)
	adminCookie := sessionCookie(t, store, "matrix-admin", "password-123", meta.RoleAdmin)

	viewerID := mustUserID(t, store, "matrix-viewer")
	memberID := mustUserID(t, store, "matrix-member")
	unassignedID := mustUserID(t, store, "matrix-unassigned")
	adminID := mustUserID(t, store, "matrix-admin")

	if _, err := store.UpsertProjectMember(ctx, disposableProject.ID, viewerID, meta.ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, disposableProject.ID, memberID, meta.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(
		ctx,
		disposableSessionProject.ID,
		viewerID,
		meta.ProjectRoleViewer,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(
		ctx,
		disposableSessionProject.ID,
		memberID,
		meta.ProjectRoleMember,
	); err != nil {
		t.Fatal(err)
	}

	_, viewerToken, err := store.CreateUserAPIToken(ctx, viewerID, "matrix-viewer-tok")
	if err != nil {
		t.Fatal(err)
	}
	_, memberToken, err := store.CreateUserAPIToken(ctx, memberID, "matrix-member-tok")
	if err != nil {
		t.Fatal(err)
	}
	_, unassignedToken, err := store.CreateUserAPIToken(ctx, unassignedID, "matrix-unassigned-tok")
	if err != nil {
		t.Fatal(err)
	}
	_, adminToken, err := store.CreateUserAPIToken(ctx, adminID, "matrix-admin-tok")
	if err != nil {
		t.Fatal(err)
	}
	_, adminScopedToken, err := store.CreateScopedUserAPIToken(
		ctx,
		adminID,
		"matrix-admin-scoped-tok",
		meta.TokenScopeSelectedProjects,
		[]int{project.ID, disposableScopedAdminProject.ID},
	)
	if err != nil {
		t.Fatal(err)
	}
	_, adminOutOfScopeToken, err := store.CreateScopedUserAPIToken(
		ctx,
		adminID,
		"matrix-admin-out-of-scope-tok",
		meta.TokenScopeSelectedProjects,
		[]int{isolatedProject.ID},
	)
	if err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ui := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<html>SPA</html>")}}
	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          store,
		Management:      management.New(store),
		Blobs:           blobs,
		WebUI:           ui,
		Metrics:         upstream.URL,
		Logs:            upstream.URL,
		Traces:          upstream.URL,
		RequireCSRF:     true,
		MetricsEndpoint: metricsCfg,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })
	app := gw.App()

	// Log in as flagged bootstrap admin to get a real session + CSRF cookie pair.
	loginReq := httptest.NewRequest(
		http.MethodPost,
		"/api/auth/login",
		strings.NewReader(`{"username":"admin","password":"`+bootstrapPassword+`"}`),
	)
	loginReq.Header.Set("Content-Type", "application/json")
	// This matrix checks authorization, not latency. Keep a bounded failure
	// deadline with room for scheduler stalls on busy runners.
	requestConfig := fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true}
	loginResp, err := app.Test(loginReq, requestConfig)
	if err != nil {
		t.Fatalf("flagged admin login: %v", err)
	}
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("flagged admin login status=%d", loginResp.StatusCode)
	}
	var flaggedCookie, flaggedCSRFCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		switch c.Name {
		case "lo_session":
			flaggedCookie = c
		case csrfCookieName:
			flaggedCSRFCookie = c
		}
	}
	_ = loginResp.Body.Close()
	if flaggedCookie == nil || flaggedCSRFCookie == nil {
		t.Fatal("flagged admin login did not set session and csrf cookies")
	}

	doReq := func(t *testing.T, method, target string, customize func(*http.Request)) (int, string, string) {
		t.Helper()
		var body io.Reader
		if isMutatingMethod(method) {
			body = bytes.NewReader([]byte(`{}`))
		}
		req := httptest.NewRequest(method, target, body)
		if isMutatingMethod(method) {
			req.Header.Set("Content-Type", "application/json")
		}
		if customize != nil {
			customize(req)
		}
		resp, err := app.Test(req, requestConfig)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, target, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var parsed struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &parsed)
		return resp.StatusCode, parsed.Code, string(raw)
	}

	withSession := func(cookie *http.Cookie, withCSRF bool, projectSlug string) func(*http.Request) {
		return func(req *http.Request) {
			req.AddCookie(cookie)
			if withCSRF {
				req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "matrix-csrf"})
				req.Header.Set(csrfHeaderName, "matrix-csrf")
			} else {
				req.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "matrix-csrf"})
			}
			if projectSlug != "" {
				req.Header.Set("X-LO-Project", projectSlug)
			}
		}
	}

	withBearer := func(token, projectSlug string) func(*http.Request) {
		return func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer "+token)
			if projectSlug != "" {
				req.Header.Set("X-LO-Project", projectSlug)
			}
		}
	}

	assertDenied := func(t *testing.T, label string, status int, code, body string, wantStatus int, wantCode string) {
		t.Helper()
		if status != wantStatus {
			t.Errorf("%s: status=%d want=%d body=%s", label, status, wantStatus, body)
			return
		}
		if wantCode != "" && code != wantCode {
			t.Errorf("%s: code=%q want=%q body=%s", label, code, wantCode, body)
		}
	}

	assertPassedPolicy := func(t *testing.T, label string, status int, code, body string) {
		t.Helper()
		if status == http.StatusUnauthorized {
			t.Errorf("%s: unexpectedly rejected with 401 body=%s", label, body)
		}
		if status == http.StatusForbidden &&
			(code == "csrf_failed" ||
				code == "password_change_required" ||
				code == "ingest_only_token" ||
				code == "upload_only_token" ||
				code == "agent_only_token" || code == "agent_token_required" ||
				code == "source_map_upload_token_required" ||
				code == "project_forbidden" ||
				strings.Contains(body, `"forbidden"`)) {
			t.Errorf("%s: unexpectedly rejected by route policy with 403 code=%q body=%s", label, code, body)
		}
		if status == http.StatusNotFound && code == "project_not_found" {
			t.Errorf("%s: unexpectedly rejected with project_not_found body=%s", label, body)
		}
	}

	for _, reg := range gw.registeredRoutes {
		method := reg.method
		if method == routeMethodAll {
			method = fiber.MethodGet
		}
		routeProjectID := project.ID
		if method == fiber.MethodDelete && reg.path == "/api/projects/:id" {
			routeProjectID = disposableProject.ID
		}
		target := samplePathForRoute(reg.path, routeProjectID, 0, unassignedID)
		policy := reg.policy
		// Skip logout for the shared flagged/admin session mutation or use a dedicated disposable session.
		t.Run(reg.method+" "+reg.path, func(t *testing.T) {
			// 1. Anonymous request
			status, code, body := doReq(t, method, target, nil)
			if policy.auth == authPublic {
				agentStatus, agentCode, _ := doReq(t, method, target, withBearer(agentToken, ""))
				if agentStatus != status || agentCode != code {
					t.Errorf(
						"public route with agent token: got %d %q, anonymous %d %q",
						agentStatus,
						agentCode,
						status,
						code,
					)
				}
				if reg.path != "/api/auth/login" {
					assertPassedPolicy(t, "anonymous", status, code, body)
				}
				return
			}
			assertDenied(t, "anonymous", status, code, body, http.StatusUnauthorized, "")

			status, code, body = doReq(t, method, target, withBearer(agentToken, "default"))
			switch policy.auth {
			case authAgentToken:
				assertPassedPolicy(t, "agent token", status, code, body)
				for _, token := range []string{projectToken, uploadToken, adminToken, viewerToken, adminScopedToken} {
					status, code, body = doReq(t, method, target, withBearer(token, "default"))
					assertDenied(t, "non-agent token", status, code, body, http.StatusForbidden, "agent_token_required")
				}
				status, code, body = doReq(t, method, target, withSession(adminCookie, true, "default"))
				assertDenied(t, "admin cookie", status, code, body, http.StatusUnauthorized, "")
				return
			case authSessionOnly,
				authMetricsScrapeToken,
				authProjectToken,
				authUploadToken,
				authUser,
				authUserTokenOnly:
				assertDenied(t, "agent token", status, code, body, http.StatusForbidden, "agent_only_token")
			default:
				t.Fatalf("unhandled authMode %v", policy.auth)
			}

			// 2. Project API token (lo_...)
			status, code, body = doReq(t, method, target, withBearer(projectToken, "default"))
			switch policy.auth {
			case authProjectToken:
				assertPassedPolicy(t, "project token", status, code, body)
			case authUploadToken:
				assertDenied(
					t,
					"project token",
					status,
					code,
					body,
					http.StatusForbidden,
					"source_map_upload_token_required",
				)
			case authMetricsScrapeToken:
				assertDenied(t, "project token", status, code, body, http.StatusUnauthorized, "")
			case authSessionOnly:
				assertDenied(t, "project token", status, code, body, http.StatusUnauthorized, "")
			case authUser, authUserTokenOnly:
				assertDenied(t, "project token", status, code, body, http.StatusForbidden, "ingest_only_token")
			default:
				t.Fatalf("unhandled authMode %v", policy.auth)
			}

			// 3. Source Map upload token (los_...)
			status, code, body = doReq(t, method, target, withBearer(uploadToken, "default"))
			switch policy.auth {
			case authUploadToken:
				assertPassedPolicy(t, "upload token", status, code, body)
			case authMetricsScrapeToken:
				assertDenied(t, "upload token", status, code, body, http.StatusUnauthorized, "")
			case authSessionOnly:
				assertDenied(t, "upload token", status, code, body, http.StatusUnauthorized, "")
			case authProjectToken, authUser, authUserTokenOnly:
				assertDenied(t, "upload token", status, code, body, http.StatusForbidden, "upload_only_token")
			default:
				t.Fatalf("unhandled authMode %v", policy.auth)
			}

			// 4. User API token (lou_...) across viewer / member / unassigned / admin / scoped admin
			userTokens := []struct {
				label  string
				role   string
				token  string
				scoped bool
			}{
				{"viewer", meta.ProjectRoleViewer, viewerToken, false},
				{"member", meta.ProjectRoleMember, memberToken, false},
				{"unassigned", "", unassignedToken, false},
				{"admin", meta.RoleAdmin, adminToken, false},
				{"admin-selected-projects", meta.RoleAdmin, adminScopedToken, true},
			}
			for _, ut := range userTokens {
				tokenTarget := target
				if ut.scoped && method == fiber.MethodDelete && reg.path == "/api/projects/:id" {
					tokenTarget = samplePathForRoute(reg.path, disposableScopedAdminProject.ID, 0, unassignedID)
				}
				status, code, body = doReq(t, method, tokenTarget, withBearer(ut.token, "default"))
				switch policy.auth {
				case authProjectToken:
					assertDenied(t, "user token "+ut.label, status, code, body, http.StatusUnauthorized, "")
				case authUploadToken:
					assertDenied(
						t,
						"user token "+ut.label,
						status,
						code,
						body,
						http.StatusForbidden,
						"source_map_upload_token_required",
					)
				case authMetricsScrapeToken:
					assertDenied(t, "user token "+ut.label, status, code, body, http.StatusUnauthorized, "")
				case authSessionOnly:
					assertDenied(t, "user token "+ut.label, status, code, body, http.StatusUnauthorized, "")
				case authUser, authUserTokenOnly:
					switch {
					case policy.role == roleAdmin && ut.role != meta.RoleAdmin:
						assertDenied(t, "user token "+ut.label, status, code, body, http.StatusForbidden, "")
					case ut.scoped && policy.role == roleAdmin && !policy.projectScope && !policy.projectIDParam:
						assertDenied(
							t,
							"user token "+ut.label,
							status,
							code,
							body,
							http.StatusForbidden,
							"project_forbidden",
						)
					case ut.label == "unassigned" && (policy.projectScope || policy.projectIDParam):
						assertDenied(
							t,
							"user token "+ut.label,
							status,
							code,
							body,
							http.StatusForbidden,
							"project_forbidden",
						)
					case !roleSatisfies(ut.role, policy.role):
						assertDenied(t, "user token "+ut.label, status, code, body, http.StatusForbidden, "")
					default:
						assertPassedPolicy(t, "user token "+ut.label, status, code, body)
					}
				default:
					t.Fatalf("unhandled authMode %v", policy.auth)
				}
			}

			// 5. Session cookie across viewer / member / unassigned / admin (with & without CSRF)
			// For /api/auth/logout, mint a fresh disposable session so shared cookies stay valid.
			freshSession := func(label string) *http.Cookie {
				if reg.path == "/api/auth/logout" {
					uID := map[string]int{
						"viewer":     viewerID,
						"member":     memberID,
						"unassigned": unassignedID,
						"admin":      adminID,
					}[label]
					tok := metadataSession(t, store, uID, gw.now(), gw.now().Add(sessionTTL))
					return &http.Cookie{Name: "lo_session", Value: tok}
				}
				return map[string]*http.Cookie{
					"viewer":     viewerCookie,
					"member":     memberCookie,
					"unassigned": unassignedCookie,
					"admin":      adminCookie,
				}[label]
			}

			if policy.auth == authUserTokenOnly || policy.auth == authMetricsScrapeToken {
				status, code, body = doReq(t, method, target, withSession(adminCookie, true, "default"))
				assertDenied(t, "session on non-session route", status, code, body, http.StatusUnauthorized, "")
			}

			if policy.auth == authMetricsScrapeToken && scrapeToken != "" {
				status, _, body = doReq(t, method, target, withBearer(scrapeToken, ""))
				if status != http.StatusOK {
					t.Errorf("valid scrape bearer token: status=%d want=200 body=%s", status, body)
				}
			}

			if policy.auth.supportsSessionCookie() {
				sessionTarget := target
				if method == fiber.MethodDelete && reg.path == "/api/projects/:id" {
					sessionTarget = samplePathForRoute(reg.path, disposableSessionProject.ID, 0, unassignedID)
				}
				if policy.csrf && isMutatingMethod(method) {
					status, code, body = doReq(
						t,
						method,
						sessionTarget,
						withSession(freshSession("admin"), false, "default"),
					)
					assertDenied(t, "missing CSRF", status, code, body, http.StatusForbidden, "csrf_failed")
				}
				for _, sess := range []struct {
					label string
					role  string
				}{
					{"viewer", meta.ProjectRoleViewer},
					{"member", meta.ProjectRoleMember},
					{"unassigned", ""},
					{"admin", meta.RoleAdmin},
				} {
					status, code, body = doReq(
						t,
						method,
						sessionTarget,
						withSession(freshSession(sess.label), true, "default"),
					)
					switch {
					case policy.role == roleAdmin && sess.role != meta.RoleAdmin:
						assertDenied(t, "session "+sess.label, status, code, body, http.StatusForbidden, "")
					case sess.label == "unassigned" && (policy.projectScope || policy.projectIDParam):
						assertDenied(
							t,
							"session "+sess.label,
							status,
							code,
							body,
							http.StatusForbidden,
							"project_forbidden",
						)
					case !roleSatisfies(sess.role, policy.role):
						assertDenied(t, "session "+sess.label, status, code, body, http.StatusForbidden, "")
					default:
						assertPassedPolicy(t, "session "+sess.label, status, code, body)
					}
				}
			}

			// 6. must_change_password gate
			if policy.auth.isUserBearing() {
				if policy.auth.supportsSessionCookie() {
					cookie := flaggedCookie
					if reg.path == "/api/auth/logout" {
						tok := metadataSession(t, store, flaggedID, gw.now(), gw.now().Add(sessionTTL))
						cookie = &http.Cookie{Name: "lo_session", Value: tok}
					}
					status, code, body = doReq(t, method, target, func(req *http.Request) {
						req.AddCookie(cookie)
						req.AddCookie(flaggedCSRFCookie)
						req.Header.Set(csrfHeaderName, flaggedCSRFCookie.Value)
						req.Header.Set("X-LO-Project", "default")
					})
					if policy.allowWhenMustChange {
						assertPassedPolicy(t, "must_change session allowed", status, code, body)
					} else {
						assertDenied(
							t,
							"must_change session blocked",
							status,
							code,
							body,
							http.StatusForbidden,
							"password_change_required",
						)
					}
				}
				if policy.auth == authUser || policy.auth == authUserTokenOnly {
					status, code, body = doReq(t, method, target, withBearer(flaggedToken, "default"))
					if policy.allowWhenMustChange {
						assertPassedPolicy(t, "must_change token allowed", status, code, body)
					} else {
						assertDenied(
							t,
							"must_change token blocked",
							status,
							code,
							body,
							http.StatusForbidden,
							"password_change_required",
						)
					}
				}
			}

			// 7. Project context fail-closed boundary (unknown project -> 404, out-of-scope admin token -> 403)
			if policy.projectScope {
				status, code, body = doReq(
					t,
					method,
					target,
					withBearer(adminToken, "does-not-exist-"+strconv.Itoa(project.ID)),
				)
				assertDenied(t, "unknown project", status, code, body, http.StatusNotFound, "project_not_found")
				status, code, body = doReq(t, method, target, withBearer(adminOutOfScopeToken, "default"))
				assertDenied(
					t,
					"out-of-scope admin token",
					status,
					code,
					body,
					http.StatusForbidden,
					"project_forbidden",
				)
			}
			if policy.projectIDParam {
				missingTarget := samplePathForRoute(reg.path, routeProjectID, 99999999, unassignedID)
				status, code, body = doReq(t, method, missingTarget, withBearer(adminToken, ""))
				assertDenied(t, "unknown project by id", status, code, body, http.StatusNotFound, "project_not_found")
				outOfScopeTarget := samplePathForRoute(reg.path, project.ID, 0, unassignedID)
				status, code, body = doReq(t, method, outOfScopeTarget, withBearer(adminOutOfScopeToken, ""))
				assertDenied(
					t,
					"out-of-scope admin token by id",
					status,
					code,
					body,
					http.StatusForbidden,
					"project_forbidden",
				)
			}
		})
	}

	t.Run("GET /metrics browser navigation", func(t *testing.T) {
		status, _, body := doReq(t, http.MethodGet, "/metrics", func(req *http.Request) {
			req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
			req.Header.Set("Sec-Fetch-Dest", "document")
			req.Header.Set("Sec-Fetch-Mode", "navigate")
		})
		if status != http.StatusOK || body != "<html>SPA</html>" {
			t.Fatalf(
				"browser navigation GET /metrics: status=%d want=200 body=%q want=%q",
				status,
				body,
				"<html>SPA</html>",
			)
		}
	})
}
