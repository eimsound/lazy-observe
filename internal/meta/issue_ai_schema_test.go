package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/db/ent/aiagent"
	"github.com/eimsound/lazy-observe/internal/db/ent/alertrule"
	"github.com/eimsound/lazy-observe/internal/db/ent/issue"
	"github.com/eimsound/lazy-observe/internal/db/ent/issueaiattempt"
	"github.com/eimsound/lazy-observe/internal/db/ent/issueaiattemptevent"
	"github.com/eimsound/lazy-observe/internal/db/ent/issueaijob"
	"github.com/eimsound/lazy-observe/internal/db/ent/notificationchannel"
	"github.com/eimsound/lazy-observe/internal/errortrack"
)

func seedIssueForAITest(
	t *testing.T,
	store *Store,
	projectID int,
	fp string,
	status issue.Status,
	seenAt time.Time,
) int {
	t.Helper()
	ctx := context.Background()
	row, err := store.client.Issue.Create().
		SetProjectID(projectID).
		SetFingerprint(fp).
		SetTitle("TypeError: " + fp).
		SetLevel("error").
		SetStatus(status).
		SetCount(1).
		SetUserCount(1).
		SetUserBitmap(1).
		SetFirstSeen(seenAt).
		SetLastSeen(seenAt).
		SetStatusChangedAt(seenAt).
		SetLastEventID("evt-" + fp).
		Save(ctx)
	if err != nil {
		t.Fatalf("create issue %s: %v", fp, err)
	}
	return row.ID
}

func seedFullIssueAIJobGraph(
	t *testing.T,
	store *Store,
	projectID, issueID int,
	idempotencyKey string,
	lifecycleEventID *int,
	now time.Time,
) (jobID, attemptID int) {
	t.Helper()
	ctx := context.Background()
	b := store.client.IssueAIJob.Create().
		SetProjectID(projectID).
		SetIssueID(issueID).
		SetTrigger(issueaijob.TriggerAutomatic).
		SetStatus(issueaijob.StatusSucceeded).
		SetContextCutoffAt(now).
		SetMaxAttempts(2).
		SetContextBudgetBytes(24576).
		SetAttemptsUsed(1).
		SetEligibleAt(now).
		SetClaimEpoch(1).
		SetCompletionNoticeState(issueaijob.CompletionNoticeStatePending).
		SetCreatedAt(now).
		SetStartedAt(now).
		SetFinishedAt(now.Add(time.Second)).
		SetUpdatedAt(now.Add(time.Second))
	if lifecycleEventID != nil {
		b.SetLifecycleEventID(*lifecycleEventID)
	}
	jobRow, err := b.Save(ctx)
	if err != nil {
		t.Fatalf("create succeeded job: %v", err)
	}

	if _, err := store.client.IssueAIJobRequest.Create().
		SetProjectID(projectID).
		SetActor("alice").
		SetIdempotencyKey(idempotencyKey).
		SetIssueID(issueID).
		SetJobID(jobRow.ID).
		SetCoalesced(false).
		SetCreatedAt(now).
		Save(ctx); err != nil {
		t.Fatalf("create job request: %v", err)
	}

	if _, err := store.client.IssueAIContextSnapshot.Create().
		SetJobID(jobRow.ID).
		SetContextText(`{"issue":"boom"}`).
		SetDigest(strings.Repeat("a", 64)).
		SetOmissionManifest(json.RawMessage(`{"occurrences":{"included":1,"omitted":0}}`)).
		SetContextBytes(16).
		SetCreatedAt(now).
		Save(ctx); err != nil {
		t.Fatalf("create context snapshot: %v", err)
	}

	attemptRow, err := store.client.IssueAIAttempt.Create().
		SetJobID(jobRow.ID).
		SetSeq(1).
		SetClaimEpoch(1).
		SetStatus(issueaiattempt.StatusSucceeded).
		SetSystemPrompt("You are an issue analyzer.").
		SetMessages(json.RawMessage(`[{"role":"user","content":"analyze"}]`)).
		SetModelParams(map[string]any{"temperature": 0.1}).
		SetProvider("deepseek").
		SetModel("deepseek-reasoner").
		SetThinkingConfig(map[string]any{"type": "enabled", "reasoning_effort": "high"}).
		SetBaseURL("https://api.deepseek.com").
		SetProtocol("openai_compatible").
		SetConnectTimeoutSeconds(3).
		SetTotalTimeoutSeconds(300).
		SetMaxResponseBytes(8 << 20).
		SetResponseContent(`{"summary":"null deref"}`).
		SetResponseReasoning("checked stack trace").
		SetRawUsage(`{"z_raw":  12, "a_raw": 34}`).
		SetInputTokens(12).
		SetOutputTokens(34).
		SetProviderRequestID("req-123").
		SetFinishReason("stop").
		SetStartedAt(now).
		SetFinishedAt(now.Add(time.Second)).
		Save(ctx)
	if err != nil {
		t.Fatalf("create attempt: %v", err)
	}

	if _, err := store.client.IssueAIAttemptEvent.Create().
		SetAttemptID(attemptRow.ID).
		SetSeq(1).
		SetKind(issueaiattemptevent.KindReasoning).
		SetData("checked stack trace").
		SetCreatedAt(now).
		Save(ctx); err != nil {
		t.Fatalf("create reasoning event: %v", err)
	}
	if _, err := store.client.IssueAIAttemptEvent.Create().
		SetAttemptID(attemptRow.ID).
		SetSeq(2).
		SetKind(issueaiattemptevent.KindContent).
		SetData(`{"summary":"null deref"}`).
		SetCreatedAt(now).
		Save(ctx); err != nil {
		t.Fatalf("create content event: %v", err)
	}

	if _, err := store.client.Issue.UpdateOneID(issueID).
		SetAiAnalysis(map[string]any{"summary": "null deref"}).
		SetAiAnalysisAt(now.Add(time.Second)).
		SetAiAnalysisJobID(jobRow.ID).
		Save(ctx); err != nil {
		t.Fatalf("update issue projection: %v", err)
	}

	return jobRow.ID, attemptRow.ID
}

func countTableRows(t *testing.T, store *Store, query string, args ...any) int {
	t.Helper()
	var count int
	if err := store.db.QueryRowContext(context.Background(), bind(store.dialect, query), args...).
		Scan(&count); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return count
}

