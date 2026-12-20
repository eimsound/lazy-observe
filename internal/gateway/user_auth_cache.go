package gateway

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/selfmetrics"
)

const (
	// userAuthCacheTTL bounds local caching of verified sessions, lou_ user API
	// tokens, and project-access decisions as a second line of defense behind
	// local revision and HA Redis invalidation. It is strictly shorter than
	// tokenCacheTTL (30s) so revocation bounds are never weaker than ingest tokens.
	userAuthCacheTTL time.Duration = 15 * time.Second

	// Bounded entry capacities for each partition of userAuthCache.
	userAuthCacheMaxSessions      int = 4096
	userAuthCacheMaxTokens        int = 4096
	userAuthCacheMaxProjectAccess int = 8192

	// boundedCacheEvictScanLimit bounds tail expiry reclamation per insert so
	// eviction on a full partition is O(1) under the write lock instead of
	// walking the entire 4096/8192-entry list on every steady-state miss.
	boundedCacheEvictScanLimit int = 16
)

type sessionWithExpiryAuthenticator interface {
	AuthenticateSessionWithExpiry(context.Context, string) (account.AuthenticatedSession, error)
}

type cacheEntry[K comparable, V any] struct {
	key       K
	value     V
	expiresAt time.Time
}

// boundedTTLCache is a fixed-capacity map with expiry reclamation and FIFO
// eviction. Reads (get) do not mutate list order so callers may run cache hits
// under a shared sync.RWMutex.RLock.
type boundedTTLCache[K comparable, V any] struct {
	entries    map[K]*list.Element
	order      *list.List
	maxEntries int
}

func newBoundedTTLCache[K comparable, V any](maxEntries int) *boundedTTLCache[K, V] {
	return &boundedTTLCache[K, V]{
		entries:    make(map[K]*list.Element),
		order:      list.New(),
		maxEntries: maxEntries,
	}
}

func (c *boundedTTLCache[K, V]) get(key K, now time.Time) (V, bool) {
	var zero V
	elem, ok := c.entries[key]
	if !ok {
		return zero, false
	}
	entry := elem.Value.(*cacheEntry[K, V])
	if !now.Before(entry.expiresAt) {
		return zero, false
	}
	return entry.value, true
}

func (c *boundedTTLCache[K, V]) put(key K, value V, expiresAt, now time.Time) {
	if c.maxEntries <= 0 || !now.Before(expiresAt) {
		return
	}
	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*cacheEntry[K, V])
		entry.value = value
		entry.expiresAt = expiresAt
		c.order.MoveToFront(elem)
		return
	}
	if len(c.entries) >= c.maxEntries {
		c.reclaimExpiredTail(now, boundedCacheEvictScanLimit)
	}
	for len(c.entries) >= c.maxEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeElement(back)
	}
	entry := &cacheEntry[K, V]{key: key, value: value, expiresAt: expiresAt}
	c.entries[key] = c.order.PushFront(entry)
}

func (c *boundedTTLCache[K, V]) reclaimExpiredTail(now time.Time, maxSteps int) {
	for elem, steps := c.order.Back(), 0; elem != nil && steps < maxSteps; steps++ {
		prev := elem.Prev()
		entry := elem.Value.(*cacheEntry[K, V])
		if !now.Before(entry.expiresAt) {
			c.removeElement(elem)
		}
		elem = prev
	}
}

func (c *boundedTTLCache[K, V]) removeElement(elem *list.Element) {
	entry := elem.Value.(*cacheEntry[K, V])
	delete(c.entries, entry.key)
	c.order.Remove(elem)
}

func (c *boundedTTLCache[K, V]) clear() {
	clear(c.entries)
	c.order.Init()
}

func (c *boundedTTLCache[K, V]) len() int {
	return len(c.entries)
}

type cachedScopedUserToken struct {
	user    meta.UserInfo
	subject account.AccessSubject
}

type projectSlugCacheKey struct {
	userID        int
	globalRole    string
	tokenScope    string
	tokenProjects [32]byte
	slug          string
}

type projectIDCacheKey struct {
	userID        int
	globalRole    string
	tokenScope    string
	tokenProjects [32]byte
	projectID     int
}

