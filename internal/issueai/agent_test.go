package issueai

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

type agentExecutor func(context.Context, ai.Invocation) (ai.ExecuteResult, error)

func (fn agentExecutor) Execute(ctx context.Context, in ai.Invocation) (ai.ExecuteResult, error) {
	return fn(ctx, in)
}

func startTestAgent(t *testing.T, cfg AgentConfig) *Agent {
	t.Helper()
	a, err := NewAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.Start(t.Context())
	t.Cleanup(func() { stopTestAgent(t, a) })
	return a
}

func stopTestAgent(t *testing.T, a *Agent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func awaitAgent(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("agent timeout")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAgentEmbeddedPublishAndRestart(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		f := newPortFixture(t, env)
		f.port.cfg.Registry = NewMetaAgentRegistry(env.store)
		backend := newSnapshotTestBackend()
		q, w := newTestStorageQuerierAndWriter(t, backend)
		f.port.cfg.Snapshots = mustNewSnapshotBuilder(
			t,
			ContextSnapshotBuilderConfig{Store: env.store, Querier: q, VisibilityWait: new(time.Duration)},
		)
		project, err := env.store.ProjectBySlug(t.Context(), "port")
		if err != nil {
			t.Fatal(err)
		}
		job := f.create("embedded")
		ingestRichFixture(t, w, backend, project, "embedded", job.ContextCutoffAt, "11112222333344445555666677778888")
		started := make(chan struct{})
		first := startTestAgent(
			t,
			AgentConfig{
				InstanceID: "first",
				Port:       f.port,
				Executor: agentExecutor(func(ctx context.Context, in ai.Invocation) (ai.ExecuteResult, error) {
					close(started)
					<-ctx.Done()
					return ai.ExecuteResult{}, ctx.Err()
				}),
			},
		)
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("provider never started")
		}
		awaitAgent(t, func() bool {
			rows, err := env.store.ListAIAgents(t.Context())
			return err == nil && len(rows) == 1 && rows[0].InstanceID == "first" &&
				rows[0].Mode == meta.AIAgentModeEmbedded
		})
		stopTestAgent(t, first)
		if a := f.attempts(
			job.ID,
		); len(a) != 1 || a[0].Status != "running" ||
			countContextSnapshotRows(t, env, job.ID) != 1 {
			t.Fatal(a)
		}
		f.clock.Advance(31 * time.Second)
		second := startTestAgent(
			t,
			AgentConfig{
				InstanceID: "second",
				Port:       f.port,
				Executor: agentExecutor(func(ctx context.Context, in ai.Invocation) (ai.ExecuteResult, error) {
					if len(in.Spec.Messages) == 0 || in.APIKey.Empty() {
						t.Error("missing fixed invocation")
					}
					return ai.ExecuteResult{Content: validAnalysis}, nil
				}),
			},
		)
		awaitAgent(t, func() bool { return f.job(job.ID).Status == "pending" })
		f.clock.Advance(time.Minute)
		second.Wake()
		awaitAgent(t, func() bool { return f.job(job.ID).Status == "succeeded" })
		stopTestAgent(t, second)
		if a := f.attempts(job.ID); len(a) != 2 || a[0].Status != "lease_lost" || a[1].Status != "succeeded" {
			t.Fatal(a)
		}
		issue, err := env.store.GetIssue(t.Context(), job.ProjectID, job.IssueID)
		if err != nil || issue.AIAnalysis["summary"] != "fixed" {
			t.Fatal(issue, err)
		}
		var published, epoch int
		const projection = `SELECT i.ai_analysis_job_id, a.claim_epoch FROM issues i
 JOIN issue_ai_attempts a ON a.job_id=i.ai_analysis_job_id WHERE i.id = $1 AND a.seq=2`
		err = openRawTestDB(t, env).QueryRowContext(t.Context(), projection, job.IssueID).Scan(&published, &epoch)
		if err != nil || published != job.ID || epoch != 2 {
			t.Fatal(published, epoch, err)
		}
	})
}

type stalledStartPort struct {
	agentapi.Port
	starts, releases, renewals, claims atomic.Int32
	block                              bool
	resume                             <-chan struct{}
	startErr                           error
}

func (p *stalledStartPort) Claim(ctx context.Context, r agentapi.ClaimRequest) (agentapi.ClaimResponse, error) {
	p.claims.Add(1)
	return p.Port.Claim(ctx, r)
}

