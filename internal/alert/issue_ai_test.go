package alert

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestIssueAIAnalysisIsAttachedToPlatformNotification(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	project, err := store.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
		ProjectID: project.ID, Fingerprint: "ai-notification", Title: "CheckoutError", Level: "error",
		Count: 1, FirstSeen: now, LastSeen: now, LastEventID: "event-1",
		AcceptedAt: now, AppliedAt: now,
	}})
	if err != nil || len(changes) != 1 {
		t.Fatalf("changes=%#v err=%v", changes, err)
	}
	if _, err := store.SaveIssueAnalysis(ctx, project.ID, changes[0].IssueID, map[string]any{
		"summary": "database latency likely caused checkout failures",
		"probable_causes": []any{
			map[string]any{"cause": "database latency", "confidence": "high", "evidence": "trace timeout"},
		},
		"suggested_actions": []any{"inspect database latency"},
	}, now); err != nil {
		t.Fatal(err)
	}
	service := NewService(Config{Store: store})
	defer service.Close()
	n := Notification{Project: "alpha", Rule: "new_issue", Status: "firing", Alerts: []Alert{{
		Labels:      map[string]string{"source": "platform", "issue_id": strconv.Itoa(changes[0].IssueID)},
		Annotations: map[string]string{"summary": "CheckoutError"},
	}}}
	attached := service.attachIssueAIAnalysis(ctx, n)
	annotations := attached.Alerts[0].Annotations
	if annotations["ai_summary"] != "database latency likely caused checkout failures" {
		t.Fatalf("ai_summary = %q", annotations["ai_summary"])
	}
	for _, key := range []string{"ai_probable_causes", "ai_suggested_actions"} {
		if _, leaked := annotations[key]; leaked {
			t.Fatalf("notification must carry only ai_summary, got %q: %#v", key, annotations)
		}
	}
	if n.Alerts[0].Annotations["ai_summary"] != "" {
		t.Fatal("attachment mutated the engine-owned annotation map")
	}

	// A regression must not reuse the analysis captured for the original
	// issue: it may no longer describe the new failure.
	regression := n
	regression.Rule = "regression"
	if got := service.attachIssueAIAnalysis(ctx, regression).Alerts[0].Annotations; got["ai_summary"] != "" {
		t.Fatalf("regression notification carried stale AI analysis: %#v", got)
	}
}

func TestChannelPayloadIncludesOnlyIssueAISummary(t *testing.T) {
	n := Notification{Project: "alpha", Rule: "new_issue", Status: "firing", Alerts: []Alert{{
		Labels: map[string]string{"source": "platform", "kind": "new_issue", "issue_id": "1", "level": "error"},
		Annotations: map[string]string{
			"summary":    "CheckoutError",
			"ai_summary": "checkout database timeout",
			// Legacy outbox rows may still carry these; IM channels ignore them.
			"ai_probable_causes":   `[{"cause":"database latency"}]`,
			"ai_suggested_actions": `["inspect database"]`,
		},
	}}}
	for _, kind := range []string{"feishu", "dingtalk", "wecom", "slack"} {
		payload, err := ChannelPayload(kind, n)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(payload, []byte("AI analysis: checkout database timeout")) {
			t.Errorf("%s payload missing AI summary: %s", kind, payload)
		}
		for _, unwanted := range [][]byte{[]byte("database latency"), []byte("inspect database"), []byte("issue_id")} {
			if bytes.Contains(payload, unwanted) {
				t.Errorf("%s payload leaked %q: %s", kind, unwanted, payload)
			}
		}
	}
}

type noticeFixture struct {
	t *testing.T
	*Service
	db                 *sql.DB
	projectID, issueID int
	outcomes           []string
}

func (f *noticeFixture) RecordCompletionNotice(_ context.Context, outcome string) {
	f.outcomes = append(f.outcomes, outcome)
}