type userAuthCacheConfig struct {
	revisionFn          func() uint64
	dbRevisionFn        func(context.Context) (uint64, error)
	requireRemoteHealth bool
	now                 func() time.Time
	ttl                 time.Duration
	maxSessions         int
	maxTokens           int
	maxProjectAccess    int
	metrics             *selfmetrics.Registry
}

type authRequestDBRevKey struct{}

type authRequestDBRev struct {
	loaded bool
	ok     bool
	rev    uint64
}

// userAuthCache is a per-process, bounded-memory, short-TTL cache for verified
// browser sessions (lss_), scoped user API tokens (lou_), and project-access
// resolutions.
//
// Invalidation guarantees:
//   - Without Redis (no remote invalidation channel): every auth-affecting
//     metadata write bumps a monotonic counter in auth_cache_state inside the
//     same database transaction. A cache hit is valid only when the database
//     revision still matches the revision under which the entry was filled (one
//     indexed single-row read per request via BeginRequest), so external
//     processes such as `lazy-observe admin reset-password` take effect on the
//     very next request.
//   - HA (Redis enabled): zero-query hit path invalidated across replicas via
//     Redis Pub/Sub and periodic revision checks; if the Redis subscription is
//     not yet ready or drops, healthy flips to false, cached entries are
//     flushed, and lookups fail closed to the authoritative database until the
//     subscription recovers.
//   - Session entries are additionally clamped to the session's absolute
//     ExpiresAt timestamp, and negative/error outcomes are never cached.
type userAuthCache struct {
	revisionFn     func() uint64
	dbRevisionFn   func(context.Context) (uint64, error)
	now            func() time.Time
	ttl            time.Duration
	metrics        *selfmetrics.Registry
	remoteRevision atomic.Uint64
	healthy        atomic.Bool

	mu            sync.RWMutex
	revision      uint64
	dbRevision    uint64
	dbRevisionSet bool
	sessions      *boundedTTLCache[[32]byte, meta.UserInfo]
	userTokens    *boundedTTLCache[[32]byte, cachedScopedUserToken]
	projectBySlug *boundedTTLCache[projectSlugCacheKey, account.ProjectAccess]
	projectByID   *boundedTTLCache[projectIDCacheKey, account.ProjectAccess]
}

func newUserAuthCache(cfg userAuthCacheConfig) *userAuthCache {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.ttl <= 0 {
		cfg.ttl = userAuthCacheTTL
	}
	if cfg.maxSessions <= 0 {
		cfg.maxSessions = userAuthCacheMaxSessions
	}
	if cfg.maxTokens <= 0 {
		cfg.maxTokens = userAuthCacheMaxTokens
	}
	if cfg.maxProjectAccess <= 0 {
		cfg.maxProjectAccess = userAuthCacheMaxProjectAccess
	}
	c := &userAuthCache{
		revisionFn:    cfg.revisionFn,
		dbRevisionFn:  cfg.dbRevisionFn,
		now:           cfg.now,
		ttl:           cfg.ttl,
		metrics:       cfg.metrics,
		sessions:      newBoundedTTLCache[[32]byte, meta.UserInfo](cfg.maxSessions),
		userTokens:    newBoundedTTLCache[[32]byte, cachedScopedUserToken](cfg.maxTokens),
		projectBySlug: newBoundedTTLCache[projectSlugCacheKey, account.ProjectAccess](cfg.maxProjectAccess),
		projectByID:   newBoundedTTLCache[projectIDCacheKey, account.ProjectAccess](cfg.maxProjectAccess),
	}
	c.revision = c.currentRevision()
	c.healthy.Store(!cfg.requireRemoteHealth)
	return c
}

// BeginRequest attaches a request-scoped revision slot so session/token
// authentication and project-access resolution share a single indexed
// auth_cache_state read per request when Redis is disabled.
func (c *userAuthCache) BeginRequest(ctx context.Context) context.Context {
	if c == nil || c.dbRevisionFn == nil {
		return ctx
	}
	return context.WithValue(ctx, authRequestDBRevKey{}, &authRequestDBRev{})
}

func (c *userAuthCache) readRequestDBRevision(ctx context.Context) (uint64, bool) {
	if c.dbRevisionFn == nil {
		return 0, true
	}
	if slot, ok := ctx.Value(authRequestDBRevKey{}).(*authRequestDBRev); ok && slot != nil {
		if slot.loaded {
			return slot.rev, slot.ok
		}
		rev, err := c.dbRevisionFn(ctx)
		slot.loaded = true
		slot.ok = err == nil
		slot.rev = rev
		return rev, slot.ok
	}
	rev, err := c.dbRevisionFn(ctx)
	if err != nil {
		return 0, false
	}
	return rev, true
}

