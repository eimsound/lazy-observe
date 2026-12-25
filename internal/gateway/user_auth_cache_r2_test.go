package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/management"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/gofiber/fiber/v3"
)

func TestUserAuthCacheCrossProcessSecondStoreInvalidation(t *testing.T) {
	dialects := []struct {
		name    string
		openURL func(t *testing.T) string
	}{
		{
			name: "sqlite_file",
			openURL: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "cross-process.db")
			},
		},
		{
			name: "postgres",
			openURL: func(t *testing.T) string {
				if os.Getenv("LO_TEST_PG") != "1" {
					t.Skip("set LO_TEST_PG=1 to run PostgreSQL cross-process auth cache test")
				}
				return startEmbeddedPostgresE2E(t)
			},
		},
	}

	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			ctx := context.Background()
			dbURL := d.openURL(t)

			storeA, err := meta.OpenStore(ctx, dbURL)
			if err != nil {
				t.Fatalf("open storeA: %v", err)
			}
			t.Cleanup(func() { _ = storeA.Close() })

			storeB, err := meta.OpenStore(ctx, dbURL)
			if err != nil {
				t.Fatalf("open storeB: %v", err)
			}
			t.Cleanup(func() { _ = storeB.Close() })

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
			}))
			t.Cleanup(upstream.Close)

			sessionsA := account.NewMetadataSessions(storeA)
			sessionsB := account.NewMetadataSessions(storeB)
			acctA := account.New(storeA, sessionsA, account.Options{LoginFailureDelay: noLoginFailureDelay})
			gw := newMetadataTestGateway(storeA, Config{
				Store:      storeA,
				Tokens:     storeA,
				Account:    acctA,
				Management: management.New(storeA).WithSessions(sessionsA),
				Metrics:    upstream.URL,
			})
			t.Cleanup(func() { _ = gw.Shutdown() })

			proj, err := storeA.CreateProject(ctx, "CrossProc", "cross-proc")
			if err != nil {
				t.Fatal(err)
			}
			adminUser, err := storeA.CreateUser(ctx, "cp-admin", "old-admin-pass", meta.RoleAdmin)
			if err != nil {
				t.Fatal(err)
			}
			memberUser, err := storeA.CreateUser(ctx, "cp-member", "member-pass-123", meta.RoleUser)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := storeA.UpsertProjectMember(ctx, proj.ID, memberUser.ID, meta.ProjectRoleMember); err != nil {
				t.Fatal(err)
			}
			tokInfo, memberLOU, err := storeA.CreateUserAPIToken(ctx, memberUser.ID, "cp-member-lou")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			adminSess, err := sessionsA.Create(ctx, adminUser.ID, now, now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			memberSess, err := sessionsA.Create(ctx, memberUser.ID, now, now.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}

			doReq := func(method, path, body, cookie, bearer, slug string) int {
				t.Helper()
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				if body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				if cookie != "" {
					req.AddCookie(&http.Cookie{Name: "lo_session", Value: cookie})
				}
				if bearer != "" {
					req.Header.Set("Authorization", "Bearer "+bearer)
				}
				if slug != "" {
					req.Header.Set("X-LO-Project", slug)
				}
				resp, reqErr := gw.App().Test(req, fiber.TestConfig{
					Timeout:       authCacheTestRequestTimeout,
					FailOnTimeout: true,
				})
				if reqErr != nil {
					t.Fatalf("%s %s: %v", method, path, reqErr)
				}
				_ = resp.Body.Close()
				return resp.StatusCode
			}

			// 1. Warm admin session cache on gateway A, then reset password via second store B.
			if status := doReq(http.MethodGet, "/api/users", "", adminSess, "", ""); status != http.StatusOK {
				t.Fatalf("warm admin GET /api/users status=%d want=200", status)
			}
			if _, err := account.ResetPassword(
				ctx, storeB, sessionsB, adminUser.Username, "brand-new-admin-pass", false,
			); err != nil {
				t.Fatalf("second-store ResetPassword: %v", err)
			}
			if status := doReq(http.MethodGet, "/api/users", "", adminSess, "", ""); status != http.StatusUnauthorized {
				t.Fatalf("GET /api/users after second-store reset status=%d want=401", status)
			}
			if status := doReq(
				http.MethodPost,
				"/api/users",
				`{"username":"escalated-admin","password":"password-1234","role":"admin"}`,
				adminSess,
				"",
				"",
			); status != http.StatusUnauthorized {
				t.Fatalf("POST /api/users after second-store reset status=%d want=401", status)
			}
			if status := doReq(
				http.MethodPost,
				"/api/auth/tokens",
				`{"name":"escalated-tok"}`,
				adminSess,
				"",
				"",
			); status != http.StatusUnauthorized {
				t.Fatalf("POST /api/auth/tokens after second-store reset status=%d want=401", status)
			}

			// 2. Warm member lou_ token cache on gateway A, then revoke via second store B.
			if status := doReq(
				http.MethodGet, "/api/v1/query?query=up", "", "", memberLOU, proj.Slug,
			); status != http.StatusOK {
				t.Fatalf("warm member lou_ status=%d want=200", status)
			}
			if err := storeB.RevokeUserAPITokenByID(ctx, memberUser.ID, tokInfo.ID); err != nil {
				t.Fatalf("second-store RevokeUserAPITokenByID: %v", err)
			}
			if status := doReq(
				http.MethodGet, "/api/v1/query?query=up", "", "", memberLOU, proj.Slug,
			); status != http.StatusUnauthorized {
				t.Fatalf("member lou_ after second-store revoke status=%d want=401", status)
			}

			// 3. Warm member session + project access (by slug and by ID), then remove membership via second store B.
			if status := doReq(
				http.MethodGet, "/api/v1/query?query=up", "", memberSess, "", proj.Slug,
			); status != http.StatusOK {
				t.Fatalf("warm member slug access status=%d want=200", status)
			}
			if status := doReq(
				http.MethodGet, "/api/projects/"+strconv.Itoa(proj.ID), "", memberSess, "", "",
			); status != http.StatusOK {
				t.Fatalf("warm member id access status=%d want=200", status)
			}
			if err := storeB.DeleteProjectMember(ctx, proj.ID, memberUser.ID); err != nil {
				t.Fatalf("second-store DeleteProjectMember: %v", err)
			}
			if status := doReq(
				http.MethodGet, "/api/v1/query?query=up", "", memberSess, "", proj.Slug,
			); status != http.StatusForbidden {
				t.Fatalf("member slug access after second-store membership removal status=%d want=403", status)
			}
			if status := doReq(
				http.MethodGet, "/api/projects/"+strconv.Itoa(proj.ID), "", memberSess, "", "",
			); status != http.StatusForbidden {
				t.Fatalf("member id access after second-store membership removal status=%d want=403", status)
			}
		})
	}
}