func TestIssueAISchemaEntCRUDUniquenessAndConstraints(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		now := time.Date(2026, 12, 20, 12, 0, 0, 123000000, time.UTC)

		p1, err := store.CreateProject(ctx, "Alpha", "ai-alpha")
		if err != nil {
			t.Fatal(err)
		}
		p2, err := store.CreateProject(ctx, "Beta", "ai-beta")
		if err != nil {
			t.Fatal(err)
		}

		// 1. project_ai_configs defaults and uniqueness.
		cfg, err := store.client.ProjectAIConfig.Create().SetProjectID(p1.ID).Save(ctx)
		if err != nil {
			t.Fatalf("create project_ai_configs: %v", err)
		}
		if cfg.AutomaticIssueAnalysisEnabled || cfg.AutomaticDailyLimit != 20 || cfg.NotifyOnAutomaticAnalysis {
			t.Fatalf("unexpected project_ai_configs defaults: %+v", cfg)
		}
		if _, err := store.client.ProjectAIConfig.Create().SetProjectID(p1.ID).Save(ctx); err == nil {
			t.Fatal("expected duplicate project_ai_configs.project_id to fail")
		}
		// 64-bit range consistency across dialects (> 2^31) and lower-bound CHECK.
		const largeLimit int64 = 3_000_000_000
		updatedCfg, err := store.client.ProjectAIConfig.UpdateOneID(cfg.ID).
			SetAutomaticDailyLimit(largeLimit).
			Save(ctx)
		if err != nil {
			t.Fatalf("set large project_ai_configs.automatic_daily_limit=%d: %v", largeLimit, err)
		}
		if updatedCfg.AutomaticDailyLimit != largeLimit {
			t.Fatalf("automatic_daily_limit=%d, want %d", updatedCfg.AutomaticDailyLimit, largeLimit)
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(store.dialect, `UPDATE project_ai_configs SET automatic_daily_limit = -1 WHERE id = ?`),
			cfg.ID,
		); err == nil {
			t.Fatal("expected negative project_ai_configs.automatic_daily_limit to fail CHECK")
		}

		// 2. ai_settings new defaults via existing UpsertAISettings path + bounds checks.
		if err := store.UpsertAISettings(ctx, AISettings{
			Enabled:   false,
			Provider:  "deepseek",
			Model:     "deepseek-chat",
			UpdatedAt: now,
			UpdatedBy: "admin",
		}); err != nil {
			t.Fatalf("UpsertAISettings: %v", err)
		}
		aiRow, err := store.client.AISetting.Get(ctx, aiSettingsRowID)
		if err != nil {
			t.Fatalf("get ai_settings via Ent: %v", err)
		}
		if aiRow.IssueAnalysisRetryCount != 1 ||
			aiRow.IssueAnalysisContextBudgetBytes != 24576 ||
			aiRow.IssueAnalysisHistoryRetentionDays != nil ||
			aiRow.IssueAnalysisMaxOutputTokens != nil ||
			aiRow.IssueAnalysisConnectTimeoutSeconds != 3 ||
			aiRow.IssueAnalysisTotalTimeoutSeconds != 300 ||
			len(aiRow.ProviderSettings) != 0 {
			t.Fatalf("unexpected ai_settings defaults: %+v", aiRow)
		}
		for _, tc := range []struct {
			name string
			sql  string
		}{
			{"retry_count_too_high", `UPDATE ai_settings SET issue_analysis_retry_count = 6 WHERE id = 1`},
			{"retry_count_negative", `UPDATE ai_settings SET issue_analysis_retry_count = -1 WHERE id = 1`},
			{"budget_too_small", `UPDATE ai_settings SET issue_analysis_context_budget_bytes = 1024 WHERE id = 1`},
			{"budget_too_large", `UPDATE ai_settings SET issue_analysis_context_budget_bytes = 2000000 WHERE id = 1`},
			{"retention_zero", `UPDATE ai_settings SET issue_analysis_history_retention_days = 0 WHERE id = 1`},
			{"retention_over_365", `UPDATE ai_settings SET issue_analysis_history_retention_days = 366 WHERE id = 1`},
			{"max_output_under_1024", `UPDATE ai_settings SET issue_analysis_max_output_tokens = 1023 WHERE id = 1`},
			{"connect_timeout_zero", `UPDATE ai_settings SET issue_analysis_connect_timeout_seconds = 0 WHERE id = 1`},
			{"connect_timeout_61", `UPDATE ai_settings SET issue_analysis_connect_timeout_seconds = 61 WHERE id = 1`},
			{"total_timeout_29", `UPDATE ai_settings SET issue_analysis_total_timeout_seconds = 29 WHERE id = 1`},
			{"total_timeout_3601", `UPDATE ai_settings SET issue_analysis_total_timeout_seconds = 3601 WHERE id = 1`},
		} {
			if _, err := store.db.ExecContext(ctx, tc.sql); err == nil {
				t.Fatalf("ai_settings CHECK %s unexpectedly succeeded", tc.name)
			}
		}
		const largeMaxOutputTokens int64 = 3_000_000_000
		updatedAI, err := store.client.AISetting.UpdateOneID(aiSettingsRowID).
			SetIssueAnalysisMaxOutputTokens(largeMaxOutputTokens).
			Save(ctx)
		if err != nil {
			t.Fatalf("set large ai_settings.issue_analysis_max_output_tokens=%d: %v", largeMaxOutputTokens, err)
		}
		if updatedAI.IssueAnalysisMaxOutputTokens == nil ||
			*updatedAI.IssueAnalysisMaxOutputTokens != largeMaxOutputTokens {
			t.Fatalf("issue_analysis_max_output_tokens=%v, want %d",
				updatedAI.IssueAnalysisMaxOutputTokens, largeMaxOutputTokens)
		}
		if _, err := store.client.AISetting.UpdateOneID(aiSettingsRowID).
			ClearIssueAnalysisMaxOutputTokens().
			Save(ctx); err != nil {
			t.Fatalf("clear ai_settings.issue_analysis_max_output_tokens: %v", err)
		}

		// 3. issues created via existing ApplyIssueDeltas get ai_analysis_job_id = NULL.
		changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
			ProjectID:   p1.ID,
			Fingerprint: "delta-fp",
			Title:       "Delta issue",
			Level:       "error",
			Count:       1,
			FirstSeen:   now,
			LastSeen:    now,
			AcceptedAt:  now,
			AppliedAt:   now,
			LastEventID: "evt-delta",
		}})
		if err != nil || len(changes) != 1 {
			t.Fatalf("ApplyIssueDeltas changes=%v err=%v", changes, err)
		}
		issue1ID := changes[0].IssueID
		entIssue, err := store.client.Issue.Get(ctx, issue1ID)
		if err != nil {
			t.Fatal(err)
		}
		if entIssue.AiAnalysisJobID != nil {
			t.Fatalf("new issue ai_analysis_job_id = %v, want nil", *entIssue.AiAnalysisJobID)
		}
		issue2ID := seedIssueForAITest(t, store, p1.ID, "fp-two", issue.StatusOpen, now)

		// 4. issue_ai_jobs partial unique index (at most one active pending/running per issue).
		job1, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerManual).
			SetRequestedBy("alice").
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create pending job1: %v", err)
		}
		// Second pending job on the same issue must be rejected.
		if _, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerManual).
			SetRequestedBy("bob").
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected second pending job for same issue to fail")
		}
		// Running job on the same issue while pending exists must be rejected.
		if _, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerManual).
			SetRequestedBy("bob").
			SetStatus(issueaijob.StatusRunning).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			SetClaimOwner("agent-1").
			SetClaimEpoch(1).
			SetLeaseUntil(now.Add(30 * time.Second)).
			Save(ctx); err == nil {
			t.Fatal("expected running job while pending exists for same issue to fail")
		}
		// Active job on a DIFFERENT issue is accepted.
		jobOtherIssue, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue2ID).
			SetTrigger(issueaijob.TriggerManual).
			SetRequestedBy("alice").
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create active job on second issue: %v", err)
		}
		// Notice both job1 and jobOtherIssue have NULL lifecycle_event_id and both succeeded.
		if job1.LifecycleEventID != nil || jobOtherIssue.LifecycleEventID != nil {
			t.Fatal("expected NULL lifecycle_event_id on manual jobs")
		}

		// Transition job1 to terminal (cancelled), then a new active job on issue1ID is accepted.
		if _, err := store.client.IssueAIJob.UpdateOneID(job1.ID).
			SetStatus(issueaijob.StatusCancelled).
			SetTerminalReason("ai_disabled").
			SetFinishedAt(now.Add(time.Second)).
			Save(ctx); err != nil {
			t.Fatalf("cancel job1: %v", err)
		}
		lifecycleID := 777
		job2, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerAutomatic).
			SetLifecycleEventID(lifecycleID).
			SetStatus(issueaijob.StatusRunning).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			SetClaimOwner("agent-1").
			SetClaimEpoch(1).
			SetLeaseUntil(now.Add(30 * time.Second)).
			SetStartedAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create running job2 after job1 became terminal: %v", err)
		}
		// Another active job while job2 is running must be rejected.
		if _, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerManual).
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected pending job while running job exists for same issue to fail")
		}
		// Finish job2, then verify duplicate non-NULL lifecycle_event_id is STILL rejected!
		if _, err := store.client.IssueAIJob.UpdateOneID(job2.ID).
			SetStatus(issueaijob.StatusSucceeded).
			ClearClaimOwner().
			ClearLeaseUntil().
			SetCompletionNoticeState(issueaijob.CompletionNoticeStatePending).
			SetFinishedAt(now.Add(2 * time.Second)).
			Save(ctx); err != nil {
			t.Fatalf("succeed job2: %v", err)
		}
		if _, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerAutomatic).
			SetLifecycleEventID(lifecycleID).
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected duplicate non-NULL lifecycle_event_id to fail after prior job reached terminal")
		}
		// Confirm lifecycle_event_id has NO foreign key: creating and deleting a lifecycle row does not fail or delete job2.
		var realLifecycleID int
		if err := store.db.QueryRowContext(
			ctx,
			bind(store.dialect, `INSERT INTO issue_lifecycle_events(
				project_id, issue_id, inbox_item_id, kind, title, level, seen_at,
				status, available_at, created_at, updated_at
			) VALUES (?, ?, 1, 'new_issue', 't', 'error', ?, 'dispatched', ?, ?, ?) RETURNING id`),
			p1.ID, issue1ID, now, now, now, now,
		).Scan(&realLifecycleID); err != nil {
			t.Fatalf("insert lifecycle event: %v", err)
		}
		jobWithRealLifecycle, err := store.client.IssueAIJob.Create().
			SetProjectID(p1.ID).
			SetIssueID(issue1ID).
			SetTrigger(issueaijob.TriggerAutomatic).
			SetLifecycleEventID(realLifecycleID).
			SetStatus(issueaijob.StatusFailed).
			SetTerminalReason("provider_error").
			SetContextCutoffAt(now).
			SetMaxAttempts(1).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			SetFinishedAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create job linked to real lifecycle id: %v", err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(store.dialect, `DELETE FROM issue_lifecycle_events WHERE id = ?`),
			realLifecycleID,
		); err != nil {
			t.Fatalf("delete lifecycle event: %v", err)
		}
		if _, err := store.client.IssueAIJob.Get(ctx, jobWithRealLifecycle.ID); err != nil {
			t.Fatalf("job should survive lifecycle event cleanup: %v", err)
		}

		// 5. issue_ai_job_requests uniqueness.
		if _, err := store.client.IssueAIJobRequest.Create().
			SetProjectID(p1.ID).
			SetActor("alice").
			SetIdempotencyKey("idem-1").
			SetIssueID(issue1ID).
			SetJobID(job2.ID).
			Save(ctx); err != nil {
			t.Fatalf("create job request: %v", err)
		}
		// Same (project, actor, key) for another issue must be rejected.
		if _, err := store.client.IssueAIJobRequest.Create().
			SetProjectID(p1.ID).
			SetActor("alice").
			SetIdempotencyKey("idem-1").
			SetIssueID(issue2ID).
			SetJobID(jobOtherIssue.ID).
			Save(ctx); err == nil {
			t.Fatal("expected duplicate (project_id, actor, idempotency_key) to fail")
		}
		// Different actor or project with same key is accepted.
		if _, err := store.client.IssueAIJobRequest.Create().
			SetProjectID(p1.ID).
			SetActor("bob").
			SetIdempotencyKey("idem-1").
			SetIssueID(issue2ID).
			SetJobID(jobOtherIssue.ID).
			SetCoalesced(true).
			Save(ctx); err != nil {
			t.Fatalf("same key for different actor should succeed: %v", err)
		}
		issueP2ID := seedIssueForAITest(t, store, p2.ID, "fp-p2", issue.StatusOpen, now)
		jobP2, err := store.client.IssueAIJob.Create().
			SetProjectID(p2.ID).
			SetIssueID(issueP2ID).
			SetTrigger(issueaijob.TriggerManual).
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.client.IssueAIJobRequest.Create().
			SetProjectID(p2.ID).
			SetActor("alice").
			SetIdempotencyKey("idem-1").
			SetIssueID(issueP2ID).
			SetJobID(jobP2.ID).
			Save(ctx); err != nil {
			t.Fatalf("same key in different project should succeed: %v", err)
		}

		// 6. issue_ai_context_snapshots uniqueness and whole-row invariants.
		if _, err := store.client.IssueAIContextSnapshot.Create().
			SetJobID(job2.ID).
			SetContextText("full context payload").
			SetDigest(strings.Repeat("b", 64)).
			SetOmissionManifest(json.RawMessage(`{"traces":{"included":1,"omitted":0}}`)).
			SetContextBytes(20).
			Save(ctx); err != nil {
			t.Fatalf("create snapshot: %v", err)
		}
		if _, err := store.client.IssueAIContextSnapshot.Create().
			SetJobID(job2.ID).
			SetContextText("duplicate snapshot").
			SetDigest(strings.Repeat("c", 64)).
			SetOmissionManifest(json.RawMessage(`{}`)).
			SetContextBytes(18).
			Save(ctx); err == nil {
			t.Fatal("expected duplicate issue_ai_context_snapshots.job_id to fail")
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(
				store.dialect,
				`INSERT INTO issue_ai_context_snapshots(job_id, context_text, digest, omission_manifest, context_bytes, created_at)
				VALUES (?, '', ?, '{}', 10, ?)`,
			),
			jobOtherIssue.ID,
			strings.Repeat("d", 64),
			now,
		); err == nil {
			t.Fatal("expected empty context_text snapshot to fail CHECK")
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(
				store.dialect,
				`INSERT INTO issue_ai_context_snapshots(job_id, context_text, digest, omission_manifest, context_bytes, created_at)
				VALUES (?, 'ctx', ?, '{}', 0, ?)`,
			),
			jobOtherIssue.ID,
			strings.Repeat("d", 64),
			now,
		); err == nil {
			t.Fatal("expected zero context_bytes snapshot to fail CHECK")
		}

		// 7. issue_ai_attempts uniqueness, raw_usage exact text preservation, nullable token dimensions.
		rawUsageVerbatim := `{"z_prompt_tokens":  100,  "a_completion_tokens": 50}`
		att1, err := store.client.IssueAIAttempt.Create().
			SetJobID(job2.ID).
			SetSeq(1).
			SetClaimEpoch(1).
			SetStatus(issueaiattempt.StatusFailed).
			SetErrorClass("rate_limited").
			SetErrorMessage("429 too many requests").
			SetHTTPStatus(429).
			SetSystemPrompt("system").
			SetMessages(json.RawMessage(`[{"role":"user","content":"data"}]`)).
			SetModelParams(map[string]any{"temperature": 0}).
			SetProvider("openai").
			SetModel("gpt-4o").
			SetBaseURL("https://api.openai.com").
			SetProtocol("openai_compatible").
			SetConnectTimeoutSeconds(3).
			SetTotalTimeoutSeconds(300).
			SetMaxResponseBytes(8 << 20).
			SetRawUsage(rawUsageVerbatim).
			SetInputTokens(0). // explicit 0 is allowed, while unset dimensions stay NULL
			SetStartedAt(now).
			SetFinishedAt(now.Add(time.Second)).
			SetNextRetryAt(now.Add(10 * time.Second)).
			Save(ctx)
		if err != nil {
			t.Fatalf("create attempt 1: %v", err)
		}
		if att1.RawUsage == nil || *att1.RawUsage != rawUsageVerbatim {
			t.Fatalf("raw_usage not preserved verbatim: got=%v want=%q", att1.RawUsage, rawUsageVerbatim)
		}
		if att1.InputTokens == nil || *att1.InputTokens != 0 {
			t.Fatalf("explicit 0 input_tokens = %v, want 0", att1.InputTokens)
		}
		if att1.OutputTokens != nil || att1.TotalTokens != nil || att1.ReasoningTokens != nil ||
			att1.CacheReadTokens != nil || att1.CacheCreationTokens != nil {
			t.Fatalf("unset normalized token dimensions must stay nil: %+v", att1)
		}
		// http_status accepts 100..999 (including non-standard 3-digit codes) and NULL; rejects 99 and 1000.
		for _, status := range []int{599, 600, 999} {
			gotAtt, err := store.client.IssueAIAttempt.UpdateOneID(att1.ID).
				SetHTTPStatus(status).
				Save(ctx)
			if err != nil {
				t.Fatalf("set issue_ai_attempts.http_status=%d: %v", status, err)
			}
			if gotAtt.HTTPStatus == nil || *gotAtt.HTTPStatus != status {
				t.Fatalf("http_status=%v, want %d", gotAtt.HTTPStatus, status)
			}
		}
		if gotAtt, err := store.client.IssueAIAttempt.UpdateOneID(att1.ID).
			ClearHTTPStatus().
			Save(ctx); err != nil || gotAtt.HTTPStatus != nil {
			t.Fatalf("clear issue_ai_attempts.http_status: att=%+v err=%v", gotAtt, err)
		}
		for _, invalidStatus := range []int{99, 1000} {
			if _, err := store.client.IssueAIAttempt.UpdateOneID(att1.ID).
				SetHTTPStatus(invalidStatus).
				Save(ctx); err == nil {
				t.Fatalf("Ent validator unexpectedly accepted http_status=%d", invalidStatus)
			}
			if _, err := store.db.ExecContext(
				ctx,
				bind(store.dialect, `UPDATE issue_ai_attempts SET http_status = ? WHERE id = ?`),
				invalidStatus,
				att1.ID,
			); err == nil {
				t.Fatalf("SQL CHECK unexpectedly accepted http_status=%d", invalidStatus)
			}
		}
		if store.dialect == "postgres" {
			var rawUsageType string
			if err := store.db.QueryRowContext(
				ctx,
				`SELECT data_type FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'issue_ai_attempts' AND column_name = 'raw_usage'`,
			).Scan(&rawUsageType); err != nil {
				t.Fatal(err)
			}
			if rawUsageType != "text" {
				t.Fatalf("postgres issue_ai_attempts.raw_usage type = %q, want text (not jsonb)", rawUsageType)
			}
		}
		// Duplicate (job_id, seq) rejected.
		if _, err := store.client.IssueAIAttempt.Create().
			SetJobID(job2.ID).
			SetSeq(1).
			SetClaimEpoch(2).
			SetStatus(issueaiattempt.StatusRunning).
			SetSystemPrompt("system").
			SetMessages(json.RawMessage(`[]`)).
			SetModelParams(map[string]any{}).
			SetProvider("openai").
			SetModel("gpt-4o").
			SetBaseURL("https://api.openai.com").
			SetProtocol("openai_compatible").
			SetConnectTimeoutSeconds(3).
			SetTotalTimeoutSeconds(300).
			SetMaxResponseBytes(8 << 20).
			SetStartedAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected duplicate (job_id, seq) attempt to fail")
		}
		// Duplicate (job_id, claim_epoch) rejected.
		if _, err := store.client.IssueAIAttempt.Create().
			SetJobID(job2.ID).
			SetSeq(2).
			SetClaimEpoch(1).
			SetStatus(issueaiattempt.StatusRunning).
			SetSystemPrompt("system").
			SetMessages(json.RawMessage(`[]`)).
			SetModelParams(map[string]any{}).
			SetProvider("openai").
			SetModel("gpt-4o").
			SetBaseURL("https://api.openai.com").
			SetProtocol("openai_compatible").
			SetConnectTimeoutSeconds(3).
			SetTotalTimeoutSeconds(300).
			SetMaxResponseBytes(8 << 20).
			SetStartedAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected duplicate (job_id, claim_epoch) attempt to fail")
		}
		// Valid second attempt with (seq=2, claim_epoch=2) accepted.
		att2, err := store.client.IssueAIAttempt.Create().
			SetJobID(job2.ID).
			SetSeq(2).
			SetClaimEpoch(2).
			SetStatus(issueaiattempt.StatusRunning).
			SetSystemPrompt("system").
			SetMessages(json.RawMessage(`[]`)).
			SetModelParams(map[string]any{}).
			SetProvider("openai").
			SetModel("gpt-4o").
			SetBaseURL("https://api.openai.com").
			SetProtocol("openai_compatible").
			SetConnectTimeoutSeconds(3).
			SetTotalTimeoutSeconds(300).
			SetMaxResponseBytes(8 << 20).
			SetStartedAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create attempt 2: %v", err)
		}

		// 8. issue_ai_attempt_events uniqueness.
		if _, err := store.client.IssueAIAttemptEvent.Create().
			SetAttemptID(att1.ID).
			SetSeq(1).
			SetKind(issueaiattemptevent.KindReasoning).
			SetData("thought").
			Save(ctx); err != nil {
			t.Fatalf("create event 1: %v", err)
		}
		if _, err := store.client.IssueAIAttemptEvent.Create().
			SetAttemptID(att1.ID).
			SetSeq(1).
			SetKind(issueaiattemptevent.KindContent).
			SetData("dup").
			Save(ctx); err == nil {
			t.Fatal("expected duplicate (attempt_id, seq) event to fail")
		}
		if _, err := store.client.IssueAIAttemptEvent.Create().
			SetAttemptID(att2.ID).
			SetSeq(1).
			SetKind(issueaiattemptevent.KindContent).
			SetData("ok on att2").
			Save(ctx); err != nil {
			t.Fatalf("same seq on different attempt should succeed: %v", err)
		}
		const largeEventID int64 = 3_000_000_000
		if _, err := store.db.ExecContext(
			ctx,
			bind(
				store.dialect,
				`INSERT INTO issue_ai_attempt_events(id, attempt_id, seq, kind, data, created_at)
				VALUES (?, ?, 2, 'content', '64bit-id', ?)`,
			),
			largeEventID,
			att2.ID,
			now,
		); err != nil {
			t.Fatalf("insert 64-bit issue_ai_attempt_events.id=%d: %v", largeEventID, err)
		}
		gotLargeEvent, err := store.client.IssueAIAttemptEvent.Get(ctx, largeEventID)
		if err != nil || gotLargeEvent.ID != largeEventID {
			t.Fatalf("read 64-bit issue_ai_attempt_events row=%+v err=%v", gotLargeEvent, err)
		}

		// 9. ai_agent_tokens and ai_agents uniqueness and invariants.
		tok, err := store.client.AIAgentToken.Create().
			SetName("prod-agent-1").
			SetTokenHash(strings.Repeat("e", 64)).
			SetPrefix("loa_abcdef12").
			SetCreatedBy("admin").
			Save(ctx)
		if err != nil {
			t.Fatalf("create ai_agent_token: %v", err)
		}
		if _, err := store.client.AIAgentToken.Create().
			SetName("dup-token").
			SetTokenHash(strings.Repeat("e", 64)).
			SetPrefix("loa_abcdef12").
			SetCreatedBy("admin").
			Save(ctx); err == nil {
			t.Fatal("expected duplicate ai_agent_tokens.token_hash to fail")
		}
		embeddedAgent, err := store.client.AIAgent.Create().
			SetInstanceID("embedded-1").
			SetName("gateway-embedded").
			SetMode(aiagent.ModeEmbedded).
			SetVersion("0.1.0").
			SetProtocolVersion("1").
			SetConcurrency(2).
			SetLastHeartbeatAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create embedded ai_agent: %v", err)
		}
		if embeddedAgent.TokenID != nil {
			t.Fatalf("embedded agent token_id = %v, want nil", *embeddedAgent.TokenID)
		}
		extAgent, err := store.client.AIAgent.Create().
			SetInstanceID("external-1").
			SetTokenID(tok.ID).
			SetName("worker-pool-a").
			SetMode(aiagent.ModeExternal).
			SetVersion("0.1.0").
			SetProtocolVersion("1").
			SetConcurrency(8).
			SetLastHeartbeatAt(now).
			Save(ctx)
		if err != nil {
			t.Fatalf("create external ai_agent: %v", err)
		}
		if _, err := store.client.AIAgent.Create().
			SetInstanceID("external-1").
			SetTokenID(tok.ID).
			SetName("dup-instance").
			SetMode(aiagent.ModeExternal).
			SetVersion("0.1.0").
			SetProtocolVersion("1").
			SetConcurrency(1).
			SetLastHeartbeatAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected duplicate ai_agents.instance_id to fail")
		}
		// Embedded agent with token_id must fail CHECK.
		if _, err := store.client.AIAgent.Create().
			SetInstanceID("embedded-with-tok").
			SetTokenID(tok.ID).
			SetName("bad-embedded").
			SetMode(aiagent.ModeEmbedded).
			SetVersion("0.1.0").
			SetProtocolVersion("1").
			SetConcurrency(1).
			SetLastHeartbeatAt(now).
			Save(ctx); err == nil {
			t.Fatal("expected embedded agent with token_id to fail CHECK")
		}
		// Deleting token sets ai_agents.token_id to NULL.
		if _, err := store.db.ExecContext(
			ctx,
			bind(store.dialect, `DELETE FROM ai_agent_tokens WHERE id = ?`),
			tok.ID,
		); err != nil {
			t.Fatalf("delete ai_agent_token: %v", err)
		}
		reloadedExt, err := store.client.AIAgent.Get(ctx, extAgent.ID)
		if err != nil || reloadedExt.TokenID != nil {
			t.Fatalf("external agent after token delete=%+v err=%v, want token_id=nil", reloadedExt, err)
		}

		// 10. Database CHECK constraints reject unknown enum values and row-invariant violations.
		for _, tc := range []struct {
			name  string
			query string
			args  []any
		}{
			{
				name: "job_zero_max_attempts",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, created_at, updated_at)
					VALUES (?, ?, 'manual', 'pending', ?, 0, 24576, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now},
			},
			{
				name: "job_unknown_trigger",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, created_at, updated_at)
					VALUES (?, ?, 'bogus', 'pending', ?, 1, 24576, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now},
			},
			{
				name: "job_unknown_status",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, created_at, updated_at)
					VALUES (?, ?, 'manual', 'bogus', ?, 1, 24576, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now},
			},
			{
				name: "job_unknown_completion_notice_state",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, completion_notice_state, created_at, finished_at, updated_at)
					VALUES (?, ?, 'automatic', 'succeeded', ?, 1, 24576, ?, 'bogus', ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "job_running_without_lease_until",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, claim_owner, claim_epoch, created_at, updated_at)
					VALUES (?, ?, 'manual', 'running', ?, 1, 24576, ?, 'agent-1', 1, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now},
			},
			{
				name: "job_running_without_claim_owner",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, claim_epoch, lease_until, created_at, updated_at)
					VALUES (?, ?, 'manual', 'running', ?, 1, 24576, ?, 1, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "job_pending_with_lease_until",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, lease_until, created_at, updated_at)
					VALUES (?, ?, 'manual', 'pending', ?, 1, 24576, ?, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "job_failed_without_terminal_reason",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, created_at, finished_at, updated_at)
					VALUES (?, ?, 'manual', 'failed', ?, 1, 24576, ?, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "job_cancelled_without_terminal_reason",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, created_at, finished_at, updated_at)
					VALUES (?, ?, 'manual', 'cancelled', ?, 1, 24576, ?, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "job_succeeded_with_terminal_reason",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, terminal_reason, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, created_at, finished_at, updated_at)
					VALUES (?, ?, 'manual', 'succeeded', 'unexpected', ?, 1, 24576, ?, ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "job_manual_with_completion_notice_state",
				query: `INSERT INTO issue_ai_jobs(project_id, issue_id, trigger, status, context_cutoff_at, max_attempts, context_budget_bytes, eligible_at, completion_notice_state, created_at, finished_at, updated_at)
					VALUES (?, ?, 'manual', 'succeeded', ?, 1, 24576, ?, 'pending', ?, ?, ?)`,
				args: []any{p1.ID, issue1ID, now, now, now, now, now},
			},
			{
				name: "attempt_unknown_status",
				query: `INSERT INTO issue_ai_attempts(job_id, seq, claim_epoch, status, system_prompt, messages, model_params, provider, model, base_url, protocol, connect_timeout_seconds, total_timeout_seconds, max_response_bytes, started_at)
					VALUES (?, 9, 9, 'bogus', 's', '[]', '{}', 'openai', 'gpt-4o', 'https://api.openai.com', 'openai', 3, 300, 8388608, ?)`,
				args: []any{job2.ID, now},
			},
			{
				name: "attempt_failed_without_error_class",
				query: `INSERT INTO issue_ai_attempts(job_id, seq, claim_epoch, status, system_prompt, messages, model_params, provider, model, base_url, protocol, connect_timeout_seconds, total_timeout_seconds, max_response_bytes, started_at, finished_at)
					VALUES (?, 10, 10, 'failed', 's', '[]', '{}', 'openai', 'gpt-4o', 'https://api.openai.com', 'openai', 3, 300, 8388608, ?, ?)`,
				args: []any{job2.ID, now, now},
			},
			{
				name: "attempt_error_message_too_long",
				query: `INSERT INTO issue_ai_attempts(job_id, seq, claim_epoch, status, error_class, error_message, system_prompt, messages, model_params, provider, model, base_url, protocol, connect_timeout_seconds, total_timeout_seconds, max_response_bytes, started_at, finished_at)
					VALUES (?, 11, 11, 'failed', 'provider_error', ?, 's', '[]', '{}', 'openai', 'gpt-4o', 'https://api.openai.com', 'openai', 3, 300, 8388608, ?, ?)`,
				args: []any{job2.ID, strings.Repeat("x", 4097), now, now},
			},
			{
				name:  "attempt_event_unknown_kind",
				query: `INSERT INTO issue_ai_attempt_events(attempt_id, seq, kind, data, created_at) VALUES (?, 99, 'bogus', 'x', ?)`,
				args:  []any{att1.ID, now},
			},
			{
				name:  "agent_unknown_mode",
				query: `INSERT INTO ai_agents(instance_id, name, mode, version, protocol_version, concurrency, registered_at, last_heartbeat_at) VALUES ('bad-mode', 'n', 'bogus', '1', '1', 1, ?, ?)`,
				args:  []any{now, now},
			},
			{
				name:  "agent_zero_concurrency",
				query: `INSERT INTO ai_agents(instance_id, name, mode, version, protocol_version, concurrency, registered_at, last_heartbeat_at) VALUES ('zero-c', 'n', 'embedded', '1', '1', 0, ?, ?)`,
				args:  []any{now, now},
			},
		} {
			if _, err := store.db.ExecContext(ctx, bind(store.dialect, tc.query), tc.args...); err == nil {
				t.Fatalf("CHECK constraint %s unexpectedly accepted invalid row", tc.name)
			}
		}

		// 11. Database-clock helper compatibility on eligible_at, lease_until, created_at, and last_heartbeat_at.
		expiryExpr, expiryArg := store.alertLeaseExpiry(30 * time.Second)
		var clockJobID int
		if err := store.db.QueryRowContext(
			ctx,
			store.alertClockSQL(`INSERT INTO issue_ai_jobs(
				project_id, issue_id, trigger, status, context_cutoff_at, max_attempts,
				context_budget_bytes, eligible_at, claim_owner, claim_epoch, lease_until,
				created_at, started_at, updated_at
			) VALUES (?, ?, 'manual', 'running', CURRENT_TIMESTAMP, 1, 24576, CURRENT_TIMESTAMP, 'clock-agent', 1, `+
				expiryExpr+`, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP) RETURNING id`),
			p1.ID, issue1ID, expiryArg,
		).Scan(&clockJobID); err != nil {
			t.Fatalf("insert issue_ai_jobs using alertClockSQL/alertLeaseExpiry: %v", err)
		}
		var leaseUntil time.Time
		if err := store.db.QueryRowContext(
			ctx,
			bind(store.dialect, `SELECT lease_until FROM issue_ai_jobs WHERE id = ?`),
			clockJobID,
		).Scan(&leaseUntil); err != nil || leaseUntil.IsZero() {
			t.Fatalf("read back lease_until=%v err=%v", leaseUntil, err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			store.alertClockSQL(`INSERT INTO ai_agents(
				instance_id, name, mode, version, protocol_version, concurrency, registered_at, last_heartbeat_at
			) VALUES ('clock-agent', 'clock', 'embedded', '0.1.0', '1', 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`),
		); err != nil {
			t.Fatalf("insert ai_agents using alertClockSQL: %v", err)
		}
	})
}