func (c *userAuthCache) readLiveDBRevision(ctx context.Context) (uint64, bool) {
	if c.dbRevisionFn == nil {
		return 0, true
	}
	rev, err := c.dbRevisionFn(ctx)
	if err != nil {
		return 0, false
	}
	if slot, ok := ctx.Value(authRequestDBRevKey{}).(*authRequestDBRev); ok && slot != nil &&
		(!slot.loaded || rev > slot.rev) {
		slot.loaded = true
		slot.ok = true
		slot.rev = rev
	}
	return rev, true
}

func (c *userAuthCache) canServeHitLocked(revBefore, dbRevBefore uint64) bool {
	if revBefore != c.revision {
		return false
	}
	if c.dbRevisionFn != nil && (!c.dbRevisionSet || dbRevBefore != c.dbRevision) {
		return false
	}
	return true
}

func (c *userAuthCache) prepareStoreLocked(revBefore, dbRevBefore, latestDBRev uint64, latestDBOK bool) bool {
	latest := c.currentRevision()
	staleLocal := latest != c.revision
	staleDB := c.dbRevisionFn != nil && latestDBOK && c.dbRevisionSet && latestDBRev != c.dbRevision
	if staleLocal || staleDB {
		c.clearLocked()
		c.revision = latest
		if c.dbRevisionFn != nil && latestDBOK {
			c.dbRevision = latestDBRev
			c.dbRevisionSet = true
		}
		c.metrics.ObserveAuthCacheInvalidation()
	} else if c.dbRevisionFn != nil && latestDBOK && !c.dbRevisionSet {
		c.dbRevision = latestDBRev
		c.dbRevisionSet = true
	}
	if !c.healthy.Load() || latest != revBefore {
		return false
	}
	if c.dbRevisionFn != nil && (!latestDBOK || latestDBRev != dbRevBefore) {
		return false
	}
	return true
}

func (c *userAuthCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *userAuthCache) currentRevision() uint64 {
	var local uint64
	if c.revisionFn != nil {
		local = c.revisionFn()
	}
	return local + c.remoteRevision.Load()
}

func (c *userAuthCache) clearLocked() {
	c.sessions.clear()
	c.userTokens.clear()
	c.projectBySlug.clear()
	c.projectByID.clear()
}

// Invalidate advances the remote invalidation epoch and clears all cached
// entries immediately so in-flight lookups started before the mutation cannot
// repopulate stale state.
func (c *userAuthCache) Invalidate() {
	c.remoteRevision.Add(1)
	c.mu.Lock()
	c.clearLocked()
	c.revision = c.currentRevision()
	c.mu.Unlock()
	c.metrics.ObserveAuthCacheInvalidation()
}

// SetHealthy toggles whether the cache may serve hits. Transitioning to
// unhealthy flushes all entries immediately and causes subsequent lookups to
// bypass the cache (fail closed to authoritative storage). Transitioning back
// to healthy flushes again before re-enabling caching.
func (c *userAuthCache) SetHealthy(healthy bool) {
	if !healthy {
		c.healthy.Store(false)
		c.remoteRevision.Add(1)
		c.mu.Lock()
		c.clearLocked()
		c.revision = c.currentRevision()
		c.mu.Unlock()
		c.metrics.ObserveAuthCacheInvalidation()
		return
	}
	c.remoteRevision.Add(1)
	c.mu.Lock()
	c.clearLocked()
	c.revision = c.currentRevision()
	c.mu.Unlock()
	c.healthy.Store(true)
}

