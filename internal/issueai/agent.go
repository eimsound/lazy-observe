package issueai

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

type ProviderExecutor interface {
	Execute(context.Context, ai.Invocation) (ai.ExecuteResult, error)
}

var _ ProviderExecutor = (*ai.Executor)(nil)

type AgentConfig struct {
	Port                   agentapi.Port
	Executor               ProviderExecutor
	InstanceID             string
	Name                   string
	Mode                   meta.AIAgentMode
	Version                string
	Concurrency            int
	LeaseRenewInterval     time.Duration
	HeartbeatInterval      time.Duration
	FallbackPollInterval   time.Duration
	MaxStartAttemptRetries int
	Backoff                func(int) time.Duration
	ReleaseTimeout         time.Duration
	Now                    func() time.Time
	Logger                 *slog.Logger
	Metrics                *AgentMetrics
}

// Agent owns only local execution slots. The platform owns the queue and
// decides the disposition of every attempt, including retries.
type Agent struct {
	cfg               AgentConfig
	wake              chan struct{}
	mu                sync.Mutex
	cancel            context.CancelFunc
	done              chan struct{}
	closed            bool
	active            map[*agentJob]context.CancelFunc
	backpressureCount int
}

func NewAgent(c AgentConfig) (*Agent, error) {
	if c.Port == nil || c.Executor == nil || strings.TrimSpace(c.InstanceID) == "" {
		return nil, errors.New("issue AI agent port, executor and instance ID are required")
	}
	if c.Concurrency < 0 || c.Concurrency > 64 || c.LeaseRenewInterval < 0 || c.HeartbeatInterval < 0 ||
		c.FallbackPollInterval < 0 ||
		c.ReleaseTimeout < 0 ||
		c.MaxStartAttemptRetries < 0 {
		return nil, errors.New("invalid issue AI agent limits")
	}
	if c.Name == "" {
		c.Name = c.InstanceID
	}
	if c.Mode == "" {
		c.Mode = meta.AIAgentModeEmbedded
	}
	if c.Version == "" {
		c.Version = "dev"
	}
	if c.Concurrency == 0 {
		c.Concurrency = 1
	}
	if c.LeaseRenewInterval == 0 {
		c.LeaseRenewInterval = 10 * time.Second
	}
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = 30 * time.Second
	}
	if c.FallbackPollInterval == 0 {
		c.FallbackPollInterval = 30 * time.Second
	}
	if c.MaxStartAttemptRetries == 0 {
		c.MaxStartAttemptRetries = 5
	}
	if c.Backoff == nil {
		c.Backoff = infrastructureBackoff
	}
	if c.ReleaseTimeout == 0 {
		c.ReleaseTimeout = 3 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.Metrics == nil {
		c.Metrics = NewAgentMetrics(nil)
	}
	return &Agent{cfg: c, wake: make(chan struct{}, 1), active: make(map[*agentJob]context.CancelFunc)}, nil
}

func (a *Agent) Start(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.done != nil {
		return
	}
	ctx, a.cancel = context.WithCancel(ctx)
	a.done = make(chan struct{})
	a.Wake()
	go func() {
		defer close(a.done)
		var wg sync.WaitGroup
		wg.Go(func() { a.heartbeat(ctx) })
		wg.Go(func() { a.claimLoop(ctx, &wg) })
		wg.Wait()
	}()
}

func (a *Agent) Wake() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *Agent) CancelInFlight() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, cancel := range a.active {
		cancel()
	}
}

