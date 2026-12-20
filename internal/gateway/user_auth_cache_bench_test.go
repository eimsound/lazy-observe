package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/state"
	"github.com/redis/go-redis/v9"
)

type countingAccountMetadata struct {
	account.Metadata
	getUserCalls       atomic.Int64
	scopedTokenCalls   atomic.Int64
	projectBySlugCalls atomic.Int64
	getProjectCalls    atomic.Int64
	projectMemberCalls atomic.Int64
}

func (c *countingAccountMetadata) GetUser(ctx context.Context, id int) (meta.UserInfo, error) {
	c.getUserCalls.Add(1)
	return c.Metadata.GetUser(ctx, id)
}

func (c *countingAccountMetadata) AuthenticateScopedUserAPIToken(
	ctx context.Context,
	token string,
) (meta.AuthenticatedUserAPIToken, error) {
	c.scopedTokenCalls.Add(1)
	return c.Metadata.AuthenticateScopedUserAPIToken(ctx, token)
}

func (c *countingAccountMetadata) ProjectBySlug(ctx context.Context, slug string) (meta.ProjectInfo, error) {
	c.projectBySlugCalls.Add(1)
	return c.Metadata.ProjectBySlug(ctx, slug)
}

func (c *countingAccountMetadata) GetProject(ctx context.Context, id int) (*meta.Project, error) {
	c.getProjectCalls.Add(1)
	return c.Metadata.GetProject(ctx, id)
}

func (c *countingAccountMetadata) GetProjectMember(
	ctx context.Context,
	projectID, userID int,
) (meta.ProjectMemberInfo, error) {
	c.projectMemberCalls.Add(1)
	return c.Metadata.GetProjectMember(ctx, projectID, userID)
}

func (c *countingAccountMetadata) reset() {
	c.getUserCalls.Store(0)
	c.scopedTokenCalls.Store(0)
	c.projectBySlugCalls.Store(0)
	c.getProjectCalls.Store(0)
	c.projectMemberCalls.Store(0)
}

type countingSessions struct {
	account.Sessions
	authCalls atomic.Int64
}

func (c *countingSessions) Authenticate(ctx context.Context, token string, now time.Time) (int, error) {
	c.authCalls.Add(1)
	return c.Sessions.Authenticate(ctx, token, now)
}

func (c *countingSessions) AuthenticateWithExpiry(
	ctx context.Context,
	token string,
	now time.Time,
) (int, time.Time, error) {
	c.authCalls.Add(1)
	if withExpiry, ok := c.Sessions.(interface {
		AuthenticateWithExpiry(context.Context, string, time.Time) (int, time.Time, error)
	}); ok {
		return withExpiry.AuthenticateWithExpiry(ctx, token, now)
	}
	userID, err := c.Sessions.Authenticate(ctx, token, now)
	return userID, time.Time{}, err
}

type countingAuthRevisionStore struct {
	*meta.Store
	authRevCalls atomic.Int64
}

func (c *countingAuthRevisionStore) AuthRevision(ctx context.Context) (uint64, error) {
	c.authRevCalls.Add(1)
	return c.Store.AuthRevision(ctx)
}