func TestUserAuthCacheRevisionFenceBlocksStaleInFlightFills(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	for _, fenceKind := range []string{"in_memory_invalidate", "database_revision_advance"} {
		t.Run(fenceKind, func(t *testing.T) {
			newCacheAndTrigger := func() (*userAuthCache, func()) {
				var memRev atomic.Uint64
				memRev.Store(1)
				var dbRev atomic.Uint64
				dbRev.Store(1)

				cfg := userAuthCacheConfig{
					revisionFn: memRev.Load,
					now:        clock,
					ttl:        15 * time.Second,
				}
				if fenceKind == "database_revision_advance" {
					cfg.dbRevisionFn = func(context.Context) (uint64, error) {
						return dbRev.Load(), nil
					}
				}
				cache := newUserAuthCache(cfg)
				trigger := func() {
					if fenceKind == "in_memory_invalidate" {
						cache.Invalidate()
					} else {
						dbRev.Add(1)
					}
				}
				return cache, trigger
			}

			t.Run("session", func(t *testing.T) {
				cache, trigger := newCacheAndTrigger()
				entered := make(chan struct{})
				release := make(chan struct{})
				done := make(chan error, 1)

				go func() {
					_, err := cache.AuthenticateSession(
						context.Background(),
						"lss_fence_tok",
						func(context.Context, string) (account.AuthenticatedSession, error) {
							close(entered)
							<-release
							return account.AuthenticatedSession{
								User:      account.User{ID: 1, Username: "alice", Role: meta.RoleAdmin},
								ExpiresAt: now.Add(time.Hour),
							}, nil
						},
					)
					done <- err
				}()

				<-entered
				trigger()
				close(release)
				if err := <-done; err != nil {
					t.Fatalf("in-flight fill err=%v", err)
				}

				revokedErr := &account.Error{Code: account.CodeInvalidCredentials}
				var secondCalled atomic.Bool
				_, err := cache.AuthenticateSession(
					context.Background(),
					"lss_fence_tok",
					func(context.Context, string) (account.AuthenticatedSession, error) {
						secondCalled.Store(true)
						return account.AuthenticatedSession{}, revokedErr
					},
				)
				if !secondCalled.Load() || !errors.Is(err, revokedErr) {
					t.Fatalf(
						"revoked session served from stale in-flight fill (secondCalled=%v err=%v)",
						secondCalled.Load(),
						err,
					)
				}
			})

			t.Run("user_token", func(t *testing.T) {
				cache, trigger := newCacheAndTrigger()
				entered := make(chan struct{})
				release := make(chan struct{})
				done := make(chan error, 1)

				go func() {
					_, _, err := cache.AuthenticateScopedUserToken(
						context.Background(),
						"lou_fence_tok",
						func(context.Context, string) (account.AuthenticatedToken, error) {
							close(entered)
							<-release
							return account.AuthenticatedToken{
								User:    account.User{ID: 2, Username: "bob", Role: meta.RoleUser},
								Subject: account.AccessSubject{UserID: 2, GlobalRole: meta.RoleUser},
							}, nil
						},
					)
					done <- err
				}()

				<-entered
				trigger()
				close(release)
				if err := <-done; err != nil {
					t.Fatalf("in-flight fill err=%v", err)
				}

				revokedErr := &account.Error{Code: account.CodeInvalidCredentials}
				var secondCalled atomic.Bool
				_, _, err := cache.AuthenticateScopedUserToken(
					context.Background(),
					"lou_fence_tok",
					func(context.Context, string) (account.AuthenticatedToken, error) {
						secondCalled.Store(true)
						return account.AuthenticatedToken{}, revokedErr
					},
				)
				if !secondCalled.Load() || !errors.Is(err, revokedErr) {
					t.Fatalf(
						"revoked user token served from stale in-flight fill (secondCalled=%v err=%v)",
						secondCalled.Load(),
						err,
					)
				}
			})

			t.Run("project_by_slug", func(t *testing.T) {
				cache, trigger := newCacheAndTrigger()
				entered := make(chan struct{})
				release := make(chan struct{})
				done := make(chan error, 1)
				subj := account.AccessSubject{UserID: 3, GlobalRole: meta.RoleUser}

				go func() {
					_, err := cache.ResolveProjectAccessBySlug(
						context.Background(),
						subj,
						"proj-a",
						func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
							close(entered)
							<-release
							return account.ProjectAccess{
								Project:       meta.ProjectInfo{ID: 10, Slug: "proj-a"},
								EffectiveRole: meta.ProjectRoleMember,
							}, nil
						},
					)
					done <- err
				}()

				<-entered
				trigger()
				close(release)
				if err := <-done; err != nil {
					t.Fatalf("in-flight fill err=%v", err)
				}

				forbiddenErr := &account.Error{Code: account.CodeProjectForbidden}
				var secondCalled atomic.Bool
				_, err := cache.ResolveProjectAccessBySlug(
					context.Background(),
					subj,
					"proj-a",
					func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
						secondCalled.Store(true)
						return account.ProjectAccess{}, forbiddenErr
					},
				)
				if !secondCalled.Load() || !errors.Is(err, forbiddenErr) {
					t.Fatalf(
						"revoked slug project access served from stale in-flight fill (secondCalled=%v err=%v)",
						secondCalled.Load(),
						err,
					)
				}
			})

			t.Run("project_by_id", func(t *testing.T) {
				cache, trigger := newCacheAndTrigger()
				entered := make(chan struct{})
				release := make(chan struct{})
				done := make(chan error, 1)
				subj := account.AccessSubject{UserID: 3, GlobalRole: meta.RoleUser}

				go func() {
					_, err := cache.ResolveProjectAccessByID(
						context.Background(),
						subj,
						10,
						func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
							close(entered)
							<-release
							return account.ProjectAccess{
								Project:       meta.ProjectInfo{ID: 10, Slug: "proj-a"},
								EffectiveRole: meta.ProjectRoleMember,
							}, nil
						},
					)
					done <- err
				}()

				<-entered
				trigger()
				close(release)
				if err := <-done; err != nil {
					t.Fatalf("in-flight fill err=%v", err)
				}

				forbiddenErr := &account.Error{Code: account.CodeProjectForbidden}
				var secondCalled atomic.Bool
				_, err := cache.ResolveProjectAccessByID(
					context.Background(),
					subj,
					10,
					func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
						secondCalled.Store(true)
						return account.ProjectAccess{}, forbiddenErr
					},
				)
				if !secondCalled.Load() || !errors.Is(err, forbiddenErr) {
					t.Fatalf(
						"revoked id project access served from stale in-flight fill (secondCalled=%v err=%v)",
						secondCalled.Load(),
						err,
					)
				}
			})
		})
	}
}

