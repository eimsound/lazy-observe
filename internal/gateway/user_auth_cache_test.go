package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
	"github.com/eimsound/lazy-observe/internal/state"
	"github.com/gofiber/fiber/v3"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/redis/go-redis/v9"
)

// authCacheTestRequestTimeout gives Argon2id password-hashing requests enough
// headroom under -race and high machine load instead of Fiber's 1s default.
const authCacheTestRequestTimeout = 10 * time.Second

type authCacheTestCluster struct {
	t        *testing.T
	ha       bool
	store    *meta.Store
	now      *atomic.Int64
	sessions account.Sessions
	gwA      *Gateway
	gwB      *Gateway
	mr       *miniredis.Miniredis
}

func newAuthCacheTestCluster(t *testing.T, ha bool) *authCacheTestCluster {
	t.Helper()
	store := testStore(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	t.Cleanup(upstream.Close)

	nowUnix := &atomic.Int64{}
	nowUnix.Store(time.Now().UTC().UnixNano())
	clock := func() time.Time { return time.Unix(0, nowUnix.Load()).UTC() }

	if !ha {
		sessions := account.NewMetadataSessions(store)
		acct := account.New(store, sessions, account.Options{
			Now:               clock,
			LoginFailureDelay: noLoginFailureDelay,
		})
		gw := newMetadataTestGateway(store, Config{
			Store:      store,
			Tokens:     store,
			Account:    acct,
			Management: management.New(store).WithSessions(sessions),
			Metrics:    upstream.URL,
			Now:        clock,
		})
		t.Cleanup(func() { _ = gw.Shutdown() })
		return &authCacheTestCluster{
			t:        t,
			ha:       false,
			store:    store,
			now:      nowUnix,
			sessions: sessions,
			gwA:      gw,
			gwB:      gw,
		}
	}

	mr := miniredis.RunT(t)
	clientA := redis.NewClient(&redis.Options{
		Addr:         mr.Addr(),
		MaxRetries:   1,
		DialTimeout:  100 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
	})
	clientB := redis.NewClient(&redis.Options{
		Addr:         mr.Addr(),
		MaxRetries:   1,
		DialTimeout:  100 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = clientA.Close(); _ = clientB.Close() })

	redisA := state.NewRedis(clientA, "auth-cache-ha")
	redisB := state.NewRedis(clientB, "auth-cache-ha")
	sessionsA := account.NewStateSessions(redisA)
	sessionsB := account.NewStateSessions(redisB)

	isolatedA := &isolatedRevisionMetaStore{Store: store}
	isolatedB := &isolatedRevisionMetaStore{Store: store}

	acctA := account.New(store, sessionsA, account.Options{
		Now:               clock,
		Limits:            redisA,
		LoginGate:         redisA,
		LoginFailureDelay: noLoginFailureDelay,
	})
	acctB := account.New(store, sessionsB, account.Options{
		Now:               clock,
		Limits:            redisB,
		LoginGate:         redisB,
		LoginFailureDelay: noLoginFailureDelay,
	})

	gwA := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          isolatedA,
		UploadTokens:    isolatedA,
		AuthInvalidator: redisA,
		Account:         acctA,
		Management:      management.New(store).WithSessions(sessionsA),
		Metrics:         upstream.URL,
		Now:             clock,
	})
	t.Cleanup(func() { _ = gwA.Shutdown() })

	gwB := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          isolatedB,
		UploadTokens:    isolatedB,
		AuthInvalidator: redisB,
		Account:         acctB,
		Management:      management.New(store).WithSessions(sessionsB),
		Metrics:         upstream.URL,
		Now:             clock,
	})
	t.Cleanup(func() { _ = gwB.Shutdown() })

	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := gwA.waitAuthInvalidationReady(waitCtx); err != nil {
		t.Fatalf("gwA invalidator ready: %v", err)
	}
	if err := gwB.waitAuthInvalidationReady(waitCtx); err != nil {
		t.Fatalf("gwB invalidator ready: %v", err)
	}

	return &authCacheTestCluster{
		t:        t,
		ha:       true,
		store:    store,
		now:      nowUnix,
		sessions: sessionsA,
		gwA:      gwA,
		gwB:      gwB,
		mr:       mr,
	}
}