func (a *Agent) Close(ctx context.Context) error {
	a.mu.Lock()
	a.closed = true
	cancel, done := a.cancel, a.done
	a.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Never log panic values or raw transport errors, which can contain secrets.
func (a *Agent) recoverPanic(ctx context.Context, operation string) {
	if recover() != nil {
		a.cfg.Logger.ErrorContext(
			ctx,
			"issue AI agent panicked",
			"operation",
			operation,
			"stack",
			string(debug.Stack()),
		)
	}
}

func (a *Agent) heartbeat(ctx context.Context) {
	c := a.cfg
	tick := time.NewTicker(c.HeartbeatInterval)
	defer tick.Stop()
	req := agentapi.RegisterRequest{
		ProtocolVersion: agentapi.ProtocolVersion,
		InstanceID:      c.InstanceID,
		Name:            c.Name,
		Mode:            c.Mode,
		Version:         c.Version,
		Concurrency:     c.Concurrency,
	}
	for ctx.Err() == nil {
		func() {
			defer a.recoverPanic(ctx, "register")
			if _, err := c.Port.Register(ctx, req); err != nil && ctx.Err() == nil {
				c.Logger.WarnContext(
					ctx,
					"issue AI heartbeat failed",
					"owner",
					safeLogText(c.InstanceID),
					"reason",
					agentErrorReason(err),
				)
			}
		}()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *Agent) claimLoop(ctx context.Context, wg *sync.WaitGroup) {
	tick := time.NewTicker(a.cfg.FallbackPollInterval)
	defer tick.Stop()
	failures := 0
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-tick.C:
		}
		if ctx.Err() != nil {
			return
		}
		err := a.claim(ctx, wg)
		if err == nil {
			failures = 0
			continue
		}
		if ctx.Err() != nil {
			return
		}
		failures++
		a.cfg.Logger.WarnContext(
			ctx,
			"issue AI claim failed",
			"owner",
			safeLogText(a.cfg.InstanceID),
			"reason",
			agentErrorReason(err),
		)
		if !waitAgent(ctx, a.cfg.Backoff(failures)) {
			return
		}
		a.Wake()
	}
}

func (a *Agent) claim(ctx context.Context, wg *sync.WaitGroup) (err error) {
	defer func() {
		if recover() != nil {
			a.cfg.Logger.ErrorContext(ctx, "issue AI claim panicked", "stack", string(debug.Stack()))
			err = errors.New("claim panicked")
		}
	}()
	// Only this loop admits jobs. Never hold the slot lock across a port call.
	a.mu.Lock()
	limit := a.cfg.Concurrency - len(a.active)
	paused := a.backpressureCount > 0
	a.mu.Unlock()
	if paused || limit <= 0 {
		return nil
	}
	resp, err := a.cfg.Port.Claim(
		ctx,
		agentapi.ClaimRequest{ProtocolVersion: agentapi.ProtocolVersion, Owner: a.cfg.InstanceID, Limit: limit},
	)
	if err != nil {
		return err
	}
	lease := resp.LeaseDuration()
	if lease <= 0 {
		lease = 30 * time.Second
	}
	now := a.cfg.Now()
	for i, claim := range resp.Claims {
		if i >= limit {
			return errors.New("claim exceeded requested limit")
		}
		j := &agentJob{
			agent: a,
			req: agentapi.StartAttemptRequest{
				ProtocolVersion: agentapi.ProtocolVersion,
				Owner:           a.cfg.InstanceID,
				JobID:           claim.JobID,
				ClaimEpoch:      claim.ClaimEpoch,
			},
		}
		j.deadline.Store(new(now.Add(lease)))
		jobCtx, stop := context.WithCancel(ctx)
		execCtx, cancelExec := context.WithCancel(jobCtx)
		a.mu.Lock()
		a.active[j] = cancelExec
		a.mu.Unlock()
		wg.Go(func() {
			defer a.recoverPanic(ctx, "job")
			defer func() {
				cancelExec()
				a.mu.Lock()
				delete(a.active, j)
				a.mu.Unlock()
				a.Wake()
			}()
			j.run(ctx, jobCtx, execCtx, stop, lease)
		})
	}
	if len(resp.Claims) > 0 && len(resp.Claims) < limit {
		a.Wake()
	}
	return nil
}