func (c *userAuthCache) AuthenticateSession(
	ctx context.Context,
	token string,
	lookup func(context.Context, string) (account.AuthenticatedSession, error),
) (meta.UserInfo, error) {
	if !c.healthy.Load() {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheSession, selfmetrics.AuthCacheBypass)
		sess, err := lookup(ctx, token)
		if err != nil {
			return meta.UserInfo{}, err
		}
		return accountUserInfo(sess.User), nil
	}

	key := credentialCacheKey(token)
	now := c.clock()
	revBefore := c.currentRevision()
	dbRevBefore, dbOK := c.readRequestDBRevision(ctx)
	if !dbOK {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheSession, selfmetrics.AuthCacheBypass)
		sess, err := lookup(ctx, token)
		if err != nil {
			return meta.UserInfo{}, err
		}
		return accountUserInfo(sess.User), nil
	}

	c.mu.RLock()
	if c.canServeHitLocked(revBefore, dbRevBefore) {
		if cached, ok := c.sessions.get(key, now); ok {
			out := cloneUserInfo(cached)
			c.mu.RUnlock()
			c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheSession, selfmetrics.AuthCacheHit)
			return out, nil
		}
	}
	c.mu.RUnlock()

	c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheSession, selfmetrics.AuthCacheMiss)
	sess, err := lookup(ctx, token)
	if err != nil {
		return meta.UserInfo{}, err
	}
	user := accountUserInfo(sess.User)
	if sess.ExpiresAt.IsZero() {
		return user, nil
	}

	latestDBRev, latestDBOK := c.readLiveDBRevision(ctx)
	c.mu.Lock()
	if c.prepareStoreLocked(revBefore, dbRevBefore, latestDBRev, latestDBOK) {
		storeNow := c.clock()
		expiresAt := storeNow.Add(c.ttl)
		if sess.ExpiresAt.Before(expiresAt) {
			expiresAt = sess.ExpiresAt
		}
		c.sessions.put(key, cloneUserInfo(user), expiresAt, storeNow)
	}
	c.mu.Unlock()
	return user, nil
}

func (c *userAuthCache) AuthenticateScopedUserToken(
	ctx context.Context,
	token string,
	lookup func(context.Context, string) (account.AuthenticatedToken, error),
) (meta.UserInfo, account.AccessSubject, error) {
	if !c.healthy.Load() {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheUserToken, selfmetrics.AuthCacheBypass)
		authTok, err := lookup(ctx, token)
		if err != nil {
			return meta.UserInfo{}, account.AccessSubject{}, err
		}
		return accountUserInfo(authTok.User), authTok.Subject, nil
	}

	key := credentialCacheKey(token)
	now := c.clock()
	revBefore := c.currentRevision()
	dbRevBefore, dbOK := c.readRequestDBRevision(ctx)
	if !dbOK {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheUserToken, selfmetrics.AuthCacheBypass)
		authTok, err := lookup(ctx, token)
		if err != nil {
			return meta.UserInfo{}, account.AccessSubject{}, err
		}
		return accountUserInfo(authTok.User), authTok.Subject, nil
	}

	c.mu.RLock()
	if c.canServeHitLocked(revBefore, dbRevBefore) {
		if cached, ok := c.userTokens.get(key, now); ok {
			user := cloneUserInfo(cached.user)
			subject := cloneAccessSubject(cached.subject)
			c.mu.RUnlock()
			c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheUserToken, selfmetrics.AuthCacheHit)
			return user, subject, nil
		}
	}
	c.mu.RUnlock()

	c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheUserToken, selfmetrics.AuthCacheMiss)
	authTok, err := lookup(ctx, token)
	if err != nil {
		return meta.UserInfo{}, account.AccessSubject{}, err
	}
	user := accountUserInfo(authTok.User)
	subject := authTok.Subject

	latestDBRev, latestDBOK := c.readLiveDBRevision(ctx)
	c.mu.Lock()
	if c.prepareStoreLocked(revBefore, dbRevBefore, latestDBRev, latestDBOK) {
		storeNow := c.clock()
		c.userTokens.put(key, cachedScopedUserToken{
			user:    cloneUserInfo(user),
			subject: cloneAccessSubject(subject),
		}, storeNow.Add(c.ttl), storeNow)
	}
	c.mu.Unlock()
	return user, subject, nil
}