func TestUserAuthCacheSelectedProjectsTokenIsolation(t *testing.T) {
	for _, ha := range []bool{false, true} {
		name := "single_process"
		if ha {
			name = "ha_redis"
		}
		t.Run(name, func(t *testing.T) {
			cl := newAuthCacheTestCluster(t, ha)
			ctx := context.Background()

			projA, err := cl.store.CreateProject(ctx, "Project A", "scoped-proj-a")
			if err != nil {
				t.Fatal(err)
			}
			projB, err := cl.store.CreateProject(ctx, "Project B", "scoped-proj-b")
			if err != nil {
				t.Fatal(err)
			}
			alice, err := cl.store.CreateUser(ctx, "alice-scoped", "password-123", meta.RoleUser)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cl.store.UpsertProjectMember(ctx, projA.ID, alice.ID, meta.ProjectRoleMember); err != nil {
				t.Fatal(err)
			}
			if _, err := cl.store.UpsertProjectMember(ctx, projB.ID, alice.ID, meta.ProjectRoleMember); err != nil {
				t.Fatal(err)
			}
			_, tokenA, err := cl.store.CreateScopedUserAPIToken(
				ctx, alice.ID, "tok-proj-a", meta.TokenScopeSelectedProjects, []int{projA.ID},
			)
			if err != nil {
				t.Fatal(err)
			}
			_, tokenB, err := cl.store.CreateScopedUserAPIToken(
				ctx, alice.ID, "tok-proj-b", meta.TokenScopeSelectedProjects, []int{projB.ID},
			)
			if err != nil {
				t.Fatal(err)
			}

			// By slug: warm cache with tokenA on projA, then tokenB must get 403 on projA.
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/v1/query?query=up", "", nil, tokenA, projA.Slug,
			); status != http.StatusOK {
				t.Fatalf("tokenA by slug status=%d want=200 body=%s", status, body)
			}
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/v1/query?query=up", "", nil, tokenB, projA.Slug,
			); status != http.StatusForbidden {
				t.Fatalf("tokenB by slug leaked projA access: status=%d want=403 body=%s", status, body)
			}

			// By ID: warm cache with tokenA on projA, then tokenB must get 403 on projA.
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/projects/"+strconv.Itoa(projA.ID), "", nil, tokenA, "",
			); status != http.StatusOK {
				t.Fatalf("tokenA by ID status=%d want=200 body=%s", status, body)
			}
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/projects/"+strconv.Itoa(projA.ID), "", nil, tokenB, "",
			); status != http.StatusForbidden {
				t.Fatalf("tokenB by ID leaked projA access: status=%d want=403 body=%s", status, body)
			}
		})
	}
}

type recordingAuthInvalidator struct {
	publishCalls atomic.Int64
}

func (r *recordingAuthInvalidator) Publish(context.Context) error {
	r.publishCalls.Add(1)
	return nil
}

func (r *recordingAuthInvalidator) Subscribe(ctx context.Context, onReady func(), _ func()) error {
	if onReady != nil {
		onReady()
	}
	<-ctx.Done()
	return ctx.Err()
}

type failingRevokeSessions struct {
	account.Sessions
	failRevokeOthers atomic.Bool
}

func (f *failingRevokeSessions) AuthenticateWithExpiry(
	ctx context.Context,
	token string,
	now time.Time,
) (int, time.Time, error) {
	if withExpiry, ok := f.Sessions.(interface {
		AuthenticateWithExpiry(context.Context, string, time.Time) (int, time.Time, error)
	}); ok {
		return withExpiry.AuthenticateWithExpiry(ctx, token, now)
	}
	userID, err := f.Authenticate(ctx, token, now)
	return userID, time.Time{}, err
}

func (f *failingRevokeSessions) RevokeOthers(ctx context.Context, userID int, keepToken string) error {
	if f.failRevokeOthers.Load() {
		return errors.New("injected session revoke failure")
	}
	return f.Sessions.RevokeOthers(ctx, userID, keepToken)
}