func TestAuthHotPathLookupCountsPerRequest(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()

	proj, err := store.CreateProject(ctx, "Bench Project", "bench-proj")
	if err != nil {
		t.Fatal(err)
	}
	adminUser, err := store.CreateUser(ctx, "bench-admin", "password-123", meta.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	memberUser, err := store.CreateUser(ctx, "bench-member", "password-123", meta.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertProjectMember(ctx, proj.ID, memberUser.ID, meta.ProjectRoleMember); err != nil {
		t.Fatal(err)
	}
	_, adminLOU, err := store.CreateUserAPIToken(ctx, adminUser.ID, "admin-lou")
	if err != nil {
		t.Fatal(err)
	}
	_, memberLOU, err := store.CreateUserAPIToken(ctx, memberUser.ID, "member-lou")
	if err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	defer upstream.Close()

	runScenario := func(t *testing.T, name string, useRedis bool) {
		t.Helper()
		metaCounter := &countingAccountMetadata{Metadata: store}
		var rawSessions account.Sessions
		var inv state.AuthInvalidator
		if useRedis {
			mr := miniredis.RunT(t)
			rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = rc.Close() })
			rs := state.NewRedis(rc, "bench-counts")
			rawSessions = account.NewStateSessions(rs)
			inv = rs
		} else {
			rawSessions = account.NewMetadataSessions(store)
		}
		sessCounter := &countingSessions{Sessions: rawSessions}
		revStore := &countingAuthRevisionStore{Store: store}
		acct := account.New(metaCounter, sessCounter, account.Options{LoginFailureDelay: noLoginFailureDelay})
		gw := newMetadataTestGateway(store, Config{
			Store:           revStore,
			Tokens:          revStore,
			Account:         acct,
			AuthInvalidator: inv,
			Metrics:         upstream.URL,
		})
		t.Cleanup(func() { _ = gw.Shutdown() })
		if inv != nil {
			waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if err := gw.waitAuthInvalidationReady(waitCtx); err != nil {
				t.Fatalf("waitAuthInvalidationReady: %v", err)
			}
		}

		now := time.Now().UTC()
		adminSess, err := rawSessions.Create(ctx, adminUser.ID, now, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		memberSess, err := rawSessions.Create(ctx, memberUser.ID, now, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}

		doReq := func(cookie, bearer string) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/query?query=up", nil)
			req.Header.Set("X-LO-Project", proj.Slug)
			if cookie != "" {
				req.AddCookie(&http.Cookie{Name: "lo_session", Value: cookie})
			}
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
			resp, err := gw.App().Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("%s status=%d", name, resp.StatusCode)
			}
		}

		for _, tc := range []struct {
			label  string
			cookie string
			bearer string
		}{
			{"lss_admin", adminSess, ""},
			{"lss_member", memberSess, ""},
			{"lou_admin", "", adminLOU},
			{"lou_member", "", memberLOU},
		} {
			// Warm request
			doReq(tc.cookie, tc.bearer)
			metaCounter.reset()
			sessCounter.authCalls.Store(0)
			revStore.authRevCalls.Store(0)
			// 10 steady-state requests
			const n = 10
			for range n {
				doReq(tc.cookie, tc.bearer)
			}
			gotSess := sessCounter.authCalls.Load()
			gotUser := metaCounter.getUserCalls.Load()
			gotToken := metaCounter.scopedTokenCalls.Load()
			gotSlug := metaCounter.projectBySlugCalls.Load()
			gotMember := metaCounter.projectMemberCalls.Load()
			gotRev := revStore.authRevCalls.Load()
			t.Logf(
				"%s/%s (over %d steady requests): authRev=%d sessionAuth=%d getUser=%d scopedToken=%d projectBySlug=%d projectMember=%d",
				name,
				tc.label,
				n,
				gotRev,
				gotSess,
				gotUser,
				gotToken,
				gotSlug,
				gotMember,
			)
			if gotSess != 0 || gotUser != 0 || gotToken != 0 || gotSlug != 0 || gotMember != 0 {
				t.Fatalf(
					"%s/%s expected 0 steady-state lookups after warm-up, got session=%d user=%d token=%d slug=%d member=%d",
					name,
					tc.label,
					gotSess,
					gotUser,
					gotToken,
					gotSlug,
					gotMember,
				)
			}
			wantRev := int64(n)
			if useRedis {
				wantRev = 0
			}
			if gotRev != wantRev {
				t.Fatalf("%s/%s authRevCalls=%d want=%d", name, tc.label, gotRev, wantRev)
			}
		}
	}

	t.Run("sqlite", func(t *testing.T) { runScenario(t, "sqlite", false) })
	t.Run("redis_ha", func(t *testing.T) { runScenario(t, "redis_ha", true) })
}

