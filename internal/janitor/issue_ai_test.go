package janitor

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres/v2"

	"github.com/eimsound/lazy-observe/internal/embeddedpg"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestIssueAIJobsCleaner(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { testIssueAIJobsCleaner(t, "sqlite", filepath.Join(t.TempDir(), "meta.db")) })
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("LO_TEST_PG") != "1" {
			t.Skip("set LO_TEST_PG=1")
		}
		root := t.TempDir()
		cfg, err := embeddedpg.NewConfig(embeddedpg.CachePath(filepath.Join(root, "cache")), root)
		if err != nil {
			t.Fatal(err)
		}
		pg := embeddedpostgres.NewDatabase(cfg)
		if err := pg.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := pg.Stop(); err != nil {
				t.Error(err)
			}
		}()
		testIssueAIJobsCleaner(t, "pgx", pg.ConnectionURL())
	})
}

func testIssueAIJobsCleaner(t *testing.T, driver, dsn string) {
	ctx := t.Context()
	s, err := meta.OpenStore(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2030, 1, 12, 0, 0, 0, 0, time.UTC)
	s.SetDatabaseClockForTest(func() time.Time { return now })
	p, err := s.CreateProject(ctx, "Retention", "retention")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := s.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{
		{
			ProjectID:   p.ID,
			Fingerprint: "cleanup",
			Title:       "cleanup",
			Level:       "error",
			Count:       1,
			FirstSeen:   now,
			LastSeen:    now,
			AcceptedAt:  now,
			AppliedAt:   now,
			LastEventID: "event",
		},
	})
	if err != nil || len(changes) != 1 {
		t.Fatal(changes, err)
	}
	issueID := changes[0].IssueID
	seed := func(days int, status string, state, reason any) int {
		t.Helper()
		at := now.Add(-time.Duration(days) * 24 * time.Hour)
		var id int
		err := db.QueryRowContext(ctx, `INSERT INTO issue_ai_jobs(project_id,issue_id,trigger,status,completion_notice_state,
 terminal_reason,context_cutoff_at,max_attempts,context_budget_bytes,eligible_at,created_at,finished_at,updated_at)
 VALUES($1,$2,'automatic',$3,$4,$5,$6,1,4096,$6,$6,$6,$6) RETURNING id`, p.ID, issueID, status, state, reason, at).
			Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	seed(8, "failed", nil, "failed")
	seed(3, "failed", nil, "failed")
	seed(3, "cancelled", nil, "cancelled")
	pending := seed(3, "succeeded", "pending", nil)
	seed(3, "succeeded", nil, nil)
	seed(3, "succeeded", "skipped", nil)
	latest := seed(3, "succeeded", "enqueued", nil)
	at := now.Add(-72 * time.Hour)
	if _, err := db.ExecContext(
		ctx,
		`UPDATE issues SET ai_analysis='{"summary":"keep"}', ai_analysis_at=$1,ai_analysis_job_id=$2 WHERE id=$3`,
		at,
		latest,
		issueID,
	); err != nil {
		t.Fatal(err)
	}
	settings := meta.DefaultAISettings()
	cleaner := IssueAIJobs{Metadata: s, DefaultRetention: 7 * 24 * time.Hour}
	clean := func(want int) {
		t.Helper()
		if err := s.UpsertAISettings(ctx, settings); err != nil {
			t.Fatal(err)
		}
		if n, err := cleaner.Clean(ctx, time.Time{}); err != nil || n != want {
			t.Fatalf("deleted=%d want=%d err=%v", n, want, err)
		}
	}
	clean(1)
	before, err := s.GetIssue(ctx, p.ID, issueID)
	if err != nil || before.AIAnalysisJobID == nil || *before.AIAnalysisJobID != latest {
		t.Fatal(before, err)
	}
	settings.IssueAnalysisHistoryRetentionDays = new(2)
	clean(5)
	after, err := s.GetIssue(ctx, p.ID, issueID)
	if err != nil || after.AIAnalysisJobID != nil || after.AIAnalysis["summary"] != "keep" ||
		after.AIAnalysisAt == nil ||
		!after.AIAnalysisAt.Equal(at) {
		t.Fatal(after, err)
	}
	job, err := s.GetIssueAIJob(ctx, pending)
	if err != nil || job.CompletionNoticeState == nil ||
		*job.CompletionNoticeState != meta.IssueAICompletionNoticePending {
		t.Fatal(job, err)
	}
}

type retryJobStore struct {
	settingsErr error
	calls       int
	deadlocks   int
	cancel      context.CancelFunc
}

func (s *retryJobStore) GetAISettings(context.Context) (meta.AISettings, bool, error) {
	return meta.AISettings{}, false, s.settingsErr
}

func (s *retryJobStore) DeleteExpiredIssueAIJobs(
	_ context.Context,
	status meta.IssueAIJobStatus,
	retention time.Duration,
	batch int,
) (int64, error) {
	s.calls++
	if batch != 100 || retention != time.Hour {
		return 0, errors.New("unexpected batch or retention")
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.calls <= s.deadlocks {
		return 0, meta.ErrIssueAIRetryableDeadlock
	}
	if status == meta.IssueAIJobStatusSucceeded && s.calls == s.deadlocks+1 {
		return 100, nil
	}
	return 1, nil
}
func TestIssueAIJobsCleanerRetry(t *testing.T) {
	s := &retryJobStore{settingsErr: errors.New("unavailable")}
	c := IssueAIJobs{Metadata: s, DefaultRetention: time.Hour}
	if _, err := c.Clean(t.Context(), time.Time{}); !errors.Is(err, s.settingsErr) || s.calls != 0 {
		t.Fatal(s.calls, err)
	}
	*s = retryJobStore{deadlocks: 3}
	if n, err := c.Clean(t.Context(), time.Time{}); n != 103 || err != nil {
		t.Fatal(n, err)
	}
	*s = retryJobStore{deadlocks: 4}
	if _, err := c.Clean(t.Context(), time.Time{}); !errors.Is(err, meta.ErrIssueAIRetryableDeadlock) || s.calls != 4 {
		t.Fatal(s.calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	*s = retryJobStore{deadlocks: 1, cancel: cancel}
	if _, err := c.Clean(ctx, time.Time{}); !errors.Is(err, context.Canceled) || s.calls != 1 {
		t.Fatal(s.calls, err)
	}
}