func TestGatewayPartialFailureAndCommitErrorAuthInvalidation(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	adminUser, err := store.CreateUser(ctx, "pf-admin", "admin-pass-123", meta.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	targetUser, err := store.CreateUser(ctx, "pf-target", "target-pass-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	deleteTarget, err := store.CreateUser(ctx, "pf-delete", "delete-pass-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}

	rawSessions := account.NewMetadataSessions(store)
	sessions := &failingRevokeSessions{Sessions: rawSessions}
	inv := &recordingAuthInvalidator{}
	acct := account.New(store, sessions, account.Options{LoginFailureDelay: noLoginFailureDelay})
	mgmt := management.New(store).WithSessions(sessions)
	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          &isolatedRevisionMetaStore{Store: store},
		AuthInvalidator: inv,
		Account:         acct,
		Management:      mgmt,
	})
	t.Cleanup(func() { _ = gw.Shutdown() })

	waitCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := gw.waitAuthInvalidationReady(waitCtx); err != nil {
		t.Fatalf("waitAuthInvalidationReady: %v", err)
	}

	now := time.Now().UTC()
	adminSess, err := rawSessions.Create(ctx, adminUser.ID, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	targetSess, err := rawSessions.Create(ctx, targetUser.ID, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	doReq := func(t *testing.T, method, path, body, cookie string) int {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(&http.Cookie{Name: "lo_session", Value: cookie})
		resp, reqErr := gw.App().Test(req, fiber.TestConfig{
			Timeout:       authCacheTestRequestTimeout,
			FailOnTimeout: true,
		})
		if reqErr != nil {
			t.Fatalf("%s %s: %v", method, path, reqErr)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	warmSession := func(t *testing.T, cookie string) {
		t.Helper()
		if status := doReq(t, http.MethodGet, "/api/auth/me", "", cookie); status != http.StatusOK {
			t.Fatalf("warm /api/auth/me status=%d want=200", status)
		}
		gw.userAuth.mu.RLock()
		n := gw.userAuth.sessions.len()
		gw.userAuth.mu.RUnlock()
		if n == 0 {
			t.Fatal("expected session cache to be warm")
		}
	}

	t.Run("changePassword_session_revoke_others_partial_failure", func(t *testing.T) {
		warmSession(t, targetSess)
		before := inv.publishCalls.Load()
		sessions.failRevokeOthers.Store(true)
		defer sessions.failRevokeOthers.Store(false)

		status := doReq(
			t,
			http.MethodPost,
			"/api/auth/password",
			`{"current_password":"target-pass-123","new_password":"target-pass-456"}`,
			targetSess,
		)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("changePassword partial failure status=%d want=503", status)
		}
		if inv.publishCalls.Load() <= before {
			t.Fatal("changePassword partial failure did not notify auth invalidation")
		}
		gw.userAuth.mu.RLock()
		cached := gw.userAuth.sessions.len()
		gw.userAuth.mu.RUnlock()
		if cached != 0 {
			t.Fatalf("changePassword partial failure left %d cached sessions", cached)
		}
	})

	t.Run("updateUser_session_revoke_failed_partial_failure", func(t *testing.T) {
		warmSession(t, adminSess)
		before := inv.publishCalls.Load()
		sessions.failRevokeOthers.Store(true)
		defer sessions.failRevokeOthers.Store(false)

		status := doReq(
			t,
			http.MethodPatch,
			"/api/users/"+strconv.Itoa(targetUser.ID),
			`{"password":"reset-pass-789"}`,
			adminSess,
		)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("updateUser partial failure status=%d want=503", status)
		}
		if inv.publishCalls.Load() <= before {
			t.Fatal("updateUser partial failure did not notify auth invalidation")
		}
		gw.userAuth.mu.RLock()
		cached := gw.userAuth.sessions.len()
		gw.userAuth.mu.RUnlock()
		if cached != 0 {
			t.Fatalf("updateUser partial failure left %d cached sessions", cached)
		}
	})

	t.Run("deleteUser_session_revoke_failed_partial_failure", func(t *testing.T) {
		warmSession(t, adminSess)
		before := inv.publishCalls.Load()
		sessions.failRevokeOthers.Store(true)
		defer sessions.failRevokeOthers.Store(false)

		status := doReq(
			t,
			http.MethodDelete,
			"/api/users/"+strconv.Itoa(deleteTarget.ID),
			"",
			adminSess,
		)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("deleteUser partial failure status=%d want=503", status)
		}
		if inv.publishCalls.Load() <= before {
			t.Fatal("deleteUser partial failure did not notify auth invalidation")
		}
		gw.userAuth.mu.RLock()
		cached := gw.userAuth.sessions.len()
		gw.userAuth.mu.RUnlock()
		if cached != 0 {
			t.Fatalf("deleteUser partial failure left %d cached sessions", cached)
		}
	})

	t.Run("commit_error_invalidates_auth_cache", func(t *testing.T) {
		// Closing a separate store triggers a storage/commit error (503) on
		// auth-affecting mutations; gateway must still flush and publish.
		errStore := testStore(t)
		errAdmin, err := errStore.CreateUser(ctx, "ce-admin", "admin-pass-123", meta.RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		errSessions := account.NewMetadataSessions(errStore)
		errTok, err := errSessions.Create(ctx, errAdmin.ID, now, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		ceInv := &recordingAuthInvalidator{}
		ceGW := newMetadataTestGateway(errStore, Config{
			Store:           errStore,
			Tokens:          &isolatedRevisionMetaStore{Store: errStore},
			AuthInvalidator: ceInv,
			Account: account.New(
				errStore,
				errSessions,
				account.Options{LoginFailureDelay: noLoginFailureDelay},
			),
			Management: management.New(errStore).WithSessions(errSessions),
		})
		t.Cleanup(func() { _ = ceGW.Shutdown() })
		wCtx, wCancel := context.WithTimeout(ctx, time.Second)
		defer wCancel()
		if err := ceGW.waitAuthInvalidationReady(wCtx); err != nil {
			t.Fatal(err)
		}
		// Warm session cache before closing the DB so the auth middleware passes
		// from cache and the handler hits the DB failure on logout.
		reqWarm := httptest.NewRequest(http.MethodGet, "/api/users", nil)
		reqWarm.AddCookie(&http.Cookie{Name: "lo_session", Value: errTok})
		respWarm, err := ceGW.App().Test(reqWarm)
		if err != nil || respWarm.StatusCode != http.StatusOK {
			t.Fatalf("warm status=%v err=%v", respWarm, err)
		}
		_ = respWarm.Body.Close()

		// Close the underlying store so logout fails with CodeUnavailable (simulating
		// a driver/commit error).
		_ = errStore.Close()
		before := ceInv.publishCalls.Load()
		reqLogout := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		reqLogout.AddCookie(&http.Cookie{Name: "lo_session", Value: errTok})
		respLogout, err := ceGW.App().Test(reqLogout)
		if err != nil {
			t.Fatal(err)
		}
		_ = respLogout.Body.Close()
		if respLogout.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("logout commit error status=%d want=503", respLogout.StatusCode)
		}
		if ceInv.publishCalls.Load() <= before {
			t.Fatal("logout storage/commit error did not notify auth invalidation")
		}
		ceGW.userAuth.mu.RLock()
		remaining := ceGW.userAuth.sessions.len()
		ceGW.userAuth.mu.RUnlock()
		if remaining != 0 {
			t.Fatalf("logout storage/commit error left %d cached sessions", remaining)
		}
	})
}

func TestUpdateMeDoesNotInvalidateAuthCache(t *testing.T) {
	ctx := context.Background()
	store := testStore(t)

	u, err := store.CreateUser(ctx, "profile-user", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	rawSessions := account.NewMetadataSessions(store)
	inv := &recordingAuthInvalidator{}
	acct := account.New(store, rawSessions, account.Options{LoginFailureDelay: noLoginFailureDelay})
	gw := newMetadataTestGateway(store, Config{
		Store:           store,
		Tokens:          store,
		AuthInvalidator: inv,
		Account:         acct,
		Management:      management.New(store).WithSessions(rawSessions),
	})
	t.Cleanup(func() { _ = gw.Shutdown() })

	waitCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := gw.waitAuthInvalidationReady(waitCtx); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	sessTok, err := rawSessions.Create(ctx, u.ID, now, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	// Warm the session cache.
	reqWarm := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	reqWarm.AddCookie(&http.Cookie{Name: "lo_session", Value: sessTok})
	respWarm, err := gw.App().Test(reqWarm)
	if err != nil || respWarm.StatusCode != http.StatusOK {
		t.Fatalf("warm /api/auth/me status=%v err=%v", respWarm, err)
	}
	_ = respWarm.Body.Close()

	pubBefore := inv.publishCalls.Load()
	memRevBefore := store.Revision()
	dbRevBefore, err := store.AuthRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Looping PUT /api/auth/me must not flush auth caches or publish invalidations.
	for i := range 3 {
		body := fmt.Sprintf(`{"display_name":"Name %d","email":"u%d@example.com"}`, i, i)
		req := httptest.NewRequest(http.MethodPut, "/api/auth/me", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "lo_session", Value: sessTok})
		resp, reqErr := gw.App().Test(req)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT /api/auth/me iter %d status=%d want=200", i, resp.StatusCode)
		}
	}

	if inv.publishCalls.Load() != pubBefore {
		t.Fatalf("PUT /api/auth/me published %d invalidations, want 0", inv.publishCalls.Load()-pubBefore)
	}
	if store.Revision() != memRevBefore {
		t.Fatalf("PUT /api/auth/me advanced in-memory revision %d -> %d", memRevBefore, store.Revision())
	}
	dbRevAfter, err := store.AuthRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if dbRevAfter != dbRevBefore {
		t.Fatalf("PUT /api/auth/me advanced DB auth revision %d -> %d", dbRevBefore, dbRevAfter)
	}
	gw.userAuth.mu.RLock()
	cachedSessions := gw.userAuth.sessions.len()
	gw.userAuth.mu.RUnlock()
	if cachedSessions == 0 {
		t.Fatal("PUT /api/auth/me evicted cached session")
	}

	// GET /api/auth/me still reads authoritative profile fields from DB immediately.
	reqMe := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	reqMe.AddCookie(&http.Cookie{Name: "lo_session", Value: sessTok})
	respMe, err := gw.App().Test(reqMe)
	if err != nil {
		t.Fatal(err)
	}
	rawBody, _ := io.ReadAll(respMe.Body)
	_ = respMe.Body.Close()
	if respMe.StatusCode != http.StatusOK || !strings.Contains(string(rawBody), "Name 2") ||
		!strings.Contains(string(rawBody), "u2@example.com") {
		t.Fatalf("GET /api/auth/me status=%d body=%s", respMe.StatusCode, string(rawBody))
	}
}

func TestUserAuthCacheStoreTimeHealthyCheck(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	newCache := func() *userAuthCache {
		var rev atomic.Uint64
		rev.Store(1)
		return newUserAuthCache(userAuthCacheConfig{
			revisionFn: rev.Load,
			now:        clock,
			ttl:        15 * time.Second,
		})
	}

	t.Run("session", func(t *testing.T) {
		cache := newCache()
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := cache.AuthenticateSession(
				context.Background(),
				"lss_unhealthy_store",
				func(context.Context, string) (account.AuthenticatedSession, error) {
					close(entered)
					<-release
					return account.AuthenticatedSession{
						User:      account.User{ID: 1, Username: "alice", Role: meta.RoleAdmin},
						ExpiresAt: now.Add(time.Hour),
					}, nil
				},
			)
			done <- err
		}()
		<-entered
		// Flip healthy=false directly without advancing remoteRevision to isolate
		// the store-time c.healthy.Load() guard (mirrors the window between
		// SetHealthy's healthy.Store(false) and remoteRevision.Add(1)).
		cache.healthy.Store(false)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		cache.mu.RLock()
		n := cache.sessions.len()
		cache.mu.RUnlock()
		if n != 0 {
			t.Fatalf("stored %d session entries while unhealthy", n)
		}
	})

	t.Run("user_token", func(t *testing.T) {
		cache := newCache()
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, _, err := cache.AuthenticateScopedUserToken(
				context.Background(),
				"lou_unhealthy_store",
				func(context.Context, string) (account.AuthenticatedToken, error) {
					close(entered)
					<-release
					return account.AuthenticatedToken{
						User:    account.User{ID: 1, Username: "alice", Role: meta.RoleUser},
						Subject: account.AccessSubject{UserID: 1, GlobalRole: meta.RoleUser},
					}, nil
				},
			)
			done <- err
		}()
		<-entered
		cache.healthy.Store(false)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		cache.mu.RLock()
		n := cache.userTokens.len()
		cache.mu.RUnlock()
		if n != 0 {
			t.Fatalf("stored %d user token entries while unhealthy", n)
		}
	})

	t.Run("project_by_slug", func(t *testing.T) {
		cache := newCache()
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := cache.ResolveProjectAccessBySlug(
				context.Background(),
				account.AccessSubject{UserID: 1, GlobalRole: meta.RoleAdmin},
				"p",
				func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
					close(entered)
					<-release
					return account.ProjectAccess{
						Project:       meta.ProjectInfo{ID: 1, Slug: "p"},
						EffectiveRole: meta.RoleAdmin,
					}, nil
				},
			)
			done <- err
		}()
		<-entered
		cache.healthy.Store(false)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		cache.mu.RLock()
		n := cache.projectBySlug.len()
		cache.mu.RUnlock()
		if n != 0 {
			t.Fatalf("stored %d projectBySlug entries while unhealthy", n)
		}
	})

	t.Run("project_by_id", func(t *testing.T) {
		cache := newCache()
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := cache.ResolveProjectAccessByID(
				context.Background(),
				account.AccessSubject{UserID: 1, GlobalRole: meta.RoleAdmin},
				1,
				func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
					close(entered)
					<-release
					return account.ProjectAccess{
						Project:       meta.ProjectInfo{ID: 1, Slug: "p"},
						EffectiveRole: meta.RoleAdmin,
					}, nil
				},
			)
			done <- err
		}()
		<-entered
		cache.healthy.Store(false)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		cache.mu.RLock()
		n := cache.projectByID.len()
		cache.mu.RUnlock()
		if n != 0 {
			t.Fatalf("stored %d projectByID entries while unhealthy", n)
		}
	})
}