func newNoticeFixture(t *testing.T, notify bool, kinds ...string) *noticeFixture {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := meta.OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := s.CreateProject(ctx, "Alpha", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	changes, err := s.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
		ProjectID: p.ID, Fingerprint: "completion", Title: "checkout", Level: "error", Count: 1,
		FirstSeen: now, LastSeen: now, AcceptedAt: now, AppliedAt: now, LastEventID: "event",
	}})
	if err != nil || len(changes) != 1 {
		t.Fatal(changes, err)
	}
	settings := meta.DefaultAISettings()
	settings.Enabled = true
	settings.Provider, settings.Model = "ollama", "model"
	if err := s.UpsertAISettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	cfg := meta.DefaultProjectAIConfig(p.ID)
	cfg.AutomaticIssueAnalysisEnabled = true
	cfg.NotifyOnAutomaticAnalysis = notify
	if _, err := s.UpsertProjectAIConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, kind := range kinds {
		ch, err := s.CreateNotificationChannel(
			ctx,
			meta.NotificationChannelCreate{ProjectSlug: p.Slug, Name: kind, Type: kind, Config: map[string]any{}},
		)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ch.ID)
	}
	if _, err := s.PutProjectAlertConfig(ctx, p.ID, meta.ProjectAlertConfigUpdate{ChannelIDs: ids}); err != nil {
		t.Fatal(err)
	}
	// Leave the outbox worker stopped so the test can inspect the exact durable entries.
	svc := &Service{store: s, now: time.Now, stormThreshold: 1, cfgCache: make(map[int]cachedPlatformConfig)}
	return &noticeFixture{t: t, Service: svc, db: db, projectID: p.ID, issueID: changes[0].IssueID}
}