func (c *authCacheTestCluster) advanceClock(d time.Duration) {
	c.now.Add(int64(d))
	if c.mr != nil {
		c.mr.FastForward(d)
	}
}

func (c *authCacheTestCluster) createSession(userID int, ttl time.Duration) *http.Cookie {
	c.t.Helper()
	now := time.Unix(0, c.now.Load()).UTC()
	tok, err := c.sessions.Create(context.Background(), userID, now, now.Add(ttl))
	if err != nil {
		c.t.Fatalf("createSession: %v", err)
	}
	return &http.Cookie{Name: "lo_session", Value: tok}
}

func (c *authCacheTestCluster) do(
	gw *Gateway,
	method, path string,
	body string,
	cookie *http.Cookie,
	bearer string,
	projectSlug string,
) (int, string) {
	c.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if projectSlug != "" {
		req.Header.Set("X-LO-Project", projectSlug)
	}
	resp, err := gw.App().Test(req, fiber.TestConfig{
		Timeout:       authCacheTestRequestTimeout,
		FailOnTimeout: true,
	})
	if err != nil {
		c.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(raw)
}

func (c *authCacheTestCluster) eventuallyStatus(
	want int,
	check func() (int, string),
) {
	c.t.Helper()
	if !c.ha {
		// Single-process invalidation must take effect on the very next request.
		got, body := check()
		if got != want {
			c.t.Fatalf("same-replica immediate status=%d want=%d body=%s", got, want, body)
		}
		return
	}
	deadline := time.Now().Add(time.Second)
	var lastStatus int
	var lastBody string
	for {
		lastStatus, lastBody = check()
		if lastStatus == want {
			return
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("cross-replica status=%d want=%d after 1s (body=%s)", lastStatus, want, lastBody)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUserAuthCacheInvalidationMatrix(t *testing.T) {
	for _, topology := range []struct {
		name string
		ha   bool
	}{
		{name: "single_process_sqlite", ha: false},
		{name: "ha_cross_replica_redis", ha: true},
	} {
		t.Run(topology.name, func(t *testing.T) {
			type eventCase struct {
				name string
				run  func(t *testing.T, cl *authCacheTestCluster)
			}

			cases := []eventCase{
				{
					name: "logout_revokes_session",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-logout")
						if err != nil {
							t.Fatal(err)
						}
						u, err := cl.store.CreateUser(ctx, "u-logout", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						cookie := cl.createSession(u.ID, time.Hour)

						// Warm replica B cache.
						if status, body := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookie, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm status=%d body=%s", status, body)
						}
						// Logout on replica A.
						if status, body := cl.do(
							cl.gwA, http.MethodPost, "/api/auth/logout", "", cookie, "", "",
						); status != http.StatusNoContent {
							t.Fatalf("logout status=%d body=%s", status, body)
						}
						// Next request on replica B must reject with 401.
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookie, "", proj.Slug)
						})
					},
				},
				{
					name: "revoke_single_session_by_ref",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-revref")
						if err != nil {
							t.Fatal(err)
						}
						u, err := cl.store.CreateUser(ctx, "u-revref", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						cookieKeep := cl.createSession(u.ID, time.Hour)
						cookieRevoke := cl.createSession(u.ID, time.Hour)

						// Warm replica B with cookieRevoke.
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookieRevoke, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm status=%d", status)
						}
						// List sessions via cookieKeep to find cookieRevoke's ref ID.
						status, listBody := cl.do(cl.gwA, http.MethodGet, "/api/auth/sessions", "", cookieKeep, "", "")
						if status != http.StatusOK {
							t.Fatalf("list sessions status=%d body=%s", status, listBody)
						}
						var refs []account.SessionRef
						if err := json.Unmarshal([]byte(listBody), &refs); err != nil {
							t.Fatal(err)
						}
						var targetRef string
						for _, ref := range refs {
							if !ref.Current {
								targetRef = ref.ID
								break
							}
						}
						if targetRef == "" {
							t.Fatalf("could not find non-current session ref in %+v", refs)
						}
						// Revoke on replica A.
						if status, body := cl.do(
							cl.gwA, http.MethodDelete, "/api/auth/sessions/"+targetRef, "", cookieKeep, "", "",
						); status != http.StatusNoContent {
							t.Fatalf("revoke session status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookieRevoke, "", proj.Slug,
							)
						})
					},
				},
				{
					name: "session_absolute_expiry",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-exp")
						if err != nil {
							t.Fatal(err)
						}
						u, err := cl.store.CreateUser(ctx, "u-exp", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						// Session expires in 3s, well inside userAuthCacheTTL (15s).
						cookie := cl.createSession(u.ID, 3*time.Second)

						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookie, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm status=%d", status)
						}
						// Advance clock 4s (past session.ExpiresAt, still within 15s cache TTL).
						cl.advanceClock(4 * time.Second)
						got, body := cl.do(cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookie, "", proj.Slug)
						if got != http.StatusUnauthorized {
							t.Fatalf("expired session status=%d want=401 body=%s", got, body)
						}
					},
				},
				{
					name: "password_change_self_revokes_other_sessions",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-pwself")
						if err != nil {
							t.Fatal(err)
						}
						u, err := cl.store.CreateUser(ctx, "u-pwself", "old-password-1", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						cookieA := cl.createSession(u.ID, time.Hour)
						cookieOther := cl.createSession(u.ID, time.Hour)

						// Warm replica B with cookieOther.
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookieOther, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm status=%d", status)
						}
						// Change password via cookieA on replica A.
						if status, body := cl.do(
							cl.gwA,
							http.MethodPost,
							"/api/auth/password",
							`{"current_password":"old-password-1","new_password":"new-password-2"}`,
							cookieA,
							"",
							"",
						); status != http.StatusNoContent {
							t.Fatalf("change password status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", cookieOther, "", proj.Slug,
							)
						})
					},
				},
				{
					name: "password_change_admin_revokes_user_sessions",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-pwadm")
						if err != nil {
							t.Fatal(err)
						}
						admin, err := cl.store.CreateUser(ctx, "adm-pwadm", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						target, err := cl.store.CreateUser(ctx, "usr-pwadm", "password-123", meta.RoleUser)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := cl.store.UpsertProjectMember(
							ctx, proj.ID, target.ID, meta.ProjectRoleViewer,
						); err != nil {
							t.Fatal(err)
						}
						adminCookie := cl.createSession(admin.ID, time.Hour)
						targetCookie := cl.createSession(target.ID, time.Hour)

						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", targetCookie, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm status=%d", status)
						}
						if status, body := cl.do(
							cl.gwA,
							http.MethodPatch,
							"/api/users/"+strconv.Itoa(target.ID),
							`{"password":"reset-password-999"}`,
							adminCookie,
							"",
							"",
						); status != http.StatusOK {
							t.Fatalf("admin reset password status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", targetCookie, "", proj.Slug,
							)
						})
					},
				},
				{
					name: "user_delete_revokes_session_and_lou_token",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-delusr")
						if err != nil {
							t.Fatal(err)
						}
						admin, err := cl.store.CreateUser(ctx, "adm-delusr", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						target, err := cl.store.CreateUser(ctx, "usr-delusr", "password-123", meta.RoleUser)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := cl.store.UpsertProjectMember(
							ctx, proj.ID, target.ID, meta.ProjectRoleViewer,
						); err != nil {
							t.Fatal(err)
						}
						_, louTok, err := cl.store.CreateUserAPIToken(ctx, target.ID, "tok-delusr")
						if err != nil {
							t.Fatal(err)
						}
						adminCookie := cl.createSession(admin.ID, time.Hour)
						targetCookie := cl.createSession(target.ID, time.Hour)

						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", targetCookie, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm session status=%d", status)
						}
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, louTok, proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm lou status=%d", status)
						}
						if status, body := cl.do(
							cl.gwA, http.MethodDelete, "/api/users/"+strconv.Itoa(target.ID), "", adminCookie, "", "",
						); status != http.StatusNoContent {
							t.Fatalf("delete user status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", targetCookie, "", proj.Slug,
							)
						})
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, louTok, proj.Slug)
						})
					},
				},
				{
					name: "global_role_demotion_revokes_admin_access",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-grole")
						if err != nil {
							t.Fatal(err)
						}
						anchorAdmin, err := cl.store.CreateUser(ctx, "adm-anchor", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						target, err := cl.store.CreateUser(ctx, "adm-demote", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						_, louTok, err := cl.store.CreateUserAPIToken(ctx, target.ID, "tok-demote")
						if err != nil {
							t.Fatal(err)
						}
						anchorCookie := cl.createSession(anchorAdmin.ID, time.Hour)
						targetCookie := cl.createSession(target.ID, time.Hour)

						// Warm replica B with both session and lou_ token.
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", targetCookie, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm session status=%d", status)
						}
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, louTok, proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm lou status=%d", status)
						}
						// Demote target from admin -> user on replica A (also revokes sessions & clears implicit access).
						if status, body := cl.do(
							cl.gwA,
							http.MethodPatch,
							"/api/users/"+strconv.Itoa(target.ID),
							`{"role":"user"}`,
							anchorCookie,
							"",
							"",
						); status != http.StatusOK {
							t.Fatalf("demote user status=%d body=%s", status, body)
						}
						// Session is revoked (401), lou_ token loses implicit project access (403).
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", targetCookie, "", proj.Slug,
							)
						})
						cl.eventuallyStatus(http.StatusForbidden, func() (int, string) {
							return cl.do(cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, louTok, proj.Slug)
						})
					},
				},
				{
					name: "project_member_role_downgrade_and_removal",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-pmem")
						if err != nil {
							t.Fatal(err)
						}
						admin, err := cl.store.CreateUser(ctx, "adm-pmem", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						u, err := cl.store.CreateUser(ctx, "usr-pmem", "password-123", meta.RoleUser)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := cl.store.UpsertProjectMember(
							ctx, proj.ID, u.ID, meta.ProjectRoleMember,
						); err != nil {
							t.Fatal(err)
						}
						_, louTok, err := cl.store.CreateUserAPIToken(ctx, u.ID, "tok-pmem")
						if err != nil {
							t.Fatal(err)
						}
						adminCookie := cl.createSession(admin.ID, time.Hour)
						userCookie := cl.createSession(u.ID, time.Hour)

						// Warm replica B on a roleMember route (/api/projects/:id/alert-config returns 503 when alerts nil,
						// meaning auth+RBAC passed; use /api/projects/:id/ai-config GET/PUT or /api/projects/:id).
						// Check /api/projects/:id (any member) and /api/scrape-targets (member write = POST).
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", userCookie, "", proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm session query status=%d", status)
						}
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/projects/"+strconv.Itoa(proj.ID), "", nil, louTok, "",
						); status != http.StatusOK {
							t.Fatalf("warm lou getProject status=%d", status)
						}
						// Verify member currently passes roleMember check on GET /api/alert-rules (503 alert service nil, not 403).
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/alert-rules", "", userCookie, "", proj.Slug,
						); status == http.StatusForbidden {
							t.Fatalf("member unexpectedly got 403 before downgrade")
						}

						// Downgrade member -> viewer on replica A.
						if status, body := cl.do(
							cl.gwA,
							http.MethodPut,
							fmt.Sprintf("/api/projects/%d/members/%d", proj.ID, u.ID),
							`{"role":"viewer"}`,
							adminCookie,
							"",
							"",
						); status != http.StatusOK {
							t.Fatalf("downgrade member status=%d body=%s", status, body)
						}
						// Viewer must now receive 403 on roleMember route (/api/alert-rules).
						cl.eventuallyStatus(http.StatusForbidden, func() (int, string) {
							return cl.do(cl.gwB, http.MethodGet, "/api/alert-rules", "", userCookie, "", proj.Slug)
						})
						cl.eventuallyStatus(http.StatusForbidden, func() (int, string) {
							return cl.do(cl.gwB, http.MethodGet, "/api/alert-rules", "", nil, louTok, proj.Slug)
						})

						// Remove membership completely on replica A.
						if status, body := cl.do(
							cl.gwA,
							http.MethodDelete,
							fmt.Sprintf("/api/projects/%d/members/%d", proj.ID, u.ID),
							"",
							adminCookie,
							"",
							"",
						); status != http.StatusNoContent {
							t.Fatalf("remove member status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusForbidden, func() (int, string) {
							return cl.do(
								cl.gwB,
								http.MethodGet,
								"/api/v1/query?query=up",
								"",
								userCookie,
								"",
								proj.Slug,
							)
						})
						cl.eventuallyStatus(http.StatusForbidden, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/projects/"+strconv.Itoa(proj.ID), "", nil, louTok, "",
							)
						})
					},
				},
				{
					name: "lou_token_revoke",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "P", "p-lourev")
						if err != nil {
							t.Fatal(err)
						}
						u, err := cl.store.CreateUser(ctx, "u-lourev", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						tokInfo, louTok, err := cl.store.CreateUserAPIToken(ctx, u.ID, "tok-rev")
						if err != nil {
							t.Fatal(err)
						}
						cookie := cl.createSession(u.ID, time.Hour)

						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, louTok, proj.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm lou status=%d", status)
						}
						if status, body := cl.do(
							cl.gwA,
							http.MethodDelete,
							"/api/auth/tokens/"+strconv.Itoa(tokInfo.ID),
							"",
							cookie,
							"",
							"",
						); status != http.StatusNoContent {
							t.Fatalf("revoke lou status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusUnauthorized, func() (int, string) {
							return cl.do(cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, louTok, proj.Slug)
						})
					},
				},
				{
					name: "project_delete_and_scoped_lou_token_scope_shrink",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						projA, err := cl.store.CreateProject(ctx, "Proj A", "p-dela")
						if err != nil {
							t.Fatal(err)
						}
						projB, err := cl.store.CreateProject(ctx, "Proj B", "p-delb")
						if err != nil {
							t.Fatal(err)
						}
						admin, err := cl.store.CreateUser(ctx, "adm-delp", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						_, scopedLOU, err := cl.store.CreateScopedUserAPIToken(
							ctx, admin.ID, "scoped-tok", meta.TokenScopeSelectedProjects, []int{projA.ID},
						)
						if err != nil {
							t.Fatal(err)
						}
						adminCookie := cl.createSession(admin.ID, time.Hour)

						// Warm replica B with session (by slug and ID) and selected_projects lou_ token.
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", adminCookie, "", projA.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm session slug status=%d", status)
						}
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/projects/"+strconv.Itoa(projA.ID), "", adminCookie, "", "",
						); status != http.StatusOK {
							t.Fatalf("warm session id status=%d", status)
						}
						if status, _ := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, scopedLOU, projA.Slug,
						); status != http.StatusOK {
							t.Fatalf("warm scoped lou status=%d", status)
						}

						// Delete projA on replica A.
						if status, body := cl.do(
							cl.gwA, http.MethodDelete, "/api/projects/"+strconv.Itoa(projA.ID), "", adminCookie, "", "",
						); status != http.StatusNoContent {
							t.Fatalf("delete project status=%d body=%s", status, body)
						}
						cl.eventuallyStatus(http.StatusNotFound, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", adminCookie, "", projA.Slug,
							)
						})
						cl.eventuallyStatus(http.StatusNotFound, func() (int, string) {
							return cl.do(
								cl.gwB,
								http.MethodGet,
								"/api/projects/"+strconv.Itoa(projA.ID),
								"",
								adminCookie,
								"",
								"",
							)
						})
						cl.eventuallyStatus(http.StatusNotFound, func() (int, string) {
							return cl.do(
								cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, scopedLOU, projA.Slug,
							)
						})
						// Scoped token whose only bound project was deleted must remain fail-closed on projB (403)
						// and list 0 accessible projects (ADR 0018 / P04).
						if status, body := cl.do(
							cl.gwB, http.MethodGet, "/api/v1/query?query=up", "", nil, scopedLOU, projB.Slug,
						); status != http.StatusForbidden {
							t.Fatalf("scoped lou on unrelated projB status=%d want=403 body=%s", status, body)
						}
						status, body := cl.do(cl.gwB, http.MethodGet, "/api/projects", "", nil, scopedLOU, "")
						if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
							t.Fatalf("scoped lou after bound project deleted: status=%d body=%s want []", status, body)
						}
					},
				},
				{
					name: "project_update_name_and_immutable_slug",
					run: func(t *testing.T, cl *authCacheTestCluster) {
						ctx := context.Background()
						proj, err := cl.store.CreateProject(ctx, "Before Rename", "p-rename")
						if err != nil {
							t.Fatal(err)
						}
						admin, err := cl.store.CreateUser(ctx, "adm-rename", "password-123", meta.RoleAdmin)
						if err != nil {
							t.Fatal(err)
						}
						adminCookie := cl.createSession(admin.ID, time.Hour)

						// Warm replica B project-by-ID cache.
						status, body := cl.do(
							cl.gwB, http.MethodGet, "/api/projects/"+strconv.Itoa(proj.ID), "", adminCookie, "", "",
						)
						if status != http.StatusOK || !strings.Contains(body, "Before Rename") {
							t.Fatalf("warm getProject status=%d body=%s", status, body)
						}
						// Attempting to mutate slug must fail with 409 Conflict (slug is immutable).
						if status, body := cl.do(
							cl.gwA,
							http.MethodPatch,
							"/api/projects/"+strconv.Itoa(proj.ID),
							`{"name":"Renamed","slug":"p-other"}`,
							adminCookie,
							"",
							"",
						); status != http.StatusConflict {
							t.Fatalf("slug change status=%d want=409 body=%s", status, body)
						}
						// Rename project on replica A.
						if status, body := cl.do(
							cl.gwA,
							http.MethodPatch,
							"/api/projects/"+strconv.Itoa(proj.ID),
							`{"name":"After Rename"}`,
							adminCookie,
							"",
							"",
						); status != http.StatusOK {
							t.Fatalf("rename project status=%d body=%s", status, body)
						}
						deadline := time.Now().Add(time.Second)
						for {
							status, body = cl.do(
								cl.gwB, http.MethodGet, "/api/projects/"+strconv.Itoa(proj.ID), "", adminCookie, "", "",
							)
							if status == http.StatusOK && strings.Contains(body, "After Rename") {
								break
							}
							if !cl.ha || time.Now().After(deadline) {
								t.Fatalf("project name stale after update: status=%d body=%s", status, body)
							}
							time.Sleep(10 * time.Millisecond)
						}
					},
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					cl := newAuthCacheTestCluster(t, topology.ha)
					tc.run(t, cl)
				})
			}
		})
	}
}

