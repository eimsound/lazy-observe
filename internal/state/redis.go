package state

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type Redis struct {
	client           redis.UniversalClient
	prefix           string
	authHealthPeriod time.Duration
}

func NewRedis(client redis.UniversalClient, keyPrefix string) *Redis {
	keyPrefix = strings.Trim(strings.TrimSpace(keyPrefix), ":")
	if keyPrefix == "" {
		keyPrefix = "lazy-observe"
	}
	return &Redis{client: client, prefix: keyPrefix}
}

// Session keys and per-user index members use the token digest so a Redis
// dump or MONITOR stream never exposes usable session tokens.
func (r *Redis) sessionKey(digest string) string { return r.prefix + ":session:" + digest }
func (r *Redis) limitKey(key string) string      { return r.prefix + ":limit:" + key }

func (r *Redis) Create(ctx context.Context, session Session) error {
	ttl := time.Until(session.ExpiresAt)
	if ttl <= 0 {
		return errors.New("session expiry must be in the future")
	}
	if session.CreatedAt.IsZero() {
		session.CreatedAt = time.Now()
	}
	digest := tokenDigest(session.Token)
	stored := session
	stored.Token = ""
	value, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	pipe := r.client.TxPipeline()
	pipe.Set(ctx, r.sessionKey(digest), value, ttl)
	pipe.SAdd(ctx, r.userSessionsKey(session.UserID), digest)
	// Refresh the index TTL on every write; expired sessions drop out of the
	// index lazily when listed.
	pipe.Expire(ctx, r.userSessionsKey(session.UserID), userSessionsIndexTTL)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	return nil
}

func (r *Redis) Get(ctx context.Context, token string) (Session, error) {
	value, err := r.client.Get(ctx, r.sessionKey(tokenDigest(token))).Bytes()
	if errors.Is(err, redis.Nil) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, err
	}
	var session Session
	if err := json.Unmarshal(value, &session); err != nil {
		return Session{}, fmt.Errorf("decode session: %w", err)
	}
	session.Token = token
	return session, nil
}

func (r *Redis) Delete(ctx context.Context, token string) error {
	digest := tokenDigest(token)
	value, err := r.client.Get(ctx, r.sessionKey(digest)).Bytes()
	if errors.Is(err, redis.Nil) {
		return r.client.Del(ctx, r.sessionKey(digest)).Err()
	}
	if err != nil {
		return err
	}
	var session Session
	if err := json.Unmarshal(value, &session); err != nil {
		return r.client.Del(ctx, r.sessionKey(digest)).Err()
	}
	pipe := r.client.TxPipeline()
	pipe.Del(ctx, r.sessionKey(digest))
	pipe.SRem(ctx, r.userSessionsKey(session.UserID), digest)
	_, err = pipe.Exec(ctx)
	return err
}

func (r *Redis) Touch(ctx context.Context, token string, expiresAt time.Time) error {
	ttl := time.Until(expiresAt)
	if ttl <= 0 {
		return errors.New("session expiry must be in the future")
	}
	key := r.sessionKey(tokenDigest(token))
	value, err := r.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var session Session
	if err := json.Unmarshal(value, &session); err != nil {
		return fmt.Errorf("decode session: %w", err)
	}
	session.ExpiresAt = expiresAt
	session.Token = ""
	value, err = json.Marshal(session)
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	result, err := r.client.SetArgs(ctx, key, value, redis.SetArgs{Mode: "XX", TTL: ttl}).Result()
	if errors.Is(err, redis.Nil) || result == "" {
		return ErrNotFound
	}
	return err
}

var allowScript = redis.NewScript(`
local current = redis.call('INCR', KEYS[1])
if current == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return current
`)

func (r *Redis) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
	if limit <= 0 || window <= 0 {
		return false, errors.New("limit and window must be positive")
	}
	count, err := allowScript.Run(ctx, r.client, []string{r.limitKey(key)}, window.Milliseconds()).Int64()
	if err != nil {
		return false, err
	}
	return count <= int64(limit), nil
}

func (r *Redis) Ping(ctx context.Context) error { return r.client.Ping(ctx).Err() }

const userSessionsIndexTTL = 8 * 24 * time.Hour

func (r *Redis) userSessionsKey(userID int) string {
	return fmt.Sprintf("%s:user_sessions:%d", r.prefix, userID)
}

func (r *Redis) loginFailKey(key string) string { return r.prefix + ":login_fail:" + key }
func (r *Redis) loginLockKey(key string) string { return r.prefix + ":login_lock:" + key }