func waitAgent(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

type agentJob struct {
	agent *Agent
	req   agentapi.StartAttemptRequest
	// Both times come from Now, preserving the local monotonic clock. The
	// platform's wall-clock lease_until is never compared with the agent clock.
	deadline  atomic.Pointer[time.Time]
	fenceLost atomic.Bool
}

func (j *agentJob) warn(ctx context.Context, message, reason string) {
	j.agent.cfg.Logger.WarnContext(
		ctx,
		message,
		"job_id",
		j.req.JobID,
		"owner",
		safeLogText(j.req.Owner),
		"claim_epoch",
		j.req.ClaimEpoch,
		"reason",
		reason,
	)
}

func (j *agentJob) remaining() time.Duration { return j.deadline.Load().Sub(j.agent.cfg.Now()) }

func (j *agentJob) run(shutdown, ctx, execCtx context.Context, stop context.CancelFunc, lease time.Duration) {
	var renewer sync.WaitGroup
	renewer.Go(func() {
		defer j.agent.recoverPanic(ctx, "renew")
		defer func() {
			if ctx.Err() == nil {
				j.fenceLost.Store(true)
				stop()
			}
		}()
		j.renew(ctx, lease)
	})
	releaseOnShutdown := false
	defer func() {
		stop()
		renewer.Wait()
		if releaseOnShutdown && !j.fenceLost.Load() {
			j.release(shutdown)
		}
	}()
	resp, ok := j.startAttempt(ctx)
	if !ok {
		// A later shutdown must not release a job already abandoned after
		// repeated failures. Its expiry is what records a prepare failure.
		releaseOnShutdown = shutdown.Err() != nil && resp.Outcome == ""
		return
	}
	if execCtx.Err() != nil || j.remaining() <= 0 {
		j.warn(ctx, "issue AI execution cancelled", "cancelled")
		return
	}
	result, err := j.agent.cfg.Executor.Execute(execCtx, resp.Invocation.ToAIInvocation())
	req := agentapi.CompleteAttemptRequest{
		ProtocolVersion: agentapi.ProtocolVersion,
		Owner:           j.req.Owner,
		JobID:           j.req.JobID,
		ClaimEpoch:      j.req.ClaimEpoch,
		AttemptID:       resp.AttemptID,
	}
	if err != nil {
		req.Error = providerError(err)
	} else {
		req.Result = &result
	}
	// A disable notification cancels provider I/O only. The platform can
	// acknowledge a late result as cancelled using the still-live job context.
	j.settle(ctx, req)
}

func effectiveRenewInterval(configured, lease time.Duration) time.Duration {
	return max(time.Millisecond, min(configured, lease/3))
}

func (j *agentJob) renew(ctx context.Context, lease time.Duration) {
	c := j.agent.cfg
	for ctx.Err() == nil {
		delay := min(j.remaining(), effectiveRenewInterval(c.LeaseRenewInterval, lease))
		if delay > 0 && !waitAgent(ctx, delay) {
			return
		}
		left := j.remaining()
		if left <= 0 {
			j.warn(ctx, "issue AI lease expired", "lease_expired")
			return
		}
		call, cancel := context.WithTimeout(ctx, left)
		resp, err := c.Port.RenewLease(call, agentapi.RenewLeaseRequest(j.req))
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil && resp.Outcome == agentapi.RenewLeaseRenewed {
			if resp.LeaseDurationMS > 0 {
				lease = time.Duration(resp.LeaseDurationMS) * time.Millisecond
			}
			j.deadline.Store(new(c.Now().Add(lease)))
			continue
		}
		reason := string(resp.Outcome)
		if err != nil {
			reason = agentErrorReason(err)
		}
		j.warn(ctx, "issue AI lease renewal failed", reason)
		c.Metrics.renewFailure(ctx, reason)
		if err == nil || agentapi.IsAuthRejected(err) || agentapi.IsExplicitReject(err) {
			return
		}
	}
}

func agentErrorReason(err error) string {
	switch {
	case agentapi.IsProtocolMismatch(err):
		return "protocol_mismatch"
	case agentapi.IsAuthRejected(err):
		return "unauthorized"
	case agentapi.IsExplicitReject(err):
		return "rejected"
	case agentapi.IsRetryable(err):
		return "transient"
	default:
		return "network"
	}
}

func (j *agentJob) startAttempt(ctx context.Context) (agentapi.StartAttemptResponse, bool) {
	c := j.agent.cfg
	for n := 1; ctx.Err() == nil; n++ {
		resp, err := c.Port.StartAttempt(ctx, j.req)
		if err == nil {
			if (resp.Outcome == agentapi.StartAttemptStarted || resp.Outcome == agentapi.StartAttemptReplayed) &&
				resp.Invocation != nil {
				return resp, true
			}
			j.warn(ctx, "issue AI attempt not runnable", string(resp.Outcome))
			return resp, false
		}
		if agentapi.IsAuthRejected(err) || agentapi.IsExplicitReject(err) || n >= c.MaxStartAttemptRetries {
			j.warn(ctx, "issue AI start abandoned", agentErrorReason(err))
			break
		}
		if ctx.Err() != nil || !waitAgent(ctx, c.Backoff(n)) {
			break
		}
	}
	return agentapi.StartAttemptResponse{}, false
}

func (j *agentJob) release(shutdown context.Context) {
	c := j.agent.cfg
	ctx, cancel := context.WithTimeout(context.WithoutCancel(shutdown), c.ReleaseTimeout)
	defer cancel()
	resp, err := c.Port.Release(ctx, agentapi.ReleaseRequest(j.req))
	if err != nil {
		j.warn(ctx, "issue AI release failed", agentErrorReason(err))
	} else if resp.Outcome != agentapi.ReleaseReleased {
		j.warn(ctx, "issue AI release refused", string(resp.Outcome))
	}
}

func (j *agentJob) settle(ctx context.Context, req agentapi.CompleteAttemptRequest) {
	a := j.agent
	for n := 1; ctx.Err() == nil && j.remaining() > 0; n++ {
		resp, err := a.cfg.Port.CompleteAttempt(ctx, req)
		if err == nil {
			if resp.Outcome != agentapi.CompleteAttemptSettled &&
				resp.Outcome != agentapi.CompleteAttemptAlreadySettled {
				j.warn(ctx, "issue AI settlement refused", string(resp.Outcome))
			}
			return
		}
		reason := agentErrorReason(err)
		j.warn(ctx, "issue AI settlement failed", reason)
		if agentapi.IsExplicitReject(err) || agentapi.IsAuthRejected(err) || ctx.Err() != nil || j.remaining() <= 0 {
			return
		}
		if n == 1 {
			a.mu.Lock()
			a.backpressureCount++
			a.mu.Unlock()
			defer func() {
				a.mu.Lock()
				a.backpressureCount--
				a.mu.Unlock()
				a.Wake()
			}()
		}
		a.cfg.Metrics.settlementRetry(ctx, reason)
		if !waitAgent(ctx, a.cfg.Backoff(n)) {
			break
		}
	}
	j.warn(ctx, "issue AI settlement abandoned", "shutdown_or_lease_lost")
}

func providerError(err error) *agentapi.ProviderError {
	e, ok := errors.AsType[*ai.ExecuteError](err)
	if !ok {
		return &agentapi.ProviderError{Kind: ai.ExecuteErrorNetwork, Message: "provider request failed"}
	}
	out := &agentapi.ProviderError{
		Kind:              e.Kind,
		HTTPStatus:        e.HTTPStatus,
		ProviderCode:      e.ProviderCode,
		ProviderType:      e.ProviderType,
		ProviderMessage:   e.ProviderMessage,
		ProviderRequestID: e.ProviderRequestID,
		BodyExcerpt:       e.BodyExcerpt,
		Message:           e.Message,
	}
	if e.RetryAfter != nil {
		out.RetryAfterMS = new(e.RetryAfter.Milliseconds())
	}
	return out
}