func (p *stalledStartPort) StartAttempt(
	ctx context.Context,
	_ agentapi.StartAttemptRequest,
) (agentapi.StartAttemptResponse, error) {
	p.starts.Add(1)
	if p.block {
		<-ctx.Done()
		if p.resume != nil {
			<-p.resume
		}
	}
	if p.startErr != nil {
		return agentapi.StartAttemptResponse{}, p.startErr
	}
	return agentapi.StartAttemptResponse{}, &agentapi.PortError{Code: agentapi.PortErrorTransient, Retryable: true}
}

func (p *stalledStartPort) Release(ctx context.Context, r agentapi.ReleaseRequest) (agentapi.ReleaseResponse, error) {
	p.releases.Add(1)
	return p.Port.Release(ctx, r)
}

func (p *stalledStartPort) RenewLease(
	ctx context.Context,
	r agentapi.RenewLeaseRequest,
) (agentapi.RenewLeaseResponse, error) {
	p.renewals.Add(1)
	return p.Port.RenewLease(ctx, r)
}

func TestAgentReleaseBeforeStartAndAbandonOnRetryLimit(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		f := newPortFixture(t, env)
		job := f.create("stalled")
		p := &stalledStartPort{Port: f.port, block: true}
		cfg := AgentConfig{
			Port:                   p,
			InstanceID:             "stalled",
			LeaseRenewInterval:     5 * time.Millisecond,
			MaxStartAttemptRetries: 3,
			Backoff:                func(int) time.Duration { return time.Millisecond },
			Executor: agentExecutor(
				func(context.Context, ai.Invocation) (ai.ExecuteResult, error) { panic("unexpected execution") },
			),
		}
		a := startTestAgent(t, cfg)
		awaitAgent(t, func() bool { return p.starts.Load() == 1 && p.renewals.Load() > 0 })
		stopTestAgent(t, a)
		if got := f.job(
			job.ID,
		); got.Status != "pending" || got.PrepareFailures != 0 || !got.EligibleAt.Equal(job.EligibleAt) ||
			p.releases.Load() != 1 {
			t.Fatal(got, p.releases.Load())
		}
		p = &stalledStartPort{Port: f.port}
		cfg.Port = p
		b := startTestAgent(t, cfg)
		awaitAgent(t, func() bool { return p.claims.Load() >= 2 })
		stopTestAgent(t, b)
		if p.starts.Load() != 3 || p.releases.Load() != 0 || f.job(job.ID).Status != "running" {
			t.Fatal(p.starts.Load(), p.releases.Load(), f.job(job.ID))
		}
		f.clock.Advance(time.Minute)
		s, err := NewSweeper(SweeperConfig{Store: env.store})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := s.RunOnce(
			t.Context(),
		); err != nil || res.PrepareExpiredRequeued != 1 ||
			f.job(job.ID).PrepareFailures != 1 {
			t.Fatal(res, err)
		}
	})
}

type scriptedAgentPort struct {
	mu sync.Mutex
	agentapi.Port
	claims, heartbeats, renewals atomic.Int32
	failClaims                   int
	requests                     []agentapi.CompleteAttemptRequest
	queue                        []int
	renewErr                     error
	renewDeadline                atomic.Pointer[time.Time]
	renewOutcome                 agentapi.RenewLeaseOutcome
	reject                       error
	settled                      bool
}

func (p *scriptedAgentPort) Register(_ context.Context, _ agentapi.RegisterRequest) (agentapi.RegisterResponse, error) {
	p.heartbeats.Add(1)
	return agentapi.RegisterResponse{}, nil
}

func (p *scriptedAgentPort) Claim(_ context.Context, r agentapi.ClaimRequest) (agentapi.ClaimResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if int(p.claims.Add(1)) <= p.failClaims {
		return agentapi.ClaimResponse{}, &agentapi.PortError{Code: agentapi.PortErrorProtocolMismatch}
	}
	out := agentapi.ClaimResponse{LeaseDurationMS: 3000}
	for range min(r.Limit, len(p.queue)) {
		out.Claims = append(out.Claims, agentapi.ClaimedJob{JobID: p.queue[0], ClaimEpoch: 2})
		p.queue = p.queue[1:]
	}
	return out, nil
}

func (p *scriptedAgentPort) StartAttempt(
	_ context.Context,
	r agentapi.StartAttemptRequest,
) (agentapi.StartAttemptResponse, error) {
	return agentapi.StartAttemptResponse{
		Outcome:    agentapi.StartAttemptReplayed,
		AttemptID:  r.JobID + 10,
		Invocation: &agentapi.AttemptInvocation{},
	}, nil
}