func BenchmarkGatewayProjectScopedAuth(b *testing.B) {
	ctx := context.Background()
	runDialect := func(b *testing.B, dialectName string, openStore func(*testing.B) *meta.Store) {
		store := openStore(b)
		proj, err := store.CreateProject(ctx, "Bench Project", "bench-proj")
		if err != nil {
			b.Fatal(err)
		}
		adminUser, err := store.CreateUser(ctx, "bench-admin", "password-123", meta.RoleAdmin)
		if err != nil {
			b.Fatal(err)
		}
		memberUser, err := store.CreateUser(ctx, "bench-member", "password-123", meta.RoleUser)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := store.UpsertProjectMember(ctx, proj.ID, memberUser.ID, meta.ProjectRoleMember); err != nil {
			b.Fatal(err)
		}
		_, memberLOU, err := store.CreateUserAPIToken(ctx, memberUser.ID, "member-lou")
		if err != nil {
			b.Fatal(err)
		}
		now := time.Now().UTC()
		metaSessions := account.NewMetadataSessions(store)
		adminSess, err := metaSessions.Create(ctx, adminUser.ID, now, now.Add(time.Hour))
		if err != nil {
			b.Fatal(err)
		}
		memberSess, err := metaSessions.Create(ctx, memberUser.ID, now, now.Add(time.Hour))
		if err != nil {
			b.Fatal(err)
		}

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		}))
		b.Cleanup(upstream.Close)

		mr := miniredis.RunT(b)
		rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		b.Cleanup(func() { _ = rc.Close() })
		rs := state.NewRedis(rc, "bench-ha-"+dialectName)
		redisSessions := account.NewStateSessions(rs)
		adminRedisSess, err := redisSessions.Create(ctx, adminUser.ID, now, now.Add(time.Hour))
		if err != nil {
			b.Fatal(err)
		}
		memberRedisSess, err := redisSessions.Create(ctx, memberUser.ID, now, now.Add(time.Hour))
		if err != nil {
			b.Fatal(err)
		}

		// Mode 1: uncached baseline (userAuth disabled)
		gwUncached := newMetadataTestGateway(store, Config{
			Store:   store,
			Tokens:  store,
			Metrics: upstream.URL,
		})
		gwUncached.userAuth = nil
		b.Cleanup(func() { _ = gwUncached.Shutdown() })

		// Mode 2: cached without Redis (1 indexed AuthRevision read per request)
		gwCachedDBRev := newMetadataTestGateway(store, Config{
			Store:   store,
			Tokens:  store,
			Metrics: upstream.URL,
		})
		b.Cleanup(func() { _ = gwCachedDBRev.Shutdown() })

		// Mode 3: cached with Redis HA (0 DB queries per hit)
		acctHA := account.New(store, redisSessions, account.Options{LoginFailureDelay: noLoginFailureDelay})
		gwCachedHA := newMetadataTestGateway(store, Config{
			Store:           store,
			Tokens:          store,
			Account:         acctHA,
			AuthInvalidator: rs,
			Metrics:         upstream.URL,
		})
		b.Cleanup(func() { _ = gwCachedHA.Shutdown() })
		wCtx, wCancel := context.WithTimeout(ctx, 2*time.Second)
		defer wCancel()
		if err := gwCachedHA.waitAuthInvalidationReady(wCtx); err != nil {
			b.Fatal(err)
		}

		type benchCase struct {
			name   string
			gw     *Gateway
			cookie string
			bearer string
		}
		cases := []benchCase{
			{"uncached/admin_session", gwUncached, adminSess, ""},
			{"uncached/member_session", gwUncached, memberSess, ""},
			{"uncached/lou_member", gwUncached, "", memberLOU},
			{"cached_no_redis/admin_session", gwCachedDBRev, adminSess, ""},
			{"cached_no_redis/member_session", gwCachedDBRev, memberSess, ""},
			{"cached_no_redis/lou_member", gwCachedDBRev, "", memberLOU},
			{"cached_redis_ha/admin_session", gwCachedHA, adminRedisSess, ""},
			{"cached_redis_ha/member_session", gwCachedHA, memberRedisSess, ""},
			{"cached_redis_ha/lou_member", gwCachedHA, "", memberLOU},
		}
		for _, tc := range cases {
			b.Run(dialectName+"/"+tc.name, func(b *testing.B) {
				app := tc.gw.App()
				do := func() {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/query?query=up", nil)
					req.Header.Set("X-LO-Project", proj.Slug)
					if tc.cookie != "" {
						req.AddCookie(&http.Cookie{Name: "lo_session", Value: tc.cookie})
					}
					if tc.bearer != "" {
						req.Header.Set("Authorization", "Bearer "+tc.bearer)
					}
					resp, err := app.Test(req)
					if err != nil || resp.StatusCode != http.StatusOK {
						b.Fatalf("status=%v err=%v", resp, err)
					}
					_ = resp.Body.Close()
				}
				do() // warm
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					do()
				}
			})
		}
	}

	runDialect(b, "sqlite", func(b *testing.B) *meta.Store {
		s, err := meta.OpenStore(ctx, filepath.Join(b.TempDir(), "bench-meta.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = s.Close() })
		return s
	})

	if os.Getenv("LO_TEST_PG") == "1" {
		runDialect(b, "postgres", func(b *testing.B) *meta.Store {
			dbURL := startEmbeddedPostgresE2E(b)
			s, err := meta.OpenStore(ctx, dbURL)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			return s
		})
	}
}
