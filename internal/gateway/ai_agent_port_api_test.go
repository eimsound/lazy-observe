package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestAgentPortIsolation(t *testing.T) {
	f := newManualFixture(t, Config{MetricsEndpoint: MetricsEndpointConfig{Enabled: true, BearerToken: "scrape"}})
	ctx, s := t.Context(), f.store
	_, valid, err := s.CreateAIAgentToken(ctx, "test", "admin")
	if err != nil {
		t.Fatal(err)
	}
	info, revoked, err := s.CreateAIAgentToken(ctx, "old", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAIAgentTokenByID(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	admin := mustUserID(t, s, "manual-admin")
	_, user, err := s.CreateUserAPIToken(ctx, admin, "admin")
	if err != nil {
		t.Fatal(err)
	}
	project, err := s.CreateProjectAPIToken(ctx, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, upload, err := s.CreateSourceMapUploadToken(ctx, f.project.ID, "ci")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, reg := range f.gw.registeredRoutes {
		if reg.policy.auth == authPublic {
			continue
		}
		method := reg.method
		if method == routeMethodAll {
			method = http.MethodGet
		}
		path := samplePathForRoute(reg.path, f.project.ID, 0, admin)
		agent := reg.policy.auth == authAgentToken
		check := func(token, body string, want int, code string) {
			t.Helper()
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if token == "cookie" {
				req.AddCookie(f.admin)
			} else if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp := mustTestRequest(t, f.gw.App(), req)
			raw := readBody(resp)
			var msg struct{ Code string }
			_ = json.Unmarshal(raw, &msg)
			if resp.StatusCode != want || code != "" && msg.Code != code ||
				agent && resp.Header.Get("Cache-Control") != "no-store" {
				t.Errorf(
					"%s %s got %d %q cache=%q want %d %q",
					method,
					path,
					resp.StatusCode,
					msg.Code,
					resp.Header.Get("Cache-Control"),
					want,
					code,
				)
			}
		}
		if !agent {
			check(valid, "{}", 403, "agent_only_token")
			continue
		}
		count++
		for _, tok := range []string{user, project, upload} {
			check(tok, "{}", 403, "agent_token_required")
		}
		for _, tok := range []string{"", "cookie", "loa_invalid", revoked} {
			check(tok, "{}", 401, "")
		}
		check(valid, `{"token_id":42}`, 400, "invalid_request")
		check(valid, "{}", 503, "transient")
	}
	if count != 6 {
		t.Fatalf("got %d agent endpoints", count)
	}
}

const agentOutput = `{"summary":"published","probable_causes":[{"cause":"timeout","confidence":"high","evidence":"private-evidence"}],"suggested_actions":["check"]}`

func externalPort(t *testing.T, f *manualFixture) (agentapi.Port, int) {
	t.Helper()
	port, err := issueai.NewPlatformPort(
		issueai.PlatformPortConfig{
			Store:               f.store,
			Registry:            issueai.NewMetaAgentRegistry(f.store),
			Snapshots:           &disableTestProvider{store: f.store},
			IsSQLite:            true,
			MaxInFlightPerOwner: 64,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	f.gw.AttachIssueAIAgentPort(port)
	info, value, err := f.store.CreateAIAgentToken(t.Context(), "external", "admin")
	if err != nil {
		t.Fatal(err)
	}
	client, err := agentapi.NewClient(
		agentapi.ClientConfig{
			PlatformURL: "http://" + startTCPTestGateway(t, f.gw),
			Token:       agentapi.NewWireSecret(value),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	return client, info.ID
}

func TestAgentPortTakeover(t *testing.T) {
	ctx := t.Context()
	f := newManualFixture(t, Config{})
	settings := meta.DefaultAISettings()
	settings.Enabled, settings.Provider, settings.Model = true, "ollama", "model"
	if err := f.store.UpsertAISettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	f.post("takeover", 202)
	client, id := externalPort(t, f)
	const v = agentapi.ProtocolVersion
	reg, err := client.Register(
		ctx,
		agentapi.RegisterRequest{
			ProtocolVersion: v,
			Name:            "agent",
			InstanceID:      "old",
			Version:         "1",
			Mode:            meta.AIAgentModeEmbedded,
			Concurrency:     1,
		},
	)
	if err != nil || reg.Mode != meta.AIAgentModeExternal {
		t.Fatal(reg, err)
	}
	rows, err := f.store.ListAIAgents(ctx)
	if err != nil || len(rows) != 1 || rows[0].TokenID == nil || *rows[0].TokenID != id {
		t.Fatal(rows, err)
	}
	_, claimErr := client.Claim(ctx, agentapi.ClaimRequest{})
	_, startErr := client.StartAttempt(ctx, agentapi.StartAttemptRequest{})
	_, renewErr := client.RenewLease(ctx, agentapi.RenewLeaseRequest{})
	for _, err := range []error{claimErr, startErr, renewErr} {
		pe, ok := errors.AsType[*agentapi.PortError](err)
		if !ok || !agentapi.IsProtocolMismatch(err) || !pe.Retryable || pe.ExpectedProtocolVersion != v {
			t.Fatal(err)
		}
	}
	claim := func(owner string, n int) agentapi.ClaimedJob {
		t.Helper()
		resp, err := client.Claim(ctx, agentapi.ClaimRequest{ProtocolVersion: v, Owner: owner, Limit: 1})
		if err != nil || len(resp.Claims) != n {
			t.Fatal(resp, err)
		}
		if n == 0 {
			return agentapi.ClaimedJob{}
		}
		return resp.Claims[0]
	}
	start := func(owner string) agentapi.CompleteAttemptRequest {
		job := claim(owner, 1)
		resp, err := client.StartAttempt(
			ctx,
			agentapi.StartAttemptRequest{
				ProtocolVersion: v,
				JobID:           job.JobID,
				ClaimEpoch:      job.ClaimEpoch,
				Owner:           owner,
			},
		)
		if err != nil || resp.Outcome != agentapi.StartAttemptStarted || resp.Invocation == nil {
			t.Fatal(resp, err)
		}
		return agentapi.CompleteAttemptRequest{
			ProtocolVersion: v,
			Owner:           owner,
			JobID:           job.JobID,
			ClaimEpoch:      job.ClaimEpoch,
			AttemptID:       resp.AttemptID,
			Result: &ai.ExecuteResult{
				HTTPStatus:   200,
				Content:      agentOutput,
				FinishReason: ai.FinishReason{Category: "stop", Raw: "stop"},
			},
		}
	}
	job := claim("old", 1)
	release, err := client.Release(
		ctx,
		agentapi.ReleaseRequest{ProtocolVersion: v, Owner: "old", JobID: job.JobID, ClaimEpoch: job.ClaimEpoch},
	)
	if err != nil || release.Outcome != agentapi.ReleaseReleased {
		t.Fatal(release, err)
	}
	old := start("old")
	// Simulate process loss after starting an attempt. Claim first sweeps the
	// expired lease, then observes the infrastructure retry delay.
	now := time.Now().Add(time.Minute)
	f.store.SetDatabaseClockForTest(func() time.Time { return now })
	claim("new", 0)
	f.store.SetDatabaseClockForTest(func() time.Time { return now.Add(time.Minute) })
	next := start("new")
	if next.ClaimEpoch <= old.ClaimEpoch {
		t.Fatal("epoch did not advance")
	}
	late, err := client.CompleteAttempt(ctx, old)
	if err != nil || late.Published || (late.Outcome != agentapi.CompleteAttemptStaleEpoch) {
		t.Fatal(late, err)
	}
	result, err := client.CompleteAttempt(ctx, next)
	if err != nil || !result.Published || result.JobStatus != "succeeded" {
		t.Fatal(result, err)
	}
}

type settlementProbe struct {
	agentapi.Port
	claims, renewals, attempts atomic.Int32
	submissions                chan agentapi.CompleteAttemptRequest
	results                    chan error
}

func (p *settlementProbe) Claim(ctx context.Context, r agentapi.ClaimRequest) (agentapi.ClaimResponse, error) {
	p.claims.Add(1)
	return p.Port.Claim(ctx, r)
}

func (p *settlementProbe) RenewLease(
	ctx context.Context,
	r agentapi.RenewLeaseRequest,
) (agentapi.RenewLeaseResponse, error) {
	r.ProtocolVersion = "future"
	resp, err := p.Port.RenewLease(ctx, r)
	if agentapi.IsProtocolMismatch(err) {
		p.renewals.Add(1)
	}
	return resp, err
}

func (p *settlementProbe) CompleteAttempt(
	ctx context.Context,
	r agentapi.CompleteAttemptRequest,
) (agentapi.CompleteAttemptResponse, error) {
	select {
	case p.submissions <- r:
	case <-ctx.Done():
		return agentapi.CompleteAttemptResponse{}, ctx.Err()
	}
	if p.attempts.Add(1) == 1 {
		r.ProtocolVersion = "future"
	}
	resp, err := p.Port.CompleteAttempt(ctx, r)
	select {
	case p.results <- err:
	case <-ctx.Done():
	}
	return resp, err
}

type rejectingPort struct{ agentapi.Port }

func (rejectingPort) CompleteAttempt(
	context.Context,
	agentapi.CompleteAttemptRequest,
) (agentapi.CompleteAttemptResponse, error) {
	return agentapi.CompleteAttemptResponse{}, &agentapi.PortError{Code: agentapi.PortErrorRejected}
}

func TestAgentPortBackpressure(t *testing.T) {
	for _, outcome := range []string{"success", "reject", "revoke"} {
		t.Run(outcome, func(t *testing.T) {
			f := newManualFixture(t, Config{})
			f.post("response", 202)
			client, id := externalPort(t, f)
			p := &settlementProbe{
				Port:        client,
				submissions: make(chan agentapi.CompleteAttemptRequest, 3),
				results:     make(chan error, 3),
			}
			provider := &manualExecutor{make(chan struct{}, 2), make(chan string, 1)}
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			defer mp.Shutdown(context.Background())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			paused, retry := make(chan struct{}, 1), make(chan struct{})
			interval := 5 * time.Millisecond
			if outcome == "revoke" {
				interval = time.Second * 5
			}
			a, err := issueai.NewAgent(
				issueai.AgentConfig{
					Port:               p,
					Executor:           provider,
					Mode:               meta.AIAgentModeExternal,
					InstanceID:         "external",
					Concurrency:        2,
					LeaseRenewInterval: interval,
					Metrics:            issueai.NewAgentMetrics(mp),
					Backoff: func(int) time.Duration {
						select {
						case paused <- struct{}{}:
						default:
						}
						select {
						case <-retry:
						case <-ctx.Done():
						}
						return time.Millisecond * 50
					},
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			a.Start(ctx)
			defer func() { cancel(); _ = a.Close(context.Background()) }()
			// Delay the result until the initial partial claim has triggered its refill.
			for p.claims.Load() < 2 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			provider.output <- agentOutput
			select {
			case <-paused:
			case <-ctx.Done():
				t.Fatal("no backpressure")
			}
			if len(p.results) != 1 {
				t.Fatal("not paused on settlement")
			}
			before := p.claims.Load()
			a.Wake()
			if outcome == "revoke" {
				if err := f.store.RevokeAIAgentTokenByID(ctx, id); err != nil {
					t.Fatal(err)
				}
			} else {
				for p.renewals.Load() < 2 && ctx.Err() == nil {
					time.Sleep(time.Millisecond)
				}
				if outcome == "reject" {
					f.gw.AttachIssueAIAgentPort(rejectingPort{f.gw.issueAIAgentPort})
				}
			}
			if p.claims.Load() != before {
				t.Fatal("claimed while settling")
			}
			close(retry)
			for (len(p.results) < 2 || p.claims.Load() <= before) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			if ctx.Err() != nil {
				t.Fatal("claiming did not resume")
			}
			if !agentapi.IsProtocolMismatch(<-p.results) || !reflect.DeepEqual(<-p.submissions, <-p.submissions) ||
				len(provider.started) != 1 {
				t.Fatal("lost or repeated provider response")
			}
			err = <-p.results
			if outcome == "success" && err != nil || outcome == "reject" && !agentapi.IsExplicitReject(err) ||
				outcome == "revoke" && !agentapi.IsAuthRejected(err) {
				t.Fatal(outcome, err)
			}
			issue, err := f.store.GetIssue(ctx, f.project.ID, f.id)
			if err != nil || (issue.AIAnalysis["summary"] == "published") != (outcome == "success") {
				t.Fatal(issue, err)
			}
			var data metricdata.ResourceMetrics
			if err := reader.Collect(ctx, &data); err != nil {
				t.Fatal(err)
			}
			for _, scope := range data.ScopeMetrics {
				for _, m := range scope.Metrics {
					if strings.HasSuffix(m.Name, "renew_failures") {
						t.Fatal("protocol mismatch recorded as renewal failure")
					}
				}
			}
		})
	}
}