func TestUserAuthCacheFailsClosedOnRedisOutageAndRecovers(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()

	proj, err := store.CreateProject(ctx, "Resilient", "resilient")
	if err != nil {
		t.Fatal(err)
	}
	u, err := store.CreateUser(ctx, "resilient-user", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, proj.ID, u.ID, meta.ProjectRoleViewer); err != nil {
		t.Fatal(err)
	}
	validInfo, validLOU, err := store.CreateUserAPIToken(ctx, u.ID, "valid-tok")
	if err != nil {
		t.Fatal(err)
	}
	revokeInfo, revokeLOU, err := store.CreateUserAPIToken(ctx, u.ID, "revoke-tok")
	if err != nil {
		t.Fatal(err)
	}
	_ = validInfo

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer upstream.Close()

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{
		Addr:         mr.Addr(),
		MaxRetries:   1,
		DialTimeout:  100 * time.Millisecond,
		ReadTimeout:  200 * time.Millisecond,
		WriteTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = rc.Close() })
	rs := state.NewRedis(rc, "fail-closed-test")

	metaCounter := &countingAccountMetadata{Metadata: store}
	sessions := account.NewStateSessions(rs)
	acct := account.New(metaCounter, sessions, account.Options{LoginFailureDelay: noLoginFailureDelay})
	isolated := &isolatedRevisionMetaStore{Store: store}
	reg := selfmetrics.New(selfmetrics.Config{})

	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          isolated,
		AuthInvalidator: rs,
		Account:         acct,
		Metrics:         upstream.URL,
		SelfMetrics:     reg,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })

	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := gw.waitAuthInvalidationReady(waitCtx); err != nil {
		t.Fatalf("waitAuthInvalidationReady: %v", err)
	}

	callWith := func(tok string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/query?query=up", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-LO-Project", proj.Slug)
		resp, err := gw.App().Test(req, fiber.TestConfig{
			Timeout:       authCacheTestRequestTimeout,
			FailOnTimeout: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// 1. Warm cache for both lou_ tokens while Redis is healthy.
	if status := callWith(validLOU); status != http.StatusOK {
		t.Fatalf("warm validLOU status=%d", status)
	}
	if status := callWith(revokeLOU); status != http.StatusOK {
		t.Fatalf("warm revokeLOU status=%d", status)
	}
	metaCounter.reset()
	if status := callWith(validLOU); status != http.StatusOK {
		t.Fatalf("cached validLOU status=%d", status)
	}
	if metaCounter.scopedTokenCalls.Load() != 0 || metaCounter.projectBySlugCalls.Load() != 0 {
		t.Fatalf(
			"expected cache hit while Redis healthy, got tokenCalls=%d slugCalls=%d",
			metaCounter.scopedTokenCalls.Load(),
			metaCounter.projectBySlugCalls.Load(),
		)
	}

	// 2. Kill Redis: subscription must drop, cache must flip unhealthy and fail closed.
	mr.Close()
	deadline := time.Now().Add(2 * time.Second)
	for gw.userAuth.healthy.Load() {
		if time.Now().After(deadline) {
			t.Fatal("userAuthCache stayed healthy after Redis disconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Revoke revokeLOU directly in metadata store (no Redis pub/sub possible!).
	if err := store.RevokeUserAPITokenByID(ctx, u.ID, revokeInfo.ID); err != nil {
		t.Fatal(err)
	}

	// P01: valid lou_ token MUST still succeed via authoritative DB even while Redis is down.
	metaCounter.reset()
	if status := callWith(validLOU); status != http.StatusOK {
		t.Fatalf("validLOU during Redis outage status=%d want=200", status)
	}
	if metaCounter.scopedTokenCalls.Load() != 1 || metaCounter.projectBySlugCalls.Load() != 1 {
		t.Fatalf(
			"expected authoritative bypass during Redis outage, got tokenCalls=%d slugCalls=%d",
			metaCounter.scopedTokenCalls.Load(),
			metaCounter.projectBySlugCalls.Load(),
		)
	}
	// Fail-closed on staleness: revoked lou_ token MUST be rejected immediately during Redis outage.
	if status := callWith(revokeLOU); status != http.StatusUnauthorized {
		t.Fatalf("revoked lou_ token during Redis outage status=%d want=401", status)
	}

	// 3. Restart Redis: cache must recover to healthy and resume serving hits.
	if err := mr.Restart(); err != nil {
		t.Fatalf("miniredis Restart: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for !gw.userAuth.healthy.Load() {
		if time.Now().After(deadline) {
			t.Fatal("userAuthCache did not recover healthy after Redis restart")
		}
		time.Sleep(15 * time.Millisecond)
	}
	// First request after recovery warms cache; second request must hit cache (0 DB lookups).
	if status := callWith(validLOU); status != http.StatusOK {
		t.Fatalf("post-recovery warm status=%d", status)
	}
	metaCounter.reset()
	if status := callWith(validLOU); status != http.StatusOK {
		t.Fatalf("post-recovery hit status=%d", status)
	}
	if metaCounter.scopedTokenCalls.Load() != 0 || metaCounter.projectBySlugCalls.Load() != 0 {
		t.Fatalf(
			"expected cache hit after Redis recovery, got tokenCalls=%d slugCalls=%d",
			metaCounter.scopedTokenCalls.Load(),
			metaCounter.projectBySlugCalls.Load(),
		)
	}

	// Verify low-cardinality auth cache self-metrics were exported cleanly.
	var promBuf bytes.Buffer
	if err := reg.WritePrometheus(&promBuf); err != nil {
		t.Fatalf("WritePrometheus: %v", err)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(promBuf.String()))
	if err != nil {
		t.Fatalf("parse prometheus output: %v", err)
	}
	invMetric := families["lazy_observe_auth_cache_invalidations_total"]
	if invMetric == nil || invMetric.GetMetric()[0].GetCounter().GetValue() < 1 {
		t.Fatalf("expected auth cache invalidation counter >= 1, got %v", invMetric)
	}
	lookups := map[string]float64{}
	for _, m := range families["lazy_observe_auth_cache_lookups_total"].GetMetric() {
		var cacheLbl, outLbl string
		for _, lp := range m.GetLabel() {
			switch lp.GetName() {
			case "cache":
				cacheLbl = lp.GetValue()
			case "outcome":
				outLbl = lp.GetValue()
			}
		}
		lookups[cacheLbl+"/"+outLbl] = m.GetCounter().GetValue()
	}
	for _, wantKey := range []string{
		"user_token/hit",
		"user_token/miss",
		"user_token/bypass",
		"project_access/hit",
		"project_access/miss",
		"project_access/bypass",
	} {
		if lookups[wantKey] < 1 {
			t.Fatalf("expected metric %s >= 1, got %v", wantKey, lookups)
		}
	}
}

func TestUserAuthCacheBoundedCapacityNoNegativeCachingTTLAndConcurrency(t *testing.T) {
	nowVal := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowVal
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		nowVal = nowVal.Add(d)
		clockMu.Unlock()
	}

	var rev atomic.Uint64
	cache := newUserAuthCache(userAuthCacheConfig{
		revisionFn:       rev.Load,
		now:              clock,
		ttl:              10 * time.Second,
		maxSessions:      4,
		maxTokens:        4,
		maxProjectAccess: 4,
	})

	// 1. Bounded capacity: inserting 10 valid tokens caps size at maxTokens=4.
	var lookupCount atomic.Int64
	lookupTok := func(_ context.Context, tok string) (account.AuthenticatedToken, error) {
		lookupCount.Add(1)
		if !strings.HasPrefix(tok, "lou_valid_") {
			return account.AuthenticatedToken{}, &account.Error{Code: account.CodeInvalidCredentials}
		}
		return account.AuthenticatedToken{
			User: account.User{ID: 1, Username: tok, Role: meta.RoleUser},
			Subject: account.AccessSubject{
				UserID:     1,
				GlobalRole: meta.RoleUser,
				TokenScope: meta.TokenScopeAllAccessible,
			},
		}, nil
	}
	for i := range 10 {
		if _, _, err := cache.AuthenticateScopedUserToken(
			context.Background(), fmt.Sprintf("lou_valid_%d", i), lookupTok,
		); err != nil {
			t.Fatalf("insert token %d: %v", i, err)
		}
	}
	cache.mu.RLock()
	tokenCount := cache.userTokens.len()
	cache.mu.RUnlock()
	if tokenCount != 4 {
		t.Fatalf("cached user token count=%d want 4 (bounded)", tokenCount)
	}

	// 2. Negative results must NOT be cached or evict valid entries.
	lookupCount.Store(0)
	for i := range 50 {
		if _, _, err := cache.AuthenticateScopedUserToken(
			context.Background(), fmt.Sprintf("lou_unknown_%d", i), lookupTok,
		); err == nil {
			t.Fatalf("unknown token %d unexpectedly succeeded", i)
		}
	}
	if lookupCount.Load() != 50 {
		t.Fatalf("negative lookups=%d want 50 (never cached)", lookupCount.Load())
	}
	// A previously cached live token (lou_valid_9) must still be a cache hit!
	lookupCount.Store(0)
	if _, _, err := cache.AuthenticateScopedUserToken(context.Background(), "lou_valid_9", lookupTok); err != nil {
		t.Fatal(err)
	}
	if lookupCount.Load() != 0 {
		t.Fatalf("valid cached token was evicted by unknown token flood (lookups=%d)", lookupCount.Load())
	}

	// 3. TTL expiry acts as a second line of defense even without revision change.
	advance(11 * time.Second)
	lookupCount.Store(0)
	if _, _, err := cache.AuthenticateScopedUserToken(context.Background(), "lou_valid_9", lookupTok); err != nil {
		t.Fatal(err)
	}
	if lookupCount.Load() != 1 {
		t.Fatalf("expected TTL expiry miss after 11s, got lookups=%d", lookupCount.Load())
	}

	// 4. Concurrent reads, invalidations, and health transitions must be race-free.
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tok := fmt.Sprintf("lou_valid_%d", id%4)
			for range 100 {
				_, _, _ = cache.AuthenticateScopedUserToken(context.Background(), tok, lookupTok)
				_, _ = cache.ResolveProjectAccessBySlug(
					context.Background(),
					account.AccessSubject{UserID: 1, GlobalRole: meta.RoleAdmin},
					"default",
					func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
						return account.ProjectAccess{
							Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
							EffectiveRole: meta.RoleAdmin,
						}, nil
					},
				)
			}
		}(g)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 30 {
			cache.Invalidate()
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 20 {
			cache.SetHealthy(i%2 == 0)
			time.Sleep(time.Millisecond)
		}
		cache.SetHealthy(true)
	}()
	wg.Wait()

	// Sanity check: Lookup returning an error does not poison the cache.
	errBoom := errors.New("db unavailable")
	if _, _, err := cache.AuthenticateScopedUserToken(
		context.Background(),
		"lou_transient",
		func(context.Context, string) (account.AuthenticatedToken, error) {
			return account.AuthenticatedToken{}, errBoom
		},
	); !errors.Is(err, errBoom) {
		t.Fatalf("transient err=%v want %v", err, errBoom)
	}
}