func (c *userAuthCache) ResolveProjectAccessBySlug(
	ctx context.Context,
	subject account.AccessSubject,
	slug string,
	lookup func(context.Context, account.AccessSubject, string) (account.ProjectAccess, error),
) (account.ProjectAccess, error) {
	if !c.healthy.Load() {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheBypass)
		return lookup(ctx, subject, slug)
	}

	key := projectSlugCacheKey{
		userID:        subject.UserID,
		globalRole:    subject.GlobalRole,
		tokenScope:    subject.TokenScope,
		tokenProjects: tokenProjectsDigest(subject.TokenProjectIDs),
		slug:          slug,
	}
	now := c.clock()
	revBefore := c.currentRevision()
	dbRevBefore, dbOK := c.readRequestDBRevision(ctx)
	if !dbOK {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheBypass)
		return lookup(ctx, subject, slug)
	}

	c.mu.RLock()
	if c.canServeHitLocked(revBefore, dbRevBefore) {
		if cached, ok := c.projectBySlug.get(key, now); ok {
			c.mu.RUnlock()
			c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheHit)
			return cached, nil
		}
	}
	c.mu.RUnlock()

	c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheMiss)
	access, err := lookup(ctx, subject, slug)
	if err != nil {
		return account.ProjectAccess{}, err
	}

	latestDBRev, latestDBOK := c.readLiveDBRevision(ctx)
	c.mu.Lock()
	if c.prepareStoreLocked(revBefore, dbRevBefore, latestDBRev, latestDBOK) {
		storeNow := c.clock()
		storedKey := key
		storedKey.globalRole = strings.Clone(key.globalRole)
		storedKey.tokenScope = strings.Clone(key.tokenScope)
		storedKey.slug = strings.Clone(key.slug)
		c.projectBySlug.put(storedKey, access, storeNow.Add(c.ttl), storeNow)
	}
	c.mu.Unlock()
	return access, nil
}

func (c *userAuthCache) ResolveProjectAccessByID(
	ctx context.Context,
	subject account.AccessSubject,
	projectID int,
	lookup func(context.Context, account.AccessSubject, int) (account.ProjectAccess, error),
) (account.ProjectAccess, error) {
	if !c.healthy.Load() {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheBypass)
		return lookup(ctx, subject, projectID)
	}

	key := projectIDCacheKey{
		userID:        subject.UserID,
		globalRole:    subject.GlobalRole,
		tokenScope:    subject.TokenScope,
		tokenProjects: tokenProjectsDigest(subject.TokenProjectIDs),
		projectID:     projectID,
	}
	now := c.clock()
	revBefore := c.currentRevision()
	dbRevBefore, dbOK := c.readRequestDBRevision(ctx)
	if !dbOK {
		c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheBypass)
		return lookup(ctx, subject, projectID)
	}

	c.mu.RLock()
	if c.canServeHitLocked(revBefore, dbRevBefore) {
		if cached, ok := c.projectByID.get(key, now); ok {
			c.mu.RUnlock()
			c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheHit)
			return cached, nil
		}
	}
	c.mu.RUnlock()

	c.metrics.ObserveAuthCacheLookup(selfmetrics.AuthCacheProjectAccess, selfmetrics.AuthCacheMiss)
	access, err := lookup(ctx, subject, projectID)
	if err != nil {
		return account.ProjectAccess{}, err
	}

	latestDBRev, latestDBOK := c.readLiveDBRevision(ctx)
	c.mu.Lock()
	if c.prepareStoreLocked(revBefore, dbRevBefore, latestDBRev, latestDBOK) {
		storeNow := c.clock()
		storedKey := key
		storedKey.globalRole = strings.Clone(key.globalRole)
		storedKey.tokenScope = strings.Clone(key.tokenScope)
		c.projectByID.put(storedKey, access, storeNow.Add(c.ttl), storeNow)
	}
	c.mu.Unlock()
	return access, nil
}

func credentialCacheKey(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

func tokenProjectsDigest(ids []int) [32]byte {
	if len(ids) == 0 {
		return [32]byte{}
	}
	ordered := ids
	if !slices.IsSorted(ids) {
		ordered = make([]int, len(ids))
		copy(ordered, ids)
		slices.Sort(ordered)
	}
	h := sha256.New()
	var buf [8]byte
	for _, id := range ordered {
		binary.LittleEndian.PutUint64(buf[:], uint64(id))
		_, _ = h.Write(buf[:])
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func cloneUserInfo(u meta.UserInfo) meta.UserInfo {
	if u.LastLoginAt != nil {
		ts := *u.LastLoginAt
		u.LastLoginAt = &ts
	}
	return u
}

func cloneAccessSubject(s account.AccessSubject) account.AccessSubject {
	if len(s.TokenProjectIDs) > 0 {
		ids := make([]int, len(s.TokenProjectIDs))
		copy(ids, s.TokenProjectIDs)
		s.TokenProjectIDs = ids
	}
	return s
}