func TestUserAuthCacheProjectAccessKeyIncludesGlobalRole(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var rev atomic.Uint64
	rev.Store(1)
	cache := newUserAuthCache(userAuthCacheConfig{
		revisionFn: rev.Load,
		now:        func() time.Time { return now },
		ttl:        15 * time.Second,
	})

	adminSubj := account.AccessSubject{UserID: 7, GlobalRole: meta.RoleAdmin}
	userSubj := account.AccessSubject{UserID: 7, GlobalRole: meta.RoleUser}

	// By slug: caching admin subject must not satisfy user subject for same userID/slug.
	if _, err := cache.ResolveProjectAccessBySlug(
		context.Background(),
		adminSubj,
		"default",
		func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
			return account.ProjectAccess{
				Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
				EffectiveRole: meta.RoleAdmin,
			}, nil
		},
	); err != nil {
		t.Fatal(err)
	}
	var slugUserLookupCalled atomic.Bool
	gotSlug, err := cache.ResolveProjectAccessBySlug(
		context.Background(),
		userSubj,
		"default",
		func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
			slugUserLookupCalled.Store(true)
			return account.ProjectAccess{
				Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
				EffectiveRole: meta.ProjectRoleViewer,
			}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !slugUserLookupCalled.Load() || gotSlug.EffectiveRole != meta.ProjectRoleViewer {
		t.Fatalf(
			"projectBySlug ignored globalRole key field (called=%v role=%q)",
			slugUserLookupCalled.Load(),
			gotSlug.EffectiveRole,
		)
	}

	// By ID: caching admin subject must not satisfy user subject for same userID/projectID.
	if _, err := cache.ResolveProjectAccessByID(
		context.Background(),
		adminSubj,
		1,
		func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
			return account.ProjectAccess{
				Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
				EffectiveRole: meta.RoleAdmin,
			}, nil
		},
	); err != nil {
		t.Fatal(err)
	}
	var idUserLookupCalled atomic.Bool
	gotID, err := cache.ResolveProjectAccessByID(
		context.Background(),
		userSubj,
		1,
		func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
			idUserLookupCalled.Store(true)
			return account.ProjectAccess{
				Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
				EffectiveRole: meta.ProjectRoleViewer,
			}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !idUserLookupCalled.Load() || gotID.EffectiveRole != meta.ProjectRoleViewer {
		t.Fatalf(
			"projectByID ignored globalRole key field (called=%v role=%q)",
			idUserLookupCalled.Load(),
			gotID.EffectiveRole,
		)
	}
}