func (r *Redis) ListByUser(ctx context.Context, userID int, currentToken string) ([]SessionRef, error) {
	members, err := r.client.SMembers(ctx, r.userSessionsKey(userID)).Result()
	if err != nil {
		return nil, err
	}
	result := make([]SessionRef, 0, len(members))
	stale := make([]string, 0)
	currentDigest := ""
	if currentToken != "" {
		currentDigest = tokenDigest(currentToken)
	}
	for _, digest := range members {
		value, err := r.client.Get(ctx, r.sessionKey(digest)).Bytes()
		if errors.Is(err, redis.Nil) {
			stale = append(stale, digest)
			continue
		}
		if err != nil {
			return nil, err
		}
		var session Session
		if err := json.Unmarshal(value, &session); err != nil {
			stale = append(stale, digest)
			continue
		}
		result = append(result, SessionRef{
			ID:        digestRefID(digest),
			CreatedAt: session.CreatedAt,
			ExpiresAt: session.ExpiresAt,
			Current:   currentDigest != "" && digest == currentDigest,
		})
	}
	if len(stale) > 0 {
		_ = r.client.SRem(ctx, r.userSessionsKey(userID), stale).Err()
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.After(result[j].CreatedAt) })
	return result, nil
}

func (r *Redis) DeleteByRef(ctx context.Context, userID int, refID string) error {
	members, err := r.client.SMembers(ctx, r.userSessionsKey(userID)).Result()
	if err != nil {
		return err
	}
	for _, digest := range members {
		if digestRefID(digest) != refID {
			continue
		}
		pipe := r.client.TxPipeline()
		pipe.Del(ctx, r.sessionKey(digest))
		pipe.SRem(ctx, r.userSessionsKey(userID), digest)
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		return nil
	}
	return ErrNotFound
}

func (r *Redis) DeleteOtherByUser(ctx context.Context, userID int, keepToken string) error {
	members, err := r.client.SMembers(ctx, r.userSessionsKey(userID)).Result()
	if err != nil {
		return err
	}
	pipe := r.client.TxPipeline()
	removed := 0
	keepDigest := tokenDigest(keepToken)
	for _, digest := range members {
		if digest == keepDigest {
			continue
		}
		pipe.Del(ctx, r.sessionKey(digest))
		pipe.SRem(ctx, r.userSessionsKey(userID), digest)
		removed++
	}
	if removed > 0 {
		_, err = pipe.Exec(ctx)
	}
	return err
}

var loginFailureScript = redis.NewScript(`
local current = redis.call('INCR', KEYS[1])
if current == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
if current >= tonumber(ARGV[2]) then
  redis.call('SET', KEYS[2], '1', 'PX', ARGV[3])
  return 1
end
return 0
`)

func (r *Redis) ConsumeFailure(
	ctx context.Context,
	key string,
	threshold int,
	window, lockFor time.Duration,
) (bool, error) {
	if key == "" || threshold <= 0 || window <= 0 || lockFor <= 0 {
		return false, errors.New("login gate arguments must be valid")
	}
	locked, err := loginFailureScript.Run(
		ctx,
		r.client,
		[]string{r.loginFailKey(key), r.loginLockKey(key)},
		window.Milliseconds(),
		threshold,
		lockFor.Milliseconds(),
	).Int64()
	if err != nil {
		return false, err
	}
	return locked == 1, nil
}

func (r *Redis) Locked(ctx context.Context, key string) (bool, error) {
	exists, err := r.client.Exists(ctx, r.loginLockKey(key)).Result()
	if err != nil {
		return false, err
	}
	return exists > 0, nil
}

func (r *Redis) Clear(ctx context.Context, key string) error {
	return r.client.Del(ctx, r.loginFailKey(key), r.loginLockKey(key)).Err()
}

const (
	authSubscribeRetryMin     = 100 * time.Millisecond
	authSubscribeRetryMax     = 2 * time.Second
	authSubscribeHealthPeriod = time.Second
	// authSubscribePingTimeout bounds waiting for a Pub/Sub PONG reply on an
	// idle subscription when the command connection still responds. Note that
	// readAuthRevision also passes a 1s context, but the production go-redis
	// client leaves ContextTimeoutEnabled=false and falls back to its default
	// socket timeouts (ReadTimeout=3s, WriteTimeout=3s, DialTimeout=5s), so a
	// full TCP blackhole transitions health to false in ~5-6s rather than ~2s.
	authSubscribePingTimeout = time.Second
)

func (r *Redis) authRevisionKey() string       { return r.prefix + ":auth:revision" }
func (r *Redis) authInvalidateChannel() string { return r.prefix + ":auth:invalidate" }

func (r *Redis) healthCheckPeriod() time.Duration {
	if r.authHealthPeriod > 0 {
		return r.authHealthPeriod
	}
	return authSubscribeHealthPeriod
}

func (r *Redis) readAuthRevision(ctx context.Context) (string, error) {
	rev, err := r.client.Get(ctx, r.authRevisionKey()).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return rev, nil
}

func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// Publish bumps the shared authentication revision in Redis and broadcasts an
// invalidation message so other replicas clear cached tokens within milliseconds.
func (r *Redis) Publish(ctx context.Context) error {
	rev, err := r.client.Incr(ctx, r.authRevisionKey()).Result()
	if err != nil {
		return fmt.Errorf("increment auth revision: %w", err)
	}
	if err := r.client.Publish(ctx, r.authInvalidateChannel(), strconv.FormatInt(rev, 10)).Err(); err != nil {
		return fmt.Errorf("publish auth invalidation: %w", err)
	}
	return nil
}

