package state

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestMemoryContracts(t *testing.T) {
	now := time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC)
	testSessionContract(t, newMemorySessionStore(func() time.Time { return now }))
	testLimiterContract(t, newMemoryLimiter(func() time.Time { return now }), func() { now = now.Add(time.Minute) })
}

func TestRedisContractsAndCrossReplicaSharing(t *testing.T) {
	server := miniredis.RunT(t)
	clientA := redis.NewClient(&redis.Options{Addr: server.Addr()})
	clientB := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = clientA.Close(); _ = clientB.Close() })
	replicaA := NewRedis(clientA, "contract")
	replicaB := NewRedis(clientB, "contract")
	testSessionContract(t, NewRedis(clientA, "session-contract"))
	testLimiterContract(t, NewRedis(clientA, "limiter-contract"), func() { server.FastForward(time.Minute) })

	expires := time.Now().Add(time.Hour)
	session := Session{Token: "shared", UserID: 7, ExpiresAt: expires}
	if err := replicaA.Create(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	got, err := replicaB.Get(context.Background(), session.Token)
	if err != nil || got.UserID != session.UserID {
		t.Fatalf("cross-replica session=%#v err=%v", got, err)
	}
	if err := replicaB.Delete(context.Background(), session.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := replicaA.Get(context.Background(), session.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session error=%v", err)
	}

	const attempts, limit = 100, 25
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			replica := replicaA
			if i%2 == 1 {
				replica = replicaB
			}
			ok, allowErr := replica.Allow(context.Background(), "atomic", limit, time.Minute)
			if allowErr != nil {
				t.Errorf("Allow: %v", allowErr)
			} else if ok {
				allowed.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if got := allowed.Load(); got != limit {
		t.Fatalf("allowed=%d want=%d", got, limit)
	}
}

func testSessionContract(t *testing.T, store SessionStore) {
	t.Helper()
	ctx := context.Background()
	session := Session{
		Token:     "token",
		UserID:    1,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := store.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Get(ctx, session.Token); err != nil || got.UserID != session.UserID {
		t.Fatalf("Get=%#v err=%v", got, err)
	}
	if err := store.Touch(ctx, session.Token, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, session.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, session.Token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete error=%v", err)
	}
}

func testLimiterContract(t *testing.T, limiter Limiter, advance func()) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		allowed, err := limiter.Allow(ctx, "key", 2, time.Minute)
		if err != nil || allowed != (i < 2) {
			t.Fatalf("attempt %d allowed=%v err=%v", i, allowed, err)
		}
	}
	advance()
	allowed, err := limiter.Allow(ctx, "key", 2, time.Minute)
	if err != nil || !allowed {
		t.Fatalf("reset allowed=%v err=%v", allowed, err)
	}
}

func TestMemorySessionManagementAndLoginGate(t *testing.T) {
	now := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	store := newMemorySessionStore(func() time.Time { return now })
	_ = store.Create(context.Background(), Session{Token: "a", UserID: 1, ExpiresAt: now.Add(time.Hour)})
	_ = store.Create(context.Background(), Session{Token: "b", UserID: 1, ExpiresAt: now.Add(time.Hour)})
	_ = store.Create(context.Background(), Session{Token: "c", UserID: 2, ExpiresAt: now.Add(time.Hour)})

	lister := store
	refs, err := lister.ListByUser(context.Background(), 1, "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("user 1 session count = %d, want 2", len(refs))
	}
	for _, ref := range refs {
		if ref.Current != (ref.ID == sessionRefID("a")) {
			t.Fatalf("current flag wrong: %#v", ref)
		}
	}
	if err := lister.DeleteByRef(context.Background(), 1, sessionRefID("b")); err != nil {
		t.Fatal(err)
	}
	if err := lister.DeleteByRef(context.Background(), 1, sessionRefID("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete err=%v", err)
	}
	if err := lister.DeleteByRef(context.Background(), 2, sessionRefID("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-user delete err=%v", err)
	}
	if err := lister.DeleteOtherByUser(context.Background(), 1, "a"); err != nil {
		t.Fatal(err)
	}
	refs, _ = lister.ListByUser(context.Background(), 1, "a")
	if len(refs) != 1 || !refs[0].Current {
		t.Fatalf("sessions after sweep: %#v", refs)
	}

	gate := NewMemoryLoginGateWithClock(func() time.Time { return now })
	for i := 0; i < 3; i++ {
		locked, err := gate.ConsumeFailure(context.Background(), "acct", 3, time.Minute, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if locked != (i == 2) {
			t.Fatalf("failure %d locked=%v", i+1, locked)
		}
	}
	locked, err := gate.Locked(context.Background(), "acct")
	if err != nil || !locked {
		t.Fatalf("expected locked, got %v err=%v", locked, err)
	}
	if err := gate.Clear(context.Background(), "acct"); err != nil {
		t.Fatal(err)
	}
	locked, _ = gate.Locked(context.Background(), "acct")
	if locked {
		t.Fatal("lock not cleared")
	}
}

func TestRedisSessionManagementAndLoginGate(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	store := NewRedis(client, "lo-test")
	now := time.Now()
	_ = store.Create(
		context.Background(),
		Session{Token: "r-a", UserID: 7, ExpiresAt: now.Add(time.Hour), CreatedAt: now},
	)
	_ = store.Create(
		context.Background(),
		Session{Token: "r-b", UserID: 7, ExpiresAt: now.Add(time.Hour), CreatedAt: now},
	)
	lister := store
	refs, err := lister.ListByUser(context.Background(), 7, "r-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 {
		t.Fatalf("redis session count = %d, want 2", len(refs))
	}
	if err := lister.DeleteByRef(context.Background(), 7, sessionRefID("r-b")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(context.Background(), "r-b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("redis session not deleted: %v", err)
	}
	if err := lister.DeleteOtherByUser(context.Background(), 7, "r-a"); err != nil {
		t.Fatal(err)
	}
	refs, _ = lister.ListByUser(context.Background(), 7, "r-a")
	if len(refs) != 1 {
		t.Fatalf("redis sessions after sweep: %#v", refs)
	}
	if err := store.Delete(context.Background(), "r-a"); err != nil {
		t.Fatal(err)
	}
	refs, _ = lister.ListByUser(context.Background(), 7, "")
	if len(refs) != 0 {
		t.Fatalf("redis index not cleaned: %#v", refs)
	}

	gate := LoginGate(store)
	for i := 0; i < 3; i++ {
		locked, err := gate.ConsumeFailure(context.Background(), "acct", 3, time.Minute, time.Hour)
		if err != nil || locked != (i == 2) {
			t.Fatalf("redis failure %d locked=%v err=%v", i+1, locked, err)
		}
	}
	locked, err := gate.Locked(context.Background(), "acct")
	if err != nil || !locked {
		t.Fatalf("redis expected locked, got %v err=%v", locked, err)
	}
	if err := gate.Clear(context.Background(), "acct"); err != nil {
		t.Fatal(err)
	}
	locked, _ = gate.Locked(context.Background(), "acct")
	if locked {
		t.Fatal("redis lock not cleared")
	}
}

// Redis holds shared sessions in HA mode; a dump of it must not yield usable
// session tokens, so keys and per-user index members use the token digest.
func TestRedisSessionsStoreTokenDigests(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := NewRedis(client, "digest")
	const token = "plaintext-session-token-value"
	if err := store.Create(
		context.Background(),
		Session{Token: token, UserID: 9, ExpiresAt: time.Now().Add(time.Hour)},
	); err != nil {
		t.Fatal(err)
	}
	for _, key := range server.Keys() {
		if strings.Contains(key, token) {
			t.Fatalf("redis key %q contains the session token", key)
		}
		if members, err := server.Members(key); err == nil {
			for _, member := range members {
				if strings.Contains(member, token) {
					t.Fatalf("redis set %q member contains the session token", key)
				}
			}
		}
	}
	if got, err := store.Get(context.Background(), token); err != nil || got.UserID != 9 {
		t.Fatalf("session=%+v err=%v", got, err)
	}
	refs, err := store.ListByUser(context.Background(), 9, token)
	if err != nil || len(refs) != 1 || !refs[0].Current || refs[0].ID != sessionRefID(token) {
		t.Fatalf("refs=%+v err=%v", refs, err)
	}
}

func TestMemoryLimiterBoundsCapacityAndReclaimsExpired(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	limiter := newMemoryLimiterWithMax(func() time.Time { return now }, 4)
	ctx := context.Background()

	for i := range 10 {
		if _, err := limiter.Allow(ctx, fmt.Sprintf("ip-%d", i), 5, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(limiter.limits); got != 4 {
		t.Fatalf("limiter map size = %d, want bounded 4", got)
	}

	now = now.Add(2 * time.Minute)
	if _, err := limiter.Allow(ctx, "fresh", 5, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := len(limiter.limits); got != 1 {
		t.Fatalf("expired limiter entries were not reclaimed: size = %d, want 1", got)
	}
}

func TestMemoryLoginGateBoundsCapacityPreservesLocksAndReclaimsExpired(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	gate := newMemoryLoginGateWithMax(func() time.Time { return now }, 4)
	ctx := context.Background()

	for range 3 {
		if _, err := gate.ConsumeFailure(ctx, "admin", 3, 15*time.Minute, 15*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 12 {
		if _, err := gate.ConsumeFailure(
			ctx,
			fmt.Sprintf("probe-%d", i),
			5,
			15*time.Minute,
			15*time.Minute,
		); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(gate.entries); got != 4 {
		t.Fatalf("login gate map size = %d, want bounded 4", got)
	}
	locked, err := gate.Locked(ctx, "admin")
	if err != nil || !locked {
		t.Fatalf("active lockout was evicted by unlocked probes: locked=%v err=%v", locked, err)
	}

	now = now.Add(20 * time.Minute)
	if _, err := gate.ConsumeFailure(ctx, "after-expiry", 5, 15*time.Minute, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := len(gate.entries); got != 1 {
		t.Fatalf("expired login gate entries were not reclaimed: size = %d, want 1", got)
	}
}

func TestRedisAuthInvalidatorPublishSubscribeSubSecond(t *testing.T) {
	server := miniredis.RunT(t)
	clientA := redis.NewClient(&redis.Options{Addr: server.Addr()})
	clientB := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = clientA.Close(); _ = clientB.Close() })

	replicaA := NewRedis(clientA, "auth-inv-test")
	replicaB := NewRedis(clientB, "auth-inv-test")

	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan struct{})
	invalidated := make(chan struct{}, 4)
	done := make(chan error, 1)
	go func() {
		done <- replicaB.Subscribe(
			subCtx,
			func() { close(ready) },
			func() { invalidated <- struct{}{} },
		)
	}()

	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Redis auth invalidator subscription")
	}

	started := time.Now()
	if err := replicaA.Publish(context.Background()); err != nil {
		t.Fatalf("Publish failed: %v", err)
	}
	select {
	case <-invalidated:
		if elapsed := time.Since(started); elapsed >= time.Second {
			t.Fatalf("invalidation latency = %s, want sub-second", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for cross-replica auth invalidation")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Subscribe exit err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Subscribe did not exit after cancellation")
	}
}

func TestRedisSubscribeReconnectFlushesCacheOnceReadyOnlyFiresOnce(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{
		Addr:         server.Addr(),
		MaxRetries:   1,
		DialTimeout:  100 * time.Millisecond,
		ReadTimeout:  100 * time.Millisecond,
		WriteTimeout: 100 * time.Millisecond,
	})
	t.Cleanup(func() { _ = client.Close() })

	store := NewRedis(client, "reconnect-test")
	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var readyCount atomic.Int32
	invalidated := make(chan struct{}, 8)
	done := make(chan error, 1)
	go func() {
		done <- store.Subscribe(
			subCtx,
			func() { readyCount.Add(1) },
			func() { invalidated <- struct{}{} },
		)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for readyCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := readyCount.Load(); got != 1 {
		t.Fatalf("initial readyCount = %d, want 1", got)
	}

	// Simulate Redis drop and restart: Subscribe must reconnect, flush local caches
	// via onInvalidate, and not invoke onReady a second time.
	server.Close()
	time.Sleep(120 * time.Millisecond)
	if err := server.Restart(); err != nil {
		t.Fatalf("miniredis Restart: %v", err)
	}

	select {
	case <-invalidated:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect cache invalidation callback")
	}
	if got := readyCount.Load(); got != 1 {
		t.Fatalf("readyCount after reconnect = %d, want 1", got)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Subscribe exit err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Subscribe did not exit after cancellation")
	}
}

func TestRedisTouchExpiredAndListByUserPrunesCorruptAndExpiredEntries(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	store := NewRedis(client, "edge-test")
	ctx := context.Background()
	now := time.Now()

	// Touch on missing session returns ErrNotFound and does not create a key.
	if err := store.Touch(ctx, "missing-token", now.Add(time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Touch missing err = %v, want ErrNotFound", err)
	}
	// Touch with past expiry fails closed.
	if err := store.Touch(ctx, "missing-token", now.Add(-time.Minute)); err == nil {
		t.Fatal("Touch with past expiry unexpectedly succeeded")
	}

	if err := store.Create(ctx, Session{
		Token:     "valid-token",
		UserID:    42,
		CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Inject a stale index member (expired key) and a corrupt JSON session payload.
	staleDigest := tokenDigest("expired-token")
	corruptDigest := tokenDigest("corrupt-token")
	if err := client.SAdd(ctx, store.userSessionsKey(42), staleDigest, corruptDigest).Err(); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, store.sessionKey(corruptDigest), "{not-json", time.Hour).Err(); err != nil {
		t.Fatal(err)
	}

	refs, err := store.ListByUser(ctx, 42, "valid-token")
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(refs) != 1 || !refs[0].Current {
		t.Fatalf("ListByUser refs = %#v, want 1 current valid session", refs)
	}

	members, err := client.SMembers(ctx, store.userSessionsKey(42)).Result()
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 1 || members[0] != tokenDigest("valid-token") {
		t.Fatalf("stale/corrupt digests were not pruned from user_sessions set: %#v", members)
	}
}