func (f *noticeFixture) publish(automatic bool) int {
	t := f.t
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	f.store.SetDatabaseClockForTest(func() time.Time { return now })
	defer f.store.SetDatabaseClockForTest(nil)
	summary := "manual refresh"
	if automatic {
		summary = "automatic\nsummary"
		if _, err := f.store.CreateAutomaticIssueAIJob(
			ctx,
			meta.CreateAutomaticIssueAIJobInput{ProjectID: f.projectID, IssueID: f.issueID, LifecycleEventID: 42},
		); err != nil {
			t.Fatal(err)
		}
		now = now.Add(meta.IssueAIAutomaticSettlingDelay)
	} else if _, err := f.store.CreateManualIssueAIJob(ctx, meta.CreateManualIssueAIJobInput{ProjectID: f.projectID, IssueID: f.issueID, Actor: "admin", IdempotencyKey: "refresh"}); err != nil {
		t.Fatal(err)
	}
	claimed, err := f.store.ClaimIssueAIJobs(ctx, meta.ClaimIssueAIJobsInput{
		Owner:                    "owner",
		Limit:                    1,
		LeaseDuration:            time.Minute,
		MaxInFlightPerOwner:      1,
		LeaseLostRetryDelay:      time.Second,
		PrepareFailureRetryDelay: time.Second,
		SweepLimit:               1,
	})
	if err != nil || len(claimed.Claims) != 1 {
		t.Fatal(claimed, err)
	}
	claim := claimed.Claims[0]
	start, err := f.store.StartIssueAIAttempt(ctx, meta.StartIssueAIAttemptInput{
		JobID:                 claim.Job.ID,
		Owner:                 "owner",
		ClaimEpoch:            claim.ClaimEpoch,
		BudgetExhaustedReason: meta.IssueAITerminalReasonBudgetExhausted,
		Invocation: meta.IssueAIAttemptInvocationInput{
			Provider:              "ollama",
			Model:                 "test",
			Protocol:              "ollama",
			BaseURL:               "http://localhost",
			Messages:              json.RawMessage(`[]`),
			ModelParams:           json.RawMessage(`{}`),
			ConnectTimeoutSeconds: 3,
			TotalTimeoutSeconds:   60,
			MaxResponseBytes:      1024,
		},
		Snapshot: &meta.IssueAIContextSnapshotInput{
			ContextText:      "test",
			ContextBytes:     4,
			Digest:           "snapshot",
			OmissionManifest: json.RawMessage(`{}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(
		`{"summary":%q,"probable_causes":[{"cause":"secret cause","confidence":"high","evidence":"private trace"}],"suggested_actions":["secret action"]}`,
		summary,
	)
	done, err := f.store.CompleteIssueAIAttempt(ctx, meta.CompleteIssueAIAttemptInput{
		JobID:           claim.Job.ID,
		AttemptID:       start.Attempt.ID,
		Owner:           "owner",
		ClaimEpoch:      claim.ClaimEpoch,
		Kind:            meta.IssueAICompleteSuccess,
		ResponseContent: &raw,
		Projection:      json.RawMessage(raw),
	})
	if err != nil || !done.Published {
		t.Fatal(done, err)
	}
	return claim.Job.ID
}

func (f *noticeFixture) rows(want int) []meta.NotificationOutboxView {
	f.t.Helper()
	rows, err := f.store.ListNotificationOutbox(
		f.t.Context(),
		meta.NotificationOutboxListOptions{ProjectID: f.projectID},
	)
	if err != nil || len(rows) != want {
		f.t.Fatalf("outbox=%v want %d err=%v", rows, want, err)
	}
	return rows
}
func (f *noticeFixture) check(jobID int, state string, outcomes ...string) {
	f.t.Helper()
	job, err := f.store.GetIssueAIJob(f.t.Context(), jobID)
	got := ""
	if job.CompletionNoticeState != nil {
		got = string(*job.CompletionNoticeState)
	}
	if err != nil || job.Status != "succeeded" || got != state || !slices.Equal(f.outcomes, outcomes) {
		f.t.Fatalf("status=%s notice=%q metrics=%v err=%v", job.Status, got, f.outcomes, err)
	}
}
func (f *noticeFixture) exec(query string) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query); err != nil {
		f.t.Fatal(err)
	}
}
func (f *noticeFixture) firingRules() {
	t := f.t
	ctx := t.Context()
	if _, err := f.store.HeartbeatAlertEngine(ctx, "member", time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Outage", "Latency", "Errors"} {
		rule, err := f.CreateRule(ctx, RuleInput{Project: "alpha", Name: name, Expr: "up == 0", Severity: "critical"})
		if err != nil {
			t.Fatal(err)
		}
		lease, err := f.store.AcquireAlertRuleLease(ctx, rule.ID, "member", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := f.store.PutAlertRuleState(
			ctx,
			meta.AlertRuleState{
				RuleID:          rule.ID,
				Fingerprint:     name,
				Status:          "firing",
				FiringSince:     &now,
				LastEvaluatedAt: now,
				Labels:          map[string]string{"alertname": name, "project_id": "alpha"},
				Annotations:     map[string]string{},
			},
			"member",
			lease.Epoch,
		); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIssueAICompletionNotice(t *testing.T) {
	ctx := t.Context()
	kinds := []string{"feishu", "dingtalk", "wecom", "slack", "smtp", "webhook"}
	f := newNoticeFixture(t, true, kinds...)
	jobID := f.publish(true)
	f.check(jobID, "pending")
	manual := f.publish(false)
	f.check(manual, "")
	issue, err := f.store.GetIssue(ctx, f.projectID, f.issueID)
	if err != nil || issue.AIAnalysis["summary"] != "manual refresh" {
		t.Fatal(issue, err)
	}
	f.firingRules()
	for range 2 {
		if err := f.ProcessPendingIssueAICompletionNotices(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	f.check(jobID, "enqueued", "enqueued")
	for _, row := range f.rows(len(kinds)) {
		item, err := f.store.NotificationOutboxItem(ctx, row.ID)
		if err != nil || item.IdempotencyKey != fmt.Sprintf("issue-ai-completed:%d:%d", jobID, row.ChannelID) ||
			item.RuleID != nil ||
			item.Priority != 0 ||
			item.OrderingKey != "" {
			t.Fatal(item, err)
		}
		var n Notification
		if err := json.Unmarshal(
			item.Payload,
			&n,
		); err != nil || n.Rule != "issue_ai_analysis" || n.Storm != nil ||
			len(n.Alerts) != 1 {
			t.Fatal(n, err)
		}
		a := n.Alerts[0]
		if len(a.Annotations) != 1 || a.Annotations["ai_summary"] != "automatic summary" ||
			a.Labels["level"] != "error" ||
			a.Status != "firing" {
			t.Fatal(a)
		}
		n = NotificationLinks("https://console.example", n)
		link := fmt.Sprintf("https://console.example/issues/%d?project=alpha", f.issueID)
		if n.URL != link || n.Alerts[0].URL != link {
			t.Fatal(n)
		}
		var payload []byte
		if row.ChannelType == "smtp" {
			payload = EmailPayload("sender", []string{"receiver"}, n)
		} else {
			payload, err = ChannelPayload(row.ChannelType, n)
		}
		want := "AI analysis: automatic summary"
		if row.ChannelType == "webhook" {
			want = "automatic summary"
		}
		if err != nil || !strings.Contains(string(payload), link) || !strings.Contains(string(payload), want) {
			t.Fatalf("%s %s %v", row.ChannelType, payload, err)
		}
		for _, bad := range []string{"manual refresh", "secret cause", "secret action", "probable_causes", "suggested_actions", "issue_id="} {
			if strings.Contains(string(payload), bad) {
				t.Fatalf("%s leaked %s: %s", row.ChannelType, bad, payload)
			}
		}
	}
}

func TestIssueAICompletionNoticeDefaultOffAndLifecycle(t *testing.T) {
	ctx := t.Context()
	f := newNoticeFixture(t, false, "webhook")
	cfg, _, err := f.store.ProjectAlertPolicy(ctx, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.PutProjectAlertConfig(
		ctx,
		f.projectID,
		meta.ProjectAlertConfigUpdate{NewIssue: true, Regression: true, ChannelIDs: []int{cfg.Channels[0].ID}},
	); err != nil {
		t.Fatal(err)
	}
	change := errortrack.IssueChange{
		ProjectID:   f.projectID,
		IssueID:     f.issueID,
		Kind:        "new_issue",
		LifecycleID: 42,
		SeenAt:      time.Now(),
		Title:       "checkout",
		Level:       "error",
	}
	if err := f.HandleIssueChange(ctx, change); err != nil {
		t.Fatal(err)
	}
	f.rows(1)
	jobID := f.publish(true)
	if err := f.ProcessPendingIssueAICompletionNotices(ctx, f); err != nil {
		t.Fatal(err)
	}
	f.check(jobID, "")
	f.rows(1)
	change.Kind = "regression"
	change.LifecycleID++
	if err := f.HandleIssueChange(ctx, change); err != nil {
		t.Fatal(err)
	}
	for i, row := range f.rows(2) {
		item, err := f.store.NotificationOutboxItem(ctx, row.ID)
		var n Notification
		if err != nil || json.Unmarshal(item.Payload, &n) != nil || n.Rule != []string{"regression", "new_issue"}[i] ||
			len(n.Alerts) != 1 ||
			n.Alerts[0].Annotations["ai_summary"] != "" {
			t.Fatal(n, err)
		}
	}
}

func TestIssueAICompletionNoticeSkipped(t *testing.T) {
	for _, reason := range []string{"disabled", "silence", "inhibition", "invalid", "missing", "null"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			f := newNoticeFixture(t, true, "webhook")
			id := f.publish(true)
			var err error
			switch reason {
			case "disabled":
				f.exec("UPDATE notification_channels SET enabled=FALSE")
			case "silence":
				_, err = f.CreateSilence(
					ctx,
					SilenceInput{
						Project:  "alpha",
						Matchers: []Matcher{{Name: "kind", Op: "=", Value: "issue_ai_analysis"}},
						StartsAt: time.Now().Add(-time.Hour),
						EndsAt:   time.Now().Add(time.Hour),
						Creator:  "admin",
					},
				)
			case "inhibition":
				f.firingRules()
				_, err = f.CreateInhibitionRule(
					ctx,
					InhibitionRuleInput{
						Project:        "alpha",
						SourceMatchers: []Matcher{{Name: "alertname", Op: "=", Value: "Outage"}},
						TargetMatchers: []Matcher{{Name: "kind", Op: "=", Value: "issue_ai_analysis"}},
						EqualLabels:    []string{"project_id"},
					},
				)
			case "invalid":
				f.exec("UPDATE issue_ai_attempts SET response_content='malformed'")
			case "missing":
				f.exec("DELETE FROM issue_ai_attempts")
			case "null":
				f.exec("UPDATE issue_ai_attempts SET response_content=NULL")
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := f.ProcessPendingIssueAICompletionNotices(ctx, f); err != nil {
				t.Fatal(err)
			}
			f.check(id, "skipped", "skipped")
			f.rows(0)
		})
	}
}

func TestIssueAICompletionNoticeRetry(t *testing.T) {
	for _, tc := range []struct {
		name, fail, restore string
		rows                int
	}{
		{"read", "ALTER TABLE issue_ai_attempts RENAME TO unavailable", "ALTER TABLE unavailable RENAME TO issue_ai_attempts", 0},
		{"enqueue", `CREATE TRIGGER fail BEFORE INSERT ON notification_outbox BEGIN SELECT RAISE(ABORT,'unavailable'); END`, "DROP TRIGGER fail", 0},
		{"mark after enqueue", `CREATE TRIGGER fail BEFORE UPDATE OF completion_notice_state ON issue_ai_jobs BEGIN SELECT RAISE(ABORT,'unavailable'); END`, "DROP TRIGGER fail", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newNoticeFixture(t, true, "webhook")
			id := f.publish(true)
			f.exec(tc.fail)
			if err := f.ProcessPendingIssueAICompletionNotices(ctx, f); err == nil {
				t.Fatal("expected sweep error")
			}
			f.check(id, "pending", "error")
			f.rows(tc.rows)
			f.exec(tc.restore)
			if err := f.ProcessPendingIssueAICompletionNotices(ctx, f); err != nil {
				t.Fatal(err)
			}
			f.check(id, "enqueued", "error", "enqueued")
			f.rows(1)
		})
	}
}

func TestIssueAICompletionNoticeConcurrentDeletion(t *testing.T) {
	for _, channels := range [][]string{nil, {"webhook"}} {
		f := newNoticeFixture(t, true, channels...)
		f.publish(true)
		// Simulate deletion after planning, just before either mark operation.
		f.exec(`CREATE TRIGGER disappear BEFORE UPDATE OF completion_notice_state ON issue_ai_jobs
			BEGIN DELETE FROM issues WHERE id = OLD.issue_id; SELECT RAISE(IGNORE); END`)
		if err := f.ProcessPendingIssueAICompletionNotices(t.Context(), f); err != nil || len(f.outcomes) != 0 {
			t.Fatalf("channels=%v outcomes=%v err=%v", channels, f.outcomes, err)
		}
		f.rows(len(channels))
	}
}

func TestCustomRuleNamedIssueAIAnalysisKeepsLabels(t *testing.T) {
	view := buildNotificationView(Notification{Rule: issueAIAnalysisKind, Alerts: []Alert{{
		Labels: map[string]string{"region": "west"}, Annotations: map[string]string{"ai_summary": "text"},
	}}})
	if !strings.Contains(strings.Join(view.Lines, " "), "west") {
		t.Fatal(view)
	}
}