func (p *scriptedAgentPort) RenewLease(
	ctx context.Context,
	_ agentapi.RenewLeaseRequest,
) (agentapi.RenewLeaseResponse, error) {
	p.renewals.Add(1)
	deadline, _ := ctx.Deadline()
	p.renewDeadline.Store(&deadline)
	outcome := p.renewOutcome
	if outcome == "" {
		outcome = agentapi.RenewLeaseRenewed
	}
	return agentapi.RenewLeaseResponse{Outcome: outcome, LeaseDurationMS: 1500}, p.renewErr
}

func (p *scriptedAgentPort) CompleteAttempt(
	ctx context.Context,
	r agentapi.CompleteAttemptRequest,
) (agentapi.CompleteAttemptResponse, error) {
	if ctx.Err() != nil {
		return agentapi.CompleteAttemptResponse{}, ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, r)
	if len(p.requests) == 1 {
		return agentapi.CompleteAttemptResponse{}, &agentapi.PortError{
			Code:      agentapi.PortErrorProtocolMismatch,
			Retryable: true,
		}
	}
	if p.settled {
		return agentapi.CompleteAttemptResponse{Outcome: agentapi.CompleteAttemptSettled}, nil
	}
	if p.reject != nil {
		return agentapi.CompleteAttemptResponse{}, p.reject
	}
	return agentapi.CompleteAttemptResponse{Outcome: agentapi.CompleteAttemptRejected}, nil
}

func agentMetric(t *testing.T, reader *sdkmetric.ManualReader, name, reason string) int64 {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatal(err)
	}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "lazy_observe.issue_ai.agent."+name {
				continue
			}
			for _, pt := range m.Data.(metricdata.Sum[int64]).DataPoints {
				attrs := pt.Attributes.ToSlice()
				if len(attrs) != 1 || attrs[0].Key != "reason" {
					t.Fatal(attrs)
				}
				if attrs[0].Value.AsString() == reason || reason == "" {
					return pt.Value
				}
			}
		}
	}
	return 0
}

func scriptedAgentConfig(t *testing.T, p *scriptedAgentPort) (AgentConfig, *sdkmetric.ManualReader) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return AgentConfig{
		Port:        p,
		InstanceID:  "test",
		Concurrency: 2,
		Metrics:     NewAgentMetrics(mp),
		Backoff:     func(int) time.Duration { return time.Second },
	}, reader
}

func (p *scriptedAgentPort) submitted() []agentapi.CompleteAttemptRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

func TestAgentSettlementBackpressure(t *testing.T) {
	for _, code := range []agentapi.PortErrorCode{
		"settled", "outcome", agentapi.PortErrorRejected, agentapi.PortErrorUnauthorized, agentapi.PortErrorForbidden,
	} {
		t.Run(string(code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &scriptedAgentPort{queue: []int{1}}
				p.settled = code == "settled"
				if code != "outcome" && code != "settled" {
					p.reject = &agentapi.PortError{Code: code}
				}
				cfg, reader := scriptedAgentConfig(t, p)
				var executes atomic.Int32
				cfg.Executor = agentExecutor(func(context.Context, ai.Invocation) (ai.ExecuteResult, error) {
					executes.Add(1)
					return ai.ExecuteResult{Content: "unique response"}, nil
				})
				a := startTestAgent(t, cfg)
				synctest.Wait()
				calls := p.claims.Load()
				if len(p.submitted()) != 1 || executes.Load() != 1 {
					t.Fatal(p.submitted())
				}
				p.mu.Lock()
				p.queue = []int{2}
				p.mu.Unlock()
				a.CancelInFlight()
				for range 10 {
					a.Wake()
				}
				synctest.Wait()
				if p.claims.Load() != calls {
					t.Fatal("claimed during backpressure")
				}
				if agentMetric(t, reader, "settlement_retries", "protocol_mismatch") != 1 {
					t.Fatal("missing settlement retry metric")
				}
				time.Sleep(time.Second)
				synctest.Wait()
				requests := p.submitted()
				if len(requests) != 3 || !reflect.DeepEqual(requests[0], requests[1]) ||
					requests[2].JobID != 2 ||
					executes.Load() != 2 {
					t.Fatal(p.submitted(), executes.Load())
				}
				stopTestAgent(t, a)
				a.Wake()
			})
		})
	}
}