func TestUserAuthCacheCloneHelpersIsolateCachedValues(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var rev atomic.Uint64
	rev.Store(1)
	cache := newUserAuthCache(userAuthCacheConfig{
		revisionFn: rev.Load,
		now:        func() time.Time { return now },
		ttl:        15 * time.Second,
	})

	origLogin := time.Date(2026, 12, 19, 8, 30, 0, 0, time.UTC)
	loginPtr := origLogin
	u1, err := cache.AuthenticateSession(
		context.Background(),
		"lss_clone_test",
		func(context.Context, string) (account.AuthenticatedSession, error) {
			return account.AuthenticatedSession{
				User: account.User{
					ID:          1,
					Username:    "clone-user",
					Role:        meta.RoleAdmin,
					LastLoginAt: &loginPtr,
				},
				ExpiresAt: now.Add(time.Hour),
			}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Mutate both the returned pointer and the original source pointer.
	*u1.LastLoginAt = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	loginPtr = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)

	u2, err := cache.AuthenticateSession(
		context.Background(),
		"lss_clone_test",
		func(context.Context, string) (account.AuthenticatedSession, error) {
			t.Fatal("expected cache hit")
			return account.AuthenticatedSession{}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if u2.LastLoginAt == nil || !u2.LastLoginAt.Equal(origLogin) {
		t.Fatalf("cached LastLoginAt was mutated: got=%v want=%v", u2.LastLoginAt, origLogin)
	}
	// Mutating the hit's returned pointer must also not corrupt subsequent hits.
	*u2.LastLoginAt = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	u3, err := cache.AuthenticateSession(
		context.Background(),
		"lss_clone_test",
		func(context.Context, string) (account.AuthenticatedSession, error) {
			t.Fatal("expected cache hit")
			return account.AuthenticatedSession{}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if u3.LastLoginAt == nil || !u3.LastLoginAt.Equal(origLogin) {
		t.Fatalf("cached LastLoginAt was mutated via hit return: got=%v want=%v", u3.LastLoginAt, origLogin)
	}

	// TokenProjectIDs slice isolation via cloneAccessSubject.
	origLogin2 := time.Date(2026, 12, 18, 7, 0, 0, 0, time.UTC)
	loginPtr2 := origLogin2
	srcIDs := []int{10, 20}
	tokUser1, subj1, err := cache.AuthenticateScopedUserToken(
		context.Background(),
		"lou_clone_test",
		func(context.Context, string) (account.AuthenticatedToken, error) {
			return account.AuthenticatedToken{
				User: account.User{
					ID:          2,
					Username:    "clone-tok",
					Role:        meta.RoleUser,
					LastLoginAt: &loginPtr2,
				},
				Subject: account.AccessSubject{
					UserID:          2,
					GlobalRole:      meta.RoleUser,
					TokenScope:      meta.TokenScopeSelectedProjects,
					TokenProjectIDs: srcIDs,
				},
			}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	srcIDs[0] = 777
	subj1.TokenProjectIDs[1] = 888
	*tokUser1.LastLoginAt = time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC)

	tokUser2, subj2, err := cache.AuthenticateScopedUserToken(
		context.Background(),
		"lou_clone_test",
		func(context.Context, string) (account.AuthenticatedToken, error) {
			t.Fatal("expected cache hit")
			return account.AuthenticatedToken{}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(subj2.TokenProjectIDs) != 2 || subj2.TokenProjectIDs[0] != 10 || subj2.TokenProjectIDs[1] != 20 {
		t.Fatalf("cached TokenProjectIDs mutated: got=%v want=[10 20]", subj2.TokenProjectIDs)
	}
	if tokUser2.LastLoginAt == nil || !tokUser2.LastLoginAt.Equal(origLogin2) {
		t.Fatalf("cached token user LastLoginAt mutated: got=%v want=%v", tokUser2.LastLoginAt, origLogin2)
	}
	// Mutating returned hit slice must not affect the next hit either.
	subj2.TokenProjectIDs[0] = 999
	_, subj3, err := cache.AuthenticateScopedUserToken(
		context.Background(),
		"lou_clone_test",
		func(context.Context, string) (account.AuthenticatedToken, error) {
			t.Fatal("expected cache hit")
			return account.AuthenticatedToken{}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(subj3.TokenProjectIDs) != 2 || subj3.TokenProjectIDs[0] != 10 || subj3.TokenProjectIDs[1] != 20 {
		t.Fatalf("cached TokenProjectIDs mutated via hit return: got=%v want=[10 20]", subj3.TokenProjectIDs)
	}
}

func TestBoundedTTLCacheBoundedEvictionReclaimsTailAndCapsCapacity(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	c := newBoundedTTLCache[int, int](32)

	// Insert 4 short-lived entries (at FIFO tail) and 28 long-lived entries.
	for i := range 4 {
		c.put(i, i, now.Add(time.Second), now)
	}
	for i := 4; i < 32; i++ {
		c.put(i, i, now.Add(time.Minute), now)
	}
	if c.len() != 32 {
		t.Fatalf("len=%d want 32", c.len())
	}

	// Advance past short-lived expiry and insert one new entry: tail reclamation
	// should drop all 4 expired tail entries without evicting live entries.
	now = now.Add(2 * time.Second)
	c.put(100, 100, now.Add(time.Minute), now)
	if c.len() != 29 {
		t.Fatalf("len after tail reclaim=%d want 29", c.len())
	}
	if _, ok := c.get(4, now); !ok {
		t.Fatal("live entry 4 was unnecessarily evicted when expired tail entries existed")
	}

	// Steady-state full-partition churn must remain bounded at maxEntries.
	for i := 200; i < 400; i++ {
		c.put(i, i, now.Add(time.Minute), now)
		if c.len() > 32 {
			t.Fatalf("len=%d exceeded maxEntries=32", c.len())
		}
	}
}

func TestUserAuthCacheFailsClosedOnDBRevisionReadError(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var (
		memRev  atomic.Uint64
		failRev atomic.Bool
	)
	memRev.Store(1)
	errDBRev := errors.New("db revision read failed")
	cache := newUserAuthCache(userAuthCacheConfig{
		revisionFn: memRev.Load,
		dbRevisionFn: func(context.Context) (uint64, error) {
			if failRev.Load() {
				// Return the previous revision alongside the error so any bug
				// treating a read error as "unchanged" matches c.dbRevision.
				return 1, errDBRev
			}
			return 1, nil
		},
		now: func() time.Time { return now },
	})

	subj := account.AccessSubject{UserID: 11, GlobalRole: meta.RoleUser}
	warmCtx := cache.BeginRequest(context.Background())

	if _, err := cache.AuthenticateSession(
		warmCtx,
		"lss_rev_err_tok",
		func(context.Context, string) (account.AuthenticatedSession, error) {
			return account.AuthenticatedSession{
				User:      account.User{ID: 11, Username: "alice", Role: meta.RoleUser},
				ExpiresAt: now.Add(time.Hour),
			}, nil
		},
	); err != nil {
		t.Fatalf("warm session: %v", err)
	}
	if _, _, err := cache.AuthenticateScopedUserToken(
		warmCtx,
		"lou_rev_err_tok",
		func(context.Context, string) (account.AuthenticatedToken, error) {
			return account.AuthenticatedToken{
				User:    account.User{ID: 11, Username: "alice", Role: meta.RoleUser},
				Subject: subj,
			}, nil
		},
	); err != nil {
		t.Fatalf("warm user token: %v", err)
	}
	if _, err := cache.ResolveProjectAccessBySlug(
		warmCtx,
		subj,
		"proj-rev-err",
		func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
			return account.ProjectAccess{
				Project:       meta.ProjectInfo{ID: 55, Slug: "proj-rev-err"},
				EffectiveRole: meta.ProjectRoleMember,
			}, nil
		},
	); err != nil {
		t.Fatalf("warm project by slug: %v", err)
	}
	if _, err := cache.ResolveProjectAccessByID(
		warmCtx,
		subj,
		55,
		func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
			return account.ProjectAccess{
				Project:       meta.ProjectInfo{ID: 55, Slug: "proj-rev-err"},
				EffectiveRole: meta.ProjectRoleMember,
			}, nil
		},
	); err != nil {
		t.Fatalf("warm project by ID: %v", err)
	}

	failRev.Store(true)
	revokedErr := &account.Error{Code: account.CodeInvalidCredentials}
	forbiddenErr := &account.Error{Code: account.CodeProjectForbidden}

	for _, withSlot := range []bool{true, false} {
		name := "direct_ctx"
		if withSlot {
			name = "request_slot_ctx"
		}
		t.Run(name, func(t *testing.T) {
			reqCtx := context.Background()
			if withSlot {
				reqCtx = cache.BeginRequest(reqCtx)
			}

			var sessCalled atomic.Bool
			if _, err := cache.AuthenticateSession(
				reqCtx,
				"lss_rev_err_tok",
				func(context.Context, string) (account.AuthenticatedSession, error) {
					sessCalled.Store(true)
					return account.AuthenticatedSession{}, revokedErr
				},
			); !sessCalled.Load() || !errors.Is(err, revokedErr) {
				t.Fatalf(
					"session served cached entry on DB revision read error (called=%v err=%v)",
					sessCalled.Load(),
					err,
				)
			}

			var tokCalled atomic.Bool
			if _, _, err := cache.AuthenticateScopedUserToken(
				reqCtx,
				"lou_rev_err_tok",
				func(context.Context, string) (account.AuthenticatedToken, error) {
					tokCalled.Store(true)
					return account.AuthenticatedToken{}, revokedErr
				},
			); !tokCalled.Load() || !errors.Is(err, revokedErr) {
				t.Fatalf(
					"user token served cached entry on DB revision read error (called=%v err=%v)",
					tokCalled.Load(),
					err,
				)
			}

			var slugCalled atomic.Bool
			if _, err := cache.ResolveProjectAccessBySlug(
				reqCtx,
				subj,
				"proj-rev-err",
				func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
					slugCalled.Store(true)
					return account.ProjectAccess{}, forbiddenErr
				},
			); !slugCalled.Load() || !errors.Is(err, forbiddenErr) {
				t.Fatalf(
					"projectBySlug served cached entry on DB revision read error (called=%v err=%v)",
					slugCalled.Load(),
					err,
				)
			}

			var idCalled atomic.Bool
			if _, err := cache.ResolveProjectAccessByID(
				reqCtx,
				subj,
				55,
				func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
					idCalled.Store(true)
					return account.ProjectAccess{}, forbiddenErr
				},
			); !idCalled.Load() || !errors.Is(err, forbiddenErr) {
				t.Fatalf(
					"projectByID served cached entry on DB revision read error (called=%v err=%v)",
					idCalled.Load(),
					err,
				)
			}
		})
	}
}

func TestUserAuthCacheProjectKeyIncludesTokenScopeAfterDeletedProject(t *testing.T) {
	for _, ha := range []bool{false, true} {
		name := "single_process"
		if ha {
			name = "ha_redis"
		}
		t.Run(name, func(t *testing.T) {
			cl := newAuthCacheTestCluster(t, ha)
			ctx := context.Background()

			projA, err := cl.store.CreateProject(ctx, "Scope Proj A", "scope-del-a")
			if err != nil {
				t.Fatal(err)
			}
			projB, err := cl.store.CreateProject(ctx, "Scope Proj B", "scope-del-b")
			if err != nil {
				t.Fatal(err)
			}
			admin, err := cl.store.CreateUser(ctx, "scope-admin", "password-123", meta.RoleAdmin)
			if err != nil {
				t.Fatal(err)
			}
			_, scopedTok, err := cl.store.CreateScopedUserAPIToken(
				ctx,
				admin.ID,
				"only-proj-a",
				meta.TokenScopeSelectedProjects,
				[]int{projA.ID},
			)
			if err != nil {
				t.Fatal(err)
			}
			adminCookie := cl.createSession(admin.ID, time.Hour)

			// Delete the scoped token's only bound project so its bound project
			// ID list shrinks to empty (same digest as a session or all_accessible
			// token, distinguished only by tokenScope).
			if status, body := cl.do(
				cl.gwA, http.MethodDelete, "/api/projects/"+strconv.Itoa(projA.ID), "", adminCookie, "", "",
			); status != http.StatusNoContent {
				t.Fatalf("delete projA status=%d want=204 body=%s", status, body)
			}

			// Warm gwA's project-access cache on projB (by slug and by ID) with
			// the same user's session (empty TokenProjectIDs, empty TokenScope).
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/v1/query?query=up", "", adminCookie, "", projB.Slug,
			); status != http.StatusOK {
				t.Fatalf("warm session projB by slug status=%d want=200 body=%s", status, body)
			}
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/projects/"+strconv.Itoa(projB.ID), "", adminCookie, "", "",
			); status != http.StatusOK {
				t.Fatalf("warm session projB by ID status=%d want=200 body=%s", status, body)
			}

			// The selected_projects token (now with 0 bound projects) must NEVER
			// collide with the cached session entry and must be rejected with 403.
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/v1/query?query=up", "", nil, scopedTok, projB.Slug,
			); status != http.StatusForbidden {
				t.Fatalf(
					"selected_projects token with deleted project leaked projB by slug: status=%d want=403 body=%s",
					status,
					body,
				)
			}
			if status, body := cl.do(
				cl.gwA, http.MethodGet, "/api/projects/"+strconv.Itoa(projB.ID), "", nil, scopedTok, "",
			); status != http.StatusForbidden {
				t.Fatalf(
					"selected_projects token with deleted project leaked projB by ID: status=%d want=403 body=%s",
					status,
					body,
				)
			}
		})
	}
}

func TestUserAuthCacheDefaultTTLMatchesDocumentedBound(t *testing.T) {
	const (
		documentedTTL     = 15 * time.Second
		justBeforeTTLStep = 14*time.Second + 900*time.Millisecond
		justPastTTLDelta  = 200 * time.Millisecond
	)

	nowVal := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowVal }
	var rev atomic.Uint64
	rev.Store(1)

	// Omit cfg.ttl so newUserAuthCache uses the default userAuthCacheTTL.
	cache := newUserAuthCache(userAuthCacheConfig{
		revisionFn: rev.Load,
		now:        clock,
	})

	subj := account.AccessSubject{UserID: 9, GlobalRole: meta.RoleAdmin}
	var sessCalls, tokCalls, slugCalls, idCalls atomic.Int64

	lookupSession := func(context.Context, string) (account.AuthenticatedSession, error) {
		sessCalls.Add(1)
		return account.AuthenticatedSession{
			User:      account.User{ID: 9, Username: "ttl-user", Role: meta.RoleAdmin},
			ExpiresAt: nowVal.Add(time.Hour),
		}, nil
	}
	lookupToken := func(context.Context, string) (account.AuthenticatedToken, error) {
		tokCalls.Add(1)
		return account.AuthenticatedToken{
			User:    account.User{ID: 9, Username: "ttl-user", Role: meta.RoleAdmin},
			Subject: subj,
		}, nil
	}
	lookupSlug := func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error) {
		slugCalls.Add(1)
		return account.ProjectAccess{
			Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
			EffectiveRole: meta.RoleAdmin,
		}, nil
	}
	lookupID := func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error) {
		idCalls.Add(1)
		return account.ProjectAccess{
			Project:       meta.ProjectInfo{ID: 1, Slug: "default"},
			EffectiveRole: meta.RoleAdmin,
		}, nil
	}

	ctx := context.Background()
	if _, err := cache.AuthenticateSession(ctx, "lss_ttl_tok", lookupSession); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.AuthenticateScopedUserToken(ctx, "lou_ttl_tok", lookupToken); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProjectAccessBySlug(ctx, subj, "default", lookupSlug); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProjectAccessByID(ctx, subj, 1, lookupID); err != nil {
		t.Fatal(err)
	}

	// Just before 15 s: all entries must still be cache hits.
	nowVal = nowVal.Add(justBeforeTTLStep)
	sessCalls.Store(0)
	tokCalls.Store(0)
	slugCalls.Store(0)
	idCalls.Store(0)

	if _, err := cache.AuthenticateSession(ctx, "lss_ttl_tok", lookupSession); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.AuthenticateScopedUserToken(ctx, "lou_ttl_tok", lookupToken); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProjectAccessBySlug(ctx, subj, "default", lookupSlug); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProjectAccessByID(ctx, subj, 1, lookupID); err != nil {
		t.Fatal(err)
	}
	if sessCalls.Load() != 0 || tokCalls.Load() != 0 || slugCalls.Load() != 0 || idCalls.Load() != 0 {
		t.Fatalf(
			"expected cache hits just before 15s, got lookups session=%d token=%d slug=%d id=%d",
			sessCalls.Load(), tokCalls.Load(), slugCalls.Load(), idCalls.Load(),
		)
	}

	// Just after 15 s: every entry must expire and trigger a miss.
	nowVal = nowVal.Add(justPastTTLDelta)
	if _, err := cache.AuthenticateSession(ctx, "lss_ttl_tok", lookupSession); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.AuthenticateScopedUserToken(ctx, "lou_ttl_tok", lookupToken); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProjectAccessBySlug(ctx, subj, "default", lookupSlug); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProjectAccessByID(ctx, subj, 1, lookupID); err != nil {
		t.Fatal(err)
	}
	if sessCalls.Load() != 1 || tokCalls.Load() != 1 || slugCalls.Load() != 1 || idCalls.Load() != 1 {
		t.Fatalf(
			"expected cache misses just after 15s default TTL, got lookups session=%d token=%d slug=%d id=%d",
			sessCalls.Load(), tokCalls.Load(), slugCalls.Load(), idCalls.Load(),
		)
	}

	if userAuthCacheTTL != documentedTTL {
		t.Fatalf("userAuthCacheTTL = %s, want documented %s", userAuthCacheTTL, documentedTTL)
	}
}