func TestIssueAIDeleteSemanticsAcrossDialects(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		oldTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

		doomedProj, err := store.CreateProject(ctx, "Doomed AI", "doomed-ai")
		if err != nil {
			t.Fatal(err)
		}
		survivorProj, err := store.CreateProject(ctx, "Survivor AI", "survivor-ai")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.client.ProjectAIConfig.Create().
			SetProjectID(doomedProj.ID).
			SetAutomaticIssueAnalysisEnabled(true).
			Save(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := store.client.ProjectAIConfig.Create().
			SetProjectID(survivorProj.ID).
			SetAutomaticIssueAnalysisEnabled(true).
			Save(ctx); err != nil {
			t.Fatal(err)
		}

		// Seed survivor project with full graph to prove deletes never leak across projects/issues/jobs.
		survivorIssueID := seedIssueForAITest(t, store, survivorProj.ID, "surv-fp", issue.StatusOpen, now)
		survLC := 9001
		survivorJobID, survivorAttemptID := seedFullIssueAIJobGraph(
			t, store, survivorProj.ID, survivorIssueID, "surv-idem", &survLC, now,
		)

		// --- Path 1: Delete a job directly (history cleanup path) ---
		// Must cascade requests, snapshot, attempts, attempt events; set issues.ai_analysis_job_id = NULL;
		// and preserve issues.ai_analysis and issues.ai_analysis_at.
		histIssueID := seedIssueForAITest(t, store, doomedProj.ID, "hist-fp", issue.StatusOpen, now)
		lc1 := 1001
		histJobID, histAttemptID := seedFullIssueAIJobGraph(
			t, store, doomedProj.ID, histIssueID, "hist-idem", &lc1, now,
		)
		if _, err := store.db.ExecContext(
			ctx,
			bind(store.dialect, `DELETE FROM issue_ai_jobs WHERE id = ?`),
			histJobID,
		); err != nil {
			t.Fatalf("delete job directly: %v", err)
		}
		if got := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE id = ?`, histJobID); got != 0 {
			t.Fatalf("issue_ai_jobs remaining=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_job_requests WHERE job_id = ?`,
			histJobID,
		); got != 0 {
			t.Fatalf("issue_ai_job_requests remaining=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = ?`,
			histJobID,
		); got != 0 {
			t.Fatalf("issue_ai_context_snapshots remaining=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`,
			histJobID,
		); got != 0 {
			t.Fatalf("issue_ai_attempts remaining=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempt_events WHERE attempt_id = ?`,
			histAttemptID,
		); got != 0 {
			t.Fatalf("issue_ai_attempt_events remaining=%d, want 0", got)
		}
		// Issue projection kept, ai_analysis_job_id nulled!
		histIssue, err := store.client.Issue.Get(ctx, histIssueID)
		if err != nil {
			t.Fatalf("reload issue after job delete: %v", err)
		}
		if histIssue.AiAnalysisJobID != nil {
			t.Fatalf("issues.ai_analysis_job_id = %v, want nil", *histIssue.AiAnalysisJobID)
		}
		if histIssue.AiAnalysis == nil || histIssue.AiAnalysis["summary"] != "null deref" ||
			histIssue.AiAnalysisAt == nil {
			t.Fatalf("issue projection lost after job delete: analysis=%v at=%v",
				histIssue.AiAnalysis, histIssue.AiAnalysisAt)
		}

		// --- Path 2: Delete an issue directly (Ent DeleteOneID) ---
		directIssueID := seedIssueForAITest(t, store, doomedProj.ID, "direct-fp", issue.StatusOpen, now)
		lc2 := 1002
		directJobID, directAttemptID := seedFullIssueAIJobGraph(
			t, store, doomedProj.ID, directIssueID, "direct-idem", &lc2, now,
		)
		if err := store.client.Issue.DeleteOneID(directIssueID).Exec(ctx); err != nil {
			t.Fatalf("Ent Issue.DeleteOneID: %v", err)
		}
		if got := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE id = ?`, directJobID); got != 0 {
			t.Fatalf("issue_ai_jobs remaining after issue delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_job_requests WHERE job_id = ?`,
			directJobID,
		); got != 0 {
			t.Fatalf("issue_ai_job_requests remaining after issue delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = ?`,
			directJobID,
		); got != 0 {
			t.Fatalf("issue_ai_context_snapshots remaining after issue delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`,
			directJobID,
		); got != 0 {
			t.Fatalf("issue_ai_attempts remaining after issue delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempt_events WHERE attempt_id = ?`,
			directAttemptID,
		); got != 0 {
			t.Fatalf("issue_ai_attempt_events remaining after issue delete=%d, want 0", got)
		}

		// --- Path 3: DeleteExpiredClosedIssues (retention cleanup path) ---
		expiredClosedIssueID := seedIssueForAITest(
			t,
			store,
			doomedProj.ID,
			"expired-closed-fp",
			issue.StatusResolved,
			oldTime,
		)
		lc3 := 1003
		expiredJobID, expiredAttemptID := seedFullIssueAIJobGraph(
			t, store, doomedProj.ID, expiredClosedIssueID, "expired-idem", &lc3, oldTime,
		)
		deletedClosed, err := store.DeleteExpiredClosedIssues(ctx, now.Add(-24*time.Hour))
		if err != nil {
			t.Fatalf("DeleteExpiredClosedIssues: %v", err)
		}
		if deletedClosed != 1 {
			t.Fatalf("DeleteExpiredClosedIssues deleted=%d, want 1", deletedClosed)
		}
		if got := countTableRows(t, store, `SELECT COUNT(*) FROM issue_ai_jobs WHERE id = ?`, expiredJobID); got != 0 {
			t.Fatalf("issue_ai_jobs remaining after retention delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_job_requests WHERE job_id = ?`,
			expiredJobID,
		); got != 0 {
			t.Fatalf("issue_ai_job_requests remaining after retention delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = ?`,
			expiredJobID,
		); got != 0 {
			t.Fatalf("issue_ai_context_snapshots remaining after retention delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`,
			expiredJobID,
		); got != 0 {
			t.Fatalf("issue_ai_attempts remaining after retention delete=%d, want 0", got)
		}
		if got := countTableRows(
			t,
			store,
			`SELECT COUNT(*) FROM issue_ai_attempt_events WHERE attempt_id = ?`,
			expiredAttemptID,
		); got != 0 {
			t.Fatalf("issue_ai_attempt_events remaining after retention delete=%d, want 0", got)
		}

		// --- Path 4: DeleteProject ---
		projIssueID := seedIssueForAITest(t, store, doomedProj.ID, "proj-del-fp", issue.StatusOpen, now)
		lc4 := 1004
		projJobID, projAttemptID := seedFullIssueAIJobGraph(
			t, store, doomedProj.ID, projIssueID, "proj-del-idem", &lc4, now,
		)
		// Also add an active pending job on the same issue to test both active and terminal jobs in DeleteProject.
		if _, err := store.client.IssueAIJob.Create().
			SetProjectID(doomedProj.ID).
			SetIssueID(projIssueID).
			SetTrigger(issueaijob.TriggerManual).
			SetRequestedBy("alice").
			SetStatus(issueaijob.StatusPending).
			SetContextCutoffAt(now).
			SetMaxAttempts(2).
			SetContextBudgetBytes(24576).
			SetEligibleAt(now).
			Save(ctx); err != nil {
			t.Fatalf("create second pending job for DeleteProject test: %v", err)
		}

		if err := store.DeleteProject(ctx, doomedProj.ID); err != nil {
			t.Fatalf("DeleteProject with Issue AI data: %v", err)
		}
		for _, check := range []struct {
			table string
			query string
			arg   int
		}{
			{"project_ai_configs", `SELECT COUNT(*) FROM project_ai_configs WHERE project_id = ?`, doomedProj.ID},
			{"issue_ai_jobs", `SELECT COUNT(*) FROM issue_ai_jobs WHERE project_id = ?`, doomedProj.ID},
			{"issue_ai_job_requests", `SELECT COUNT(*) FROM issue_ai_job_requests WHERE project_id = ?`, doomedProj.ID},
			{"issue_ai_context_snapshots", `SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = ?`, projJobID},
			{"issue_ai_attempts", `SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ?`, projJobID},
			{"issue_ai_attempt_events", `SELECT COUNT(*) FROM issue_ai_attempt_events WHERE attempt_id = ?`, projAttemptID},
			{"issues", `SELECT COUNT(*) FROM issues WHERE project_id = ?`, doomedProj.ID},
		} {
			if got := countTableRows(t, store, check.query, check.arg); got != 0 {
				t.Fatalf("%s retained %d rows after DeleteProject", check.table, got)
			}
		}

		// Verify survivor project and its entire Issue AI graph are 100% intact.
		for _, check := range []struct {
			table string
			query string
			arg   int
			want  int
		}{
			{"project_ai_configs", `SELECT COUNT(*) FROM project_ai_configs WHERE project_id = ?`, survivorProj.ID, 1},
			{"issue_ai_jobs", `SELECT COUNT(*) FROM issue_ai_jobs WHERE id = ?`, survivorJobID, 1},
			{"issue_ai_job_requests", `SELECT COUNT(*) FROM issue_ai_job_requests WHERE job_id = ?`, survivorJobID, 1},
			{"issue_ai_context_snapshots", `SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = ?`, survivorJobID, 1},
			{"issue_ai_attempts", `SELECT COUNT(*) FROM issue_ai_attempts WHERE id = ?`, survivorAttemptID, 1},
			{"issue_ai_attempt_events", `SELECT COUNT(*) FROM issue_ai_attempt_events WHERE attempt_id = ?`, survivorAttemptID, 2},
		} {
			if got := countTableRows(t, store, check.query, check.arg); got != check.want {
				t.Fatalf("survivor %s count=%d, want %d", check.table, got, check.want)
			}
		}
		var survJobPtr sql.NullInt64
		if err := store.db.QueryRowContext(
			ctx,
			bind(store.dialect, `SELECT ai_analysis_job_id FROM issues WHERE id = ?`),
			survivorIssueID,
		).Scan(&survJobPtr); err != nil || !survJobPtr.Valid || int(survJobPtr.Int64) != survivorJobID {
			t.Fatalf("survivor issue ai_analysis_job_id=%+v err=%v, want %d", survJobPtr, err, survivorJobID)
		}
	})
}

func waitForPostgresLockWaiter(
	t *testing.T,
	db *sql.DB,
	timeout time.Duration,
	query string,
	args ...any,
) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var pid int
		err := db.QueryRowContext(context.Background(), query, args...).Scan(&pid)
		if err == nil && pid > 0 {
			return pid
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("poll pg_locks: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pg_locks condition: %s", query)
	return 0
}

func runPostgresDeleteProjectConcurrencyCase(
	t *testing.T,
	store *Store,
	gateTable string,
	gateObjID int32,
	projectID int,
	runChildTx func(context.Context) error,
) {
	t.Helper()
	ctx := context.Background()
	const gateClassID int32 = 991001

	gateConn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("open gate conn: %v", err)
	}
	defer gateConn.Close()

	if _, err := gateConn.ExecContext(ctx, `SELECT pg_advisory_lock($1, $2)`, gateClassID, gateObjID); err != nil {
		t.Fatalf("acquire gate advisory lock: %v", err)
	}
	unlocked := false
	unlockGate := func() {
		if unlocked {
			return
		}
		unlocked = true
		_, _ = gateConn.ExecContext(ctx, `SELECT pg_advisory_unlock($1, $2)`, gateClassID, gateObjID)
	}
	defer unlockGate()

	fnName := fmt.Sprintf("test_delete_project_gate_%d_fn", gateObjID)
	trigName := fmt.Sprintf("test_delete_project_gate_%d", gateObjID)
	if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %s() RETURNS trigger AS $$
		BEGIN
			PERFORM pg_advisory_lock(%d, %d);
			PERFORM pg_advisory_unlock(%d, %d);
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
	`, fnName, gateClassID, gateObjID, gateClassID, gateObjID)); err != nil {
		t.Fatalf("create trigger function: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		unlockGate()
		cancel()
		_, _ = store.db.ExecContext(ctx, fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON %s`, trigName, gateTable))
		_, _ = store.db.ExecContext(ctx, fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, fnName))
	}()
	if _, err := store.db.ExecContext(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s
		BEFORE INSERT ON %s
		FOR EACH ROW EXECUTE FUNCTION %s()
	`, trigName, gateTable, fnName)); err != nil {
		t.Fatalf("create trigger on %s: %v", gateTable, err)
	}

	childErrCh := make(chan error, 1)
	go func() {
		childErrCh <- runChildTx(runCtx)
	}()

	// Wait until the child transaction has acquired its child-row lock(s) and
	// paused inside the BEFORE INSERT trigger right before the FK check on projects.
	childPID := waitForPostgresLockWaiter(
		t,
		store.db,
		10*time.Second,
		`SELECT pid FROM pg_locks
		 WHERE locktype = 'advisory' AND classid = $1 AND objid = $2 AND NOT granted
		 LIMIT 1`,
		gateClassID,
		gateObjID,
	)

	deleteErrCh := make(chan error, 1)
	go func() {
		deleteErrCh <- store.DeleteProject(runCtx, projectID)
	}()

	// Wait until DeleteProject has acquired its projects row lock and is blocked
	// on the child-row lock held by the child transaction.
	waitForPostgresLockWaiter(
		t,
		store.db,
		10*time.Second,
		`SELECT pid FROM pg_locks
		 WHERE pid <> $1 AND locktype IN ('transactionid', 'tuple') AND NOT granted
		   AND $1 = ANY(pg_blocking_pids(pid))
		 LIMIT 1`,
		childPID,
	)

	// Release the child transaction so it inserts the row and acquires FOR KEY SHARE
	// on projects. With FOR UPDATE on projects this deterministically deadlocks (40P01);
	// with FOR NO KEY UPDATE both transactions complete cleanly.
	unlockGate()

	childErr := <-childErrCh
	deleteErr := <-deleteErrCh

	if deleteErr != nil {
		t.Fatalf("DeleteProject failed under concurrent %s insert: %v (childErr=%v)", gateTable, deleteErr, childErr)
	}
	if childErr != nil {
		t.Fatalf("child transaction failed under concurrent DeleteProject: %v", childErr)
	}
	if got := countTableRows(t, store, `SELECT COUNT(*) FROM projects WHERE id = ?`, projectID); got != 0 {
		t.Fatalf("projects row %d still present after DeleteProject", projectID)
	}
}

func TestPostgresDeleteProjectLockNoDeadlockAndSerializes(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}

	t.Run("CommitNativeAlertEvaluation_with_notification", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "DelNative", "del-native")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.client.AlertRule.Create().
			SetProjectID(proj.ID).
			SetName("Native rule").
			SetExpr("vector(1)").
			SetEvaluationEngine(alertrule.EvaluationEngineNative).
			Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.client.NotificationChannel.Create().
			SetProjectID(proj.ID).
			SetType(notificationchannel.TypeWebhook).
			SetName("native-webhook").
			SetConfig(map[string]any{"url": "https://example.invalid"}).
			Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "native-owner", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "native-owner", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		ruleID := rule.ID
		eval := NativeAlertEvaluation{
			RuleID:     rule.ID,
			MemberID:   "native-owner",
			LeaseEpoch: lease.Epoch,
			States: []AlertRuleState{{
				RuleID:          rule.ID,
				Fingerprint:     "fp-native",
				Status:          "firing",
				FiringSince:     &now,
				LastEvaluatedAt: now,
				Labels:          map[string]string{"alertname": "Native rule"},
				Annotations:     map[string]string{},
			}},
			Notifications: []NotificationOutboxEnqueue{{
				IdempotencyKey: "native-del-race",
				ProjectID:      proj.ID,
				RuleID:         &ruleID,
				ChannelID:      channel.ID,
				Payload:        json.RawMessage(`{"status":"firing"}`),
				OrderingKey:    "rule:native",
			}},
		}

		runPostgresDeleteProjectConcurrencyCase(
			t, store, "notification_outbox", 1, proj.ID,
			func(ctx context.Context) error {
				return store.CommitNativeAlertEvaluation(ctx, eval)
			},
		)
	})

	t.Run("RecordPlatformErrorRates", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "DelErrRate", "del-err-rate")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 20, 12, 0, 30, 0, time.UTC)
		// Pre-seed the current bucket so the concurrent batch updates it via
		// ON CONFLICT DO UPDATE (locking the bucket row without taking FOR KEY SHARE
		// on projects) and then fires a spike by inserting into platform_alert_states.
		if _, err := store.RecordPlatformErrorRates(ctx, now, time.Minute, []PlatformErrorRateBatch{{
			ProjectID:       proj.ID,
			ThresholdPerMin: 2,
			OccurredAt:      []time.Time{now},
		}}); err != nil {
			t.Fatalf("seed bucket: %v", err)
		}

		runPostgresDeleteProjectConcurrencyCase(
			t, store, "platform_alert_states", 2, proj.ID,
			func(ctx context.Context) error {
				_, err := store.RecordPlatformErrorRates(ctx, now, time.Minute, []PlatformErrorRateBatch{{
					ProjectID:       proj.ID,
					ThresholdPerMin: 2,
					OccurredAt:      []time.Time{now, now},
				}})
				return err
			},
		)
	})

	t.Run("CheckPlatformErrorRateRecoveries", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "DelRecovery", "del-recovery")
		if err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 12, 20, 12, 0, 30, 0, time.UTC)
		// Fire a spike at t0 so platform_alert_states is firing.
		if _, err := store.RecordPlatformErrorRates(ctx, t0, time.Minute, []PlatformErrorRateBatch{{
			ProjectID:       proj.ID,
			ThresholdPerMin: 1,
			OccurredAt:      []time.Time{t0, t0},
		}}); err != nil {
			t.Fatalf("seed firing spike: %v", err)
		}

		// Recover at t0+2m so the expired bucket is pruned, state row is locked,
		// updated to resolved, and a resolved transition is inserted.
		runPostgresDeleteProjectConcurrencyCase(
			t, store, "platform_alert_transitions", 3, proj.ID,
			func(ctx context.Context) error {
				_, err := store.CheckPlatformErrorRateRecoveries(ctx, t0.Add(2*time.Minute), time.Minute)
				return err
			},
		)
	})

	t.Run("Serializes_with_FOR_NO_KEY_UPDATE_holder", func(t *testing.T) {
		store := newPostgresTestStore(t)
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "DelSerialize", "del-serialize")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.client.NotificationChannel.Create().
			SetProjectID(proj.ID).
			SetType(notificationchannel.TypeWebhook).
			SetName("serialize-webhook").
			SetConfig(map[string]any{"url": "https://example.invalid"}).
			Save(ctx)
		if err != nil {
			t.Fatal(err)
		}

		holderTx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin holder tx: %v", err)
		}
		defer holderTx.Rollback()

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		var holderPID int
		if err := holderTx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			t.Fatalf("read holder pid: %v", err)
		}
		var lockedID int
		if err := holderTx.QueryRowContext(
			ctx,
			`SELECT id FROM projects WHERE id = $1 FOR NO KEY UPDATE`,
			proj.ID,
		).Scan(&lockedID); err != nil {
			t.Fatalf("lock project row FOR NO KEY UPDATE: %v", err)
		}

		deleteDone := make(chan error, 1)
		go func() {
			deleteDone <- store.DeleteProject(runCtx, proj.ID)
		}()

		// DeleteProject must block on the projects row lock held by holderTx.
		waitForPostgresLockWaiter(
			t,
			store.db,
			10*time.Second,
			`SELECT pid FROM pg_locks
			 WHERE pid <> $1 AND locktype IN ('transactionid', 'tuple') AND NOT granted
			   AND $1 = ANY(pg_blocking_pids(pid))
			 LIMIT 1`,
			holderPID,
		)
		select {
		case err := <-deleteDone:
			t.Fatalf("DeleteProject returned before FOR NO KEY UPDATE holder released: %v", err)
		default:
		}

		// Verify DeleteProject is blocked at the early projects FOR NO KEY UPDATE
		// lock rather than the final DELETE FROM projects after touching child rows.
		var channelID int
		if err := holderTx.QueryRowContext(
			ctx,
			`SELECT id FROM notification_channels WHERE project_id = $1 FOR UPDATE NOWAIT`,
			proj.ID,
		).Scan(&channelID); err != nil {
			t.Fatalf("notification_channels row already locked before projects lock released: %v", err)
		}
		if channelID != channel.ID {
			t.Fatalf("locked notification channel id=%d, want %d", channelID, channel.ID)
		}

		if err := holderTx.Commit(); err != nil {
			t.Fatalf("commit holder tx: %v", err)
		}
		if err := <-deleteDone; err != nil {
			t.Fatalf("DeleteProject after holder commit: %v", err)
		}
		if got := countTableRows(t, store, `SELECT COUNT(*) FROM projects WHERE id = ?`, proj.ID); got != 0 {
			t.Fatalf("projects row %d still present after DeleteProject", proj.ID)
		}
	})
}