func TestAgentRenewFailure(t *testing.T) {
	for _, reason := range []string{"protocol_mismatch", "transient", "cancelled", "stale_epoch", "unauthorized", "rejected"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &scriptedAgentPort{queue: []int{1}}
				switch reason {
				case "cancelled", "stale_epoch":
					p.renewOutcome = agentapi.RenewLeaseOutcome(reason)
				default:
					p.renewErr = &agentapi.PortError{
						Code:      agentapi.PortErrorCode(reason),
						Retryable: reason == "transient" || reason == "protocol_mismatch",
					}
				}
				cfg, reader := scriptedAgentConfig(t, p)
				leaseEnd := time.Now().Add(3 * time.Second)
				var cancelled atomic.Bool
				cfg.Executor = agentExecutor(func(ctx context.Context, _ ai.Invocation) (ai.ExecuteResult, error) {
					<-ctx.Done()
					cancelled.Store(true)
					return ai.ExecuteResult{}, ctx.Err()
				})
				a := startTestAgent(t, cfg)
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				if p.renewals.Load() != 1 {
					t.Fatal(p.renewals.Load())
				}
				if deadline := p.renewDeadline.Load(); deadline == nil || !deadline.After(time.Now()) ||
					deadline.After(leaseEnd) {
					t.Fatalf("renewal deadline %v outside remaining lease ending %v", deadline, leaseEnd)
				}
				if reason == "protocol_mismatch" || reason == "transient" {
					if cancelled.Load() {
						t.Fatal("premature cancellation")
					}
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if p.renewals.Load() < 2 {
						t.Fatal("did not retry renewal")
					}
				}
				if !cancelled.Load() || len(p.submitted()) > 0 {
					t.Fatal("lost fence did not cancel execution")
				}
				if reason == "protocol_mismatch" {
					if agentMetric(t, reader, "renew_failures", "") != 0 {
						t.Fatal("mismatch counted as failure")
					}
				} else if agentMetric(t, reader, "renew_failures", reason) == 0 {
					t.Fatal("missing renewal failure")
				}
				stopTestAgent(t, a)
			})
		})
	}
}

func TestAgentCancelInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedAgentPort{queue: []int{1, 2, 3}}
		cfg, _ := scriptedAgentConfig(t, p)
		cfg.HeartbeatInterval = time.Second
		var calls atomic.Int32
		cfg.Executor = agentExecutor(func(ctx context.Context, _ ai.Invocation) (ai.ExecuteResult, error) {
			calls.Add(1)
			<-ctx.Done()
			return ai.ExecuteResult{}, &ai.ExecuteError{
				Kind:       ai.ExecuteErrorHTTPError,
				HTTPStatus: 429,
				RetryAfter: new(1500 * time.Millisecond),
				Err:        errors.New("private"),
			}
		})
		a := startTestAgent(t, cfg)
		synctest.Wait()
		time.Sleep(1600 * time.Millisecond)
		synctest.Wait()
		if calls.Load() != 2 || p.renewals.Load() != 4 || p.heartbeats.Load() != 2 {
			t.Fatal(calls.Load(), p.renewals.Load(), p.heartbeats.Load())
		}
		a.CancelInFlight()
		synctest.Wait()
		if len(p.submitted()) != 2 || *p.submitted()[0].Error.RetryAfterMS != 1500 {
			t.Fatal(p.submitted())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if calls.Load() != 3 {
			t.Fatal("agent stopped claiming")
		}
		stopTestAgent(t, a)
	})
}

func TestAgentClaimRetryAndFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedAgentPort{failClaims: 1}
		cfg, _ := scriptedAgentConfig(t, p)
		cfg.Executor = agentExecutor(
			func(context.Context, ai.Invocation) (ai.ExecuteResult, error) { panic("no work") },
		)
		a, err := NewAgent(cfg)
		if err != nil {
			t.Fatal(err)
		}
		a.Wake()
		a.Start(t.Context())
		a.Start(t.Context())
		synctest.Wait()
		if p.claims.Load() != 1 || p.heartbeats.Load() != 1 {
			t.Fatal(p.claims.Load(), p.heartbeats.Load())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if p.claims.Load() != 2 {
			t.Fatal(p.claims.Load())
		}
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if p.claims.Load() != 3 || p.heartbeats.Load() != 2 {
			t.Fatal(p.claims.Load(), p.heartbeats.Load())
		}
		stopTestAgent(t, a)
	})
}