func TestUserAuthCacheDoesNotCacheNegativeSessionResults(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var rev atomic.Uint64
	rev.Store(1)

	cache := newUserAuthCache(userAuthCacheConfig{
		revisionFn:  rev.Load,
		now:         func() time.Time { return now },
		maxSessions: 4,
	})
	ctx := context.Background()

	// Seed a valid session to ensure negative-session floods never evict it.
	if _, err := cache.AuthenticateSession(
		ctx,
		"lss_live_session",
		func(context.Context, string) (account.AuthenticatedSession, error) {
			return account.AuthenticatedSession{
				User:      account.User{ID: 1, Username: "live-user", Role: meta.RoleAdmin},
				ExpiresAt: now.Add(time.Hour),
			}, nil
		},
	); err != nil {
		t.Fatal(err)
	}

	const pendingToken = "lss_recreated_session_tok"
	var sessionExists atomic.Bool
	var lookups atomic.Int64
	lookup := func(_ context.Context, tok string) (account.AuthenticatedSession, error) {
		lookups.Add(1)
		if tok == pendingToken && sessionExists.Load() {
			return account.AuthenticatedSession{
				User:      account.User{ID: 42, Username: "created-after", Role: meta.RoleUser},
				ExpiresAt: now.Add(time.Hour),
			}, nil
		}
		return account.AuthenticatedSession{}, &account.Error{Code: account.CodeInvalidCredentials}
	}

	// Repeated lookups of an unknown/expired session must always hit authoritative lookup.
	for i := range 2 {
		if _, err := cache.AuthenticateSession(ctx, pendingToken, lookup); err == nil {
			t.Fatalf("attempt %d: unknown session unexpectedly succeeded", i+1)
		}
	}
	if lookups.Load() != 2 {
		t.Fatalf("negative session lookups = %d, want 2 (negative results must not be cached)", lookups.Load())
	}

	// Once a session with the same identifier exists, the very next request must accept it.
	sessionExists.Store(true)
	got, err := cache.AuthenticateSession(ctx, pendingToken, lookup)
	if err != nil {
		t.Fatalf("session created after negative lookup was rejected: %v", err)
	}
	if got.ID != 42 || got.Username != "created-after" {
		t.Fatalf("got user %+v, want id=42 username=created-after", got)
	}
	if lookups.Load() != 3 {
		t.Fatalf("lookups after session creation = %d, want 3", lookups.Load())
	}

	// Flooding unknown session tokens must neither cache them nor evict lss_live_session.
	for i := range 20 {
		if _, err := cache.AuthenticateSession(ctx, fmt.Sprintf("lss_unknown_%d", i), lookup); err == nil {
			t.Fatalf("unknown flood token %d unexpectedly succeeded", i)
		}
	}
	var liveLookups atomic.Int64
	if _, err := cache.AuthenticateSession(
		ctx,
		"lss_live_session",
		func(context.Context, string) (account.AuthenticatedSession, error) {
			liveLookups.Add(1)
			return account.AuthenticatedSession{}, errors.New("unexpected cache miss")
		},
	); err != nil {
		t.Fatalf("live session evicted by unknown session flood: %v", err)
	}
	if liveLookups.Load() != 0 {
		t.Fatalf("expected cache hit for live session, got %d lookups", liveLookups.Load())
	}
}
