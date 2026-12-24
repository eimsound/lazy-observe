package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/eimsound/lazy-observe/internal/account"
	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/alert"
	"github.com/eimsound/lazy-observe/internal/blob"
	appconfig "github.com/eimsound/lazy-observe/internal/config"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/gateway"
	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/storage"
)

func TestIssueAIGatewayTopology(t *testing.T) {
	for _, tc := range []struct {
		topology, mode string
		embedded       bool
	}{
		{appconfig.TopologyAllInOne, "auto", true}, {appconfig.TopologyHA, "auto", false},
		{appconfig.TopologyHA, "embedded", true}, {appconfig.TopologyAllInOne, "external", false},
	} {
		t.Run(
			tc.topology+"/"+tc.mode,
			func(t *testing.T) { testIssueAIGatewayTopology(t, tc.topology, tc.mode, tc.embedded) },
		)
	}
}

func testIssueAIGatewayTopology(t *testing.T, topology, mode string, embedded bool) {
	ctx := t.Context()
	cfg := appconfig.Defaults()
	cfg.Topology = topology
	cfg.AI.Agent.Mode = mode
	cfg.Listen = "127.0.0.1:0"
	cfg.DataDir = t.TempDir()
	cfg.AI.Agent.Concurrency = 3
	box, err := loadSecretBox(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := meta.OpenStore(ctx, cfg.DataDir+"/meta.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	blobs, err := blob.NewLocal(cfg.DataDir + "/blobs")
	if err != nil {
		t.Fatal(err)
	}
	const endpoint = "http://127.0.0.1:1"
	backend, err := storage.New(endpoint, endpoint, endpoint, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.CreateProject(ctx, "HA", "ha")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-26 * time.Hour)
	s.SetDatabaseClockForTest(func() time.Time { return at })
	changes, err := s.ApplyIssueDeltas(
		ctx,
		[]errortrack.IssueDelta{
			{
				ProjectID:   p.ID,
				Fingerprint: "old",
				Title:       "old",
				Level:       "error",
				Count:       1,
				FirstSeen:   at,
				LastSeen:    at,
				AcceptedAt:  at,
				AppliedAt:   at,
				LastEventID: "old",
			},
		},
	)
	if err != nil || len(changes) != 1 {
		t.Fatal(err)
	}
	settings := meta.DefaultAISettings()
	settings.Enabled = true
	settings.Provider, settings.Model = "ollama", "model"
	if err := s.UpsertAISettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	created, err := s.CreateManualIssueAIJob(
		ctx,
		meta.CreateManualIssueAIJobInput{
			ProjectID:      p.ID,
			IssueID:        changes[0].IssueID,
			Actor:          "admin",
			IdempotencyKey: "old",
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate restart after publication, before planning. No channels are configured.
	db, err := sql.Open("sqlite", cfg.DataDir+"/meta.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var noticeID int
	if err := db.QueryRowContext(ctx, `INSERT INTO issue_ai_jobs(project_id,issue_id,trigger,status,completion_notice_state,
 context_cutoff_at,max_attempts,context_budget_bytes,eligible_at,created_at,finished_at,updated_at)
 VALUES(?,?,'automatic','succeeded','pending',?,1,4096,?,?,?,?) RETURNING id`, p.ID, changes[0].IssueID, at, at, at, at, at).
		Scan(&noticeID); err != nil {
		t.Fatal(err)
	}
	alerts := alert.NewService(alert.Config{Store: s})
	defer alerts.Close()
	// With claiming disabled, only the gateway sweeper can expire this job.
	settings.Enabled = false
	if err := s.UpsertAISettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	s.SetDatabaseClockForTest(nil)
	listener, err := openPublicListener(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	base := "http://" + listener.listener.Addr().String()
	gw, err := startGateway(
		cfg,
		slog.Default(),
		serverEssentials{secretBox: box},
		&serverSharedState{},
		&serverMetadata{store: s, blobs: blobs},
		&serverSignalStorage{backend: backend},
		&selfMonitoring{},
		&serverServices{alerts: alerts},
		&internalLoopback{},
		listener,
		nil,
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	drain, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	defer func() {
		http.DefaultClient.CloseIdleConnections()
		shutdown, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		if err := gw.gateway.Drain(shutdown); err != nil {
			t.Error(err)
		}
	}()
	t.Run("job and analysis routes", func(t *testing.T) {
		admin, err := s.CreateUser(ctx, "reader", "password", meta.RoleAdmin)
		if err != nil {
			t.Fatal(err)
		}
		token, err := account.NewMetadataSessions(s).Create(ctx, admin.ID, time.Now(), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for path, field := range map[string]string{
			fmt.Sprintf("/api/issues/%d/ai-analysis", changes[0].IssueID): "analysis",
			fmt.Sprintf("/api/issue-ai/jobs/%d", created.Job.ID):          "status",
		} {
			req, err := http.NewRequestWithContext(drain, http.MethodGet, base+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.AddCookie(&http.Cookie{Name: "lo_session", Value: token})
			req.Header.Set("X-LO-Project", p.Slug)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			err = json.NewDecoder(resp.Body).Decode(&body)
			resp.Body.Close()
			if _, ok := body[field]; !ok || err != nil || resp.StatusCode != 200 {
				t.Fatal(path, resp.StatusCode, body, err)
			}
		}
	})
	for drain.Err() == nil {
		rows, err := s.ListAIAgents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		job, err := s.GetIssueAIJob(ctx, created.Job.ID)
		if err != nil {
			t.Fatal(err)
		}
		notice, err := s.GetIssueAIJob(ctx, noticeID)
		if err != nil {
			t.Fatal(err)
		}
		if notice.CompletionNoticeState == nil || *notice.CompletionNoticeState != "skipped" {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if !embedded && job.Status == "cancelled" {
			if len(rows) != 0 {
				t.Fatal("unexpected embedded agent", rows)
			}
			testExternalGateway(t, s, base, p.ID)
			return
		}
		if embedded && len(rows) == 1 && rows[0].Mode == meta.AIAgentModeEmbedded && rows[0].Concurrency == 3 &&
			job.Status == "cancelled" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("gateway did not reach expected agent and sweep state")
}

func testExternalGateway(t *testing.T, s *meta.Store, base string, projectID int) {
	ctx := t.Context()
	_, token, err := s.CreateAIAgentToken(ctx, "external", "admin")
	if err != nil {
		t.Fatal(err)
	}
	client, err := agentapi.NewClient(agentapi.ClientConfig{PlatformURL: base, Token: agentapi.NewWireSecret(token)})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"register", "claim", "start-attempt", "renew-lease", "complete-attempt", "release"} {
		req, err := http.NewRequestWithContext(ctx, "POST", base+"/api/ai/agent-port/"+op, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Close = true
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 409 || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatal(op, resp.StatusCode)
		}
	}
	settings := meta.DefaultAISettings()
	settings.Enabled = true
	if err := s.UpsertAISettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := range 9 {
		fp := fmt.Sprint("external-", i)
		changes, err := s.ApplyIssueDeltas(
			ctx,
			[]errortrack.IssueDelta{
				{
					ProjectID:   projectID,
					Fingerprint: fp,
					Title:       fp,
					Level:       "error",
					Count:       1,
					FirstSeen:   now,
					LastSeen:    now,
					AcceptedAt:  now,
					AppliedAt:   now,
					LastEventID: fp,
				},
			},
		)
		if err != nil || len(changes) != 1 {
			t.Fatal(err)
		}
		_, err = s.CreateManualIssueAIJob(
			ctx,
			meta.CreateManualIssueAIJobInput{
				ProjectID:      projectID,
				IssueID:        changes[0].IssueID,
				Actor:          "admin",
				IdempotencyKey: fp,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []int{8, 0, 1} {
		owner := "external"
		if i == 2 {
			owner = "another"
		}
		resp, err := client.Claim(
			ctx,
			agentapi.ClaimRequest{ProtocolVersion: agentapi.ProtocolVersion, Owner: owner, Limit: 64},
		)
		if err != nil || len(resp.Claims) != want {
			t.Fatal(resp, err)
		}
	}
}

type gatewayLoopProbe struct {
	agentapi.Port
	registrations, sweeps, stopped atomic.Int32
}

func (p *gatewayLoopProbe) Register(
	ctx context.Context,
	_ agentapi.RegisterRequest,
) (agentapi.RegisterResponse, error) {
	p.registrations.Add(1)
	<-ctx.Done()
	p.stopped.Add(1)
	return agentapi.RegisterResponse{}, ctx.Err()
}

func (*gatewayLoopProbe) Claim(context.Context, agentapi.ClaimRequest) (agentapi.ClaimResponse, error) {
	return agentapi.ClaimResponse{}, nil
}

func (p *gatewayLoopProbe) SweepIssueAIJobs(
	ctx context.Context,
	_ meta.SweepIssueAIJobsInput,
) (meta.SweepIssueAIJobsResult, error) {
	p.sweeps.Add(1)
	<-ctx.Done()
	p.stopped.Add(1)
	return meta.SweepIssueAIJobsResult{}, ctx.Err()
}

func TestIssueAIGatewayLoopShutdown(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "drain"
		if fail {
			name = "listener failure"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg := appconfig.Defaults()
			cfg.DataDir = t.TempDir()
			cfg.Listen = "127.0.0.1:0"
			if fail {
				cfg.Listen = "invalid"
			}
			store, err := meta.OpenStore(ctx, cfg.DataDir+"/meta.db")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			blobs, err := blob.NewLocal(cfg.DataDir + "/blobs")
			if err != nil {
				t.Fatal(err)
			}
			const endpoint = "http://127.0.0.1:1"
			backend, err := storage.New(endpoint, endpoint, endpoint, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			p := &gatewayLoopProbe{}
			a, err := issueai.NewAgent(issueai.AgentConfig{
				Port: p, InstanceID: "shutdown", Executor: ai.NewExecutor(ai.ExecutorConfig{}),
				HeartbeatInterval: time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			sw, err := issueai.NewSweeper(issueai.SweeperConfig{Store: p, Interval: time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close(context.Background())
			defer sw.Close(context.Background())
			waitStarted := func() {
				t.Helper()
				for p.registrations.Load() == 0 || p.sweeps.Load() == 0 {
					select {
					case <-ctx.Done():
						t.Fatal("agent and sweeper did not both start")
					case <-time.After(time.Millisecond):
					}
				}
			}
			build := func(*gateway.Gateway, metric.MeterProvider) (*issueAIRuntime, error) {
				if fail {
					// Start both loops early so failed startup must close the attached runtime.
					a.Start(t.Context())
					sw.Start(t.Context())
					waitStarted()
				}
				return &issueAIRuntime{agent: a, sweeper: sw}, nil
			}
			gw, err := startGatewayWithRuntime(cfg, slog.Default(), serverEssentials{}, &serverSharedState{},
				&serverMetadata{store: store, blobs: blobs}, &serverSignalStorage{backend: backend}, &selfMonitoring{},
				&serverServices{}, &internalLoopback{}, nil, nil, nil, nil, build)
			if fail {
				if err == nil || !strings.Contains(err.Error(), "listen gateway") || gw != nil {
					t.Fatal(gw, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				waitStarted()
				if err := gw.gateway.Drain(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if n := p.stopped.Load(); n != 2 {
				t.Fatalf("only %d of 2 calls exited before shutdown returned", n)
			}
			// Leave the database open across several more heartbeat and sweep intervals.
			time.Sleep(5 * time.Millisecond)
			if p.registrations.Load() != 1 || p.sweeps.Load() != 1 {
				t.Fatal(p.registrations.Load(), p.sweeps.Load())
			}
			if _, err := store.ListAIAgents(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