func TestAgentPlatformDiagnostics(t *testing.T) {
	forEachSnapshotDialect(t, func(t *testing.T, env snapshotDialectEnv) {
		f := newPortFixture(t, env)
		f.settings.APIKeyCiphertext = "broken"
		f.save()
		f.create("broken")
		if _, err := f.port.StartAttempt(t.Context(), f.claim()); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(f.logs.String(), "secret decryption failure") {
			t.Fatal("logged decryption detail")
		}
		f.requireWarning("job_id=", "attempt_id=", "owner=worker", "claim_epoch=", "reason=decryption_failed")
		f.settings.APIKeyCiphertext = "cipher"
		f.save()
		f.create("valid")
		claim := f.claim()
		request := completion(claim, f.start(claim))
		for _, want := range []agentapi.CompleteAttemptOutcome{agentapi.CompleteAttemptSettled, agentapi.CompleteAttemptAlreadySettled} {
			resp, err := f.port.CompleteAttempt(t.Context(), request)
			if err != nil || resp.Outcome != want || resp.ProtocolVersion != testProtocol {
				t.Fatal(resp, err)
			}
		}
	})
}

func TestAgentStartRejectDoesNotRetry(t *testing.T) {
	for _, code := range []agentapi.PortErrorCode{agentapi.PortErrorRejected, agentapi.PortErrorUnauthorized, agentapi.PortErrorForbidden} {
		t.Run(string(code), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &scriptedAgentPort{queue: []int{1}}
				cfg, _ := scriptedAgentConfig(t, p)
				stalled := &stalledStartPort{Port: p, startErr: &agentapi.PortError{Code: code}}
				cfg.Port = stalled
				cfg.Concurrency = 1
				cfg.Executor = agentExecutor(func(context.Context, ai.Invocation) (ai.ExecuteResult, error) {
					t.Error("executed rejected attempt")
					return ai.ExecuteResult{}, nil
				})
				a := startTestAgent(t, cfg)
				synctest.Wait()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				stopTestAgent(t, a)
				if stalled.starts.Load() != 1 || stalled.claims.Load() < 2 || stalled.releases.Load() != 0 {
					t.Fatal(stalled.starts.Load(), stalled.claims.Load(), stalled.releases.Load())
				}
			})
		})
	}
}

func TestAgentExecutorPanicFreesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedAgentPort{queue: []int{1, 2}, settled: true}
		cfg, _ := scriptedAgentConfig(t, p)
		cfg.Concurrency = 1
		var calls atomic.Int32
		cfg.Executor = agentExecutor(func(context.Context, ai.Invocation) (ai.ExecuteResult, error) {
			if calls.Add(1) == 1 {
				panic("executor failed")
			}
			return ai.ExecuteResult{Content: "second"}, nil
		})
		a := startTestAgent(t, cfg)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		stopTestAgent(t, a)
		// The scripted port asks for one settlement retry.
		requests := p.submitted()
		if calls.Load() != 2 || len(requests) != 2 || requests[0].JobID != 2 || requests[1].JobID != 2 ||
			requests[1].Result.Content != "second" {
			t.Fatal(calls.Load(), requests)
		}
	})
}

func TestAgentShutdownAfterFenceLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &scriptedAgentPort{queue: []int{1}, renewOutcome: agentapi.RenewLeaseStaleEpoch}
		cfg, _ := scriptedAgentConfig(t, p)
		resume := make(chan struct{})
		stalled := &stalledStartPort{Port: p, block: true, resume: resume}
		cfg.Port = stalled
		cfg.Executor = agentExecutor(func(context.Context, ai.Invocation) (ai.ExecuteResult, error) {
			t.Error("executed stale attempt")
			return ai.ExecuteResult{}, nil
		})
		ctx, shutdown := context.WithCancel(t.Context())
		defer shutdown()
		a, err := NewAgent(cfg)
		if err != nil {
			t.Fatal(err)
		}
		a.Start(ctx)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		// The renewer lost the fence. Let the blocked start return only after shutdown.
		shutdown()
		close(resume)
		stopTestAgent(t, a)
		if stalled.starts.Load() != 1 || stalled.renewals.Load() != 1 || stalled.releases.Load() != 0 {
			t.Fatal(stalled.starts.Load(), stalled.renewals.Load(), stalled.releases.Load())
		}
	})
}