// Subscribe listens to the Redis auth invalidation channel until ctx is canceled.
// When a subscription drops and reconnects, onInvalidate is called immediately to
// flush any invalidations that may have occurred while disconnected.
func (r *Redis) Subscribe(ctx context.Context, onReady func(), onInvalidate func()) error {
	return r.SubscribeWithHealth(ctx, onReady, onInvalidate, nil)
}

// SubscribeWithHealth listens to the Redis auth invalidation channel, verifies
// the shared revision key is readable, and reports live health transitions via
// onHealth so caching callers fail closed when Redis is unreachable.
//
// Detection bounds with the production go-redis client (ContextTimeoutEnabled
// false; default ReadTimeout=3s, WriteTimeout=3s, DialTimeout=5s):
//   - Clean TCP disconnect / RST: immediate (<100ms).
//   - Half-dead Pub/Sub socket (command path healthy, PONG missing): ~2s
//     (authSubscribeHealthPeriod + authSubscribePingTimeout).
//   - Full TCP blackhole: ~5-6s (up to authSubscribeHealthPeriod + socket
//     ReadTimeout/DialTimeout before readAuthRevision fails).
func (r *Redis) SubscribeWithHealth(
	ctx context.Context,
	onReady func(),
	onInvalidate func(),
	onHealth func(healthy bool),
) error {
	var readyOnce sync.Once
	notifyReady := func() {
		if onReady != nil {
			readyOnce.Do(onReady)
		}
	}
	currentlyHealthy := false
	reportHealth := func(healthy bool) {
		if onHealth == nil || currentlyHealthy == healthy {
			return
		}
		currentlyHealthy = healthy
		onHealth(healthy)
	}
	defer reportHealth(false)

	healthPeriod := r.healthCheckPeriod()
	backoff := authSubscribeRetryMin
	reconnecting := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pubsub := r.client.Subscribe(ctx, r.authInvalidateChannel())
		if _, err := pubsub.Receive(ctx); err != nil {
			_ = pubsub.Close()
			reportHealth(false)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !waitSubscribeBackoff(ctx, backoff) {
				return ctx.Err()
			}
			backoff = min(backoff*2, authSubscribeRetryMax)
			reconnecting = true
			continue
		}

		lastRev, revErr := r.readAuthRevision(ctx)
		if revErr != nil {
			_ = pubsub.Close()
			reportHealth(false)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !waitSubscribeBackoff(ctx, backoff) {
				return ctx.Err()
			}
			backoff = min(backoff*2, authSubscribeRetryMax)
			reconnecting = true
			continue
		}

		backoff = authSubscribeRetryMin
		if reconnecting && onInvalidate != nil {
			// Flush local caches after a dropped connection in case an
			// invalidation occurred while disconnected.
			onInvalidate()
		}
		reportHealth(true)
		notifyReady()
		reconnecting = true

		// Close pubsub immediately when ctx is canceled so ReceiveTimeout
		// unblocks without waiting for the health-check interval.
		stopCancel := context.AfterFunc(ctx, func() {
			_ = pubsub.Close()
		})
		pingPending := false
		for {
			wait := healthPeriod
			if pingPending {
				wait = min(healthPeriod, authSubscribePingTimeout)
			}
			msg, err := pubsub.ReceiveTimeout(ctx, wait)
			if err == nil {
				pingPending = false
				switch ev := msg.(type) {
				case *redis.Message:
					if ev.Payload != "" {
						lastRev = ev.Payload
					}
					if onInvalidate != nil {
						onInvalidate()
					}
				case *redis.Subscription:
					if ev.Kind == "subscribe" && onInvalidate != nil {
						onInvalidate()
					}
				case *redis.Pong:
				}
				continue
			}

			if ctx.Err() != nil {
				stopCancel()
				_ = pubsub.Close()
				reportHealth(false)
				return ctx.Err()
			}

			if isTimeoutError(err) {
				if pingPending {
					// Previous ping received no reply within timeout: treat
					// the subscription as dropped and fail closed.
					break
				}
				pingCtx, cancelPing := context.WithTimeout(ctx, authSubscribePingTimeout)
				pingErr := pubsub.Ping(pingCtx)
				curRev, checkRevErr := r.readAuthRevision(pingCtx)
				cancelPing()
				if pingErr != nil || checkRevErr != nil {
					break
				}
				if curRev != lastRev {
					lastRev = curRev
					if onInvalidate != nil {
						onInvalidate()
					}
				}
				pingPending = true
				continue
			}

			// Non-timeout transport error (EOF, connection reset, etc.).
			break
		}

		stopCancel()
		_ = pubsub.Close()
		reportHealth(false)
		if onInvalidate != nil {
			onInvalidate()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !waitSubscribeBackoff(ctx, backoff) {
			return ctx.Err()
		}
		backoff = min(backoff*2, authSubscribeRetryMax)
	}
}

func waitSubscribeBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
