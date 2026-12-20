package issueai

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres/v2"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/eimsound/lazy-observe/internal/embeddedpg"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
)

var (
	snapshotPGAdminURL string
	snapshotPGDBSeq    atomic.Uint64
)

func TestMain(m *testing.M) {
	if os.Getenv("LO_TEST_PG") != "1" {
		os.Exit(m.Run())
	}
	temp, err := os.MkdirTemp("", "lazy-observe-issueai-pg-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create embedded postgres directory:", err)
		os.Exit(1)
	}
	config, err := embeddedpg.NewConfig(embeddedpg.CachePath(filepath.Join(temp, "cache")), temp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "prepare embedded postgres: %v\n", err)
		_ = os.RemoveAll(temp)
		os.Exit(1)
	}
	postgres := embeddedpostgres.NewDatabase(config)
	if err := postgres.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start embedded postgres: %v\n", err)
		_ = os.RemoveAll(temp)
		os.Exit(1)
	}
	snapshotPGAdminURL = postgres.ConnectionURL()
	if snapshotPGAdminURL == "" || postgres.GetPort() == 0 {
		fmt.Fprintf(
			os.Stderr,
			"embedded postgres returned empty endpoint: url=%q port=%d\n",
			snapshotPGAdminURL,
			postgres.GetPort(),
		)
		_ = postgres.Stop()
		_ = os.RemoveAll(temp)
		os.Exit(1)
	}
	code := m.Run()
	if err := postgres.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "stop embedded postgres:", err)
		code = 1
	}
	_ = os.RemoveAll(temp)
	os.Exit(code)
}

type snapshotDialectEnv struct {
	name  string
	isPG  bool
	dbURL string
	store *meta.Store
}

func forEachSnapshotDialect(t *testing.T, fn func(*testing.T, snapshotDialectEnv)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "meta.db")
		store, err := meta.OpenStore(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		fn(t, snapshotDialectEnv{name: "sqlite", isPG: false, dbURL: dbPath, store: store})
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("LO_TEST_PG") != "1" {
			t.Skip("set LO_TEST_PG=1 to run PostgreSQL context snapshot tests")
		}
		dbURL := newSnapshotPostgresDB(t)
		store, err := meta.OpenStore(context.Background(), dbURL)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		fn(t, snapshotDialectEnv{name: "postgres", isPG: true, dbURL: dbURL, store: store})
	})
}

func newSnapshotPostgresDB(t *testing.T) string {
	t.Helper()
	database := fmt.Sprintf("lazy_observe_issueai_%d", snapshotPGDBSeq.Add(1))
	admin, err := sql.Open("pgx", snapshotPGAdminURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(context.Background(), `CREATE DATABASE "`+database+`"`); err != nil {
		_ = admin.Close()
		t.Fatalf("create postgres test database: %v", err)
	}
	parsed, err := url.Parse(snapshotPGAdminURL)
	if err != nil {
		_ = admin.Close()
		t.Fatalf("parse postgres admin URL: %v", err)
	}
	parsed.Path = "/" + database
	parsed.RawPath = ""
	dbURL := parsed.String()
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP DATABASE "`+database+`" WITH (FORCE)`)
		_ = admin.Close()
	})
	return dbURL
}

type snapshotAtomicClock struct {
	mu  sync.RWMutex
	now time.Time
}

func newSnapshotAtomicClock(start time.Time) *snapshotAtomicClock {
	return &snapshotAtomicClock{now: start.UTC().Truncate(time.Millisecond)}
}

func (c *snapshotAtomicClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

func (c *snapshotAtomicClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func (c *snapshotAtomicClock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at.UTC().Truncate(time.Millisecond)
}

func openRawTestDB(t *testing.T, env snapshotDialectEnv) *sql.DB {
	t.Helper()
	driver := "sqlite"
	dsn := env.dbURL + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	if env.isPG {
		driver = "pgx"
		dsn = env.dbURL
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		t.Fatalf("open raw db (%s): %v", env.name, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func configureSnapshotGlobalAI(t *testing.T, env snapshotDialectEnv, budgetBytes int) {
	t.Helper()
	ctx := context.Background()
	if err := env.store.UpsertAISettings(ctx, meta.AISettings{
		Enabled:   true,
		Provider:  "deepseek",
		Model:     "deepseek-reasoner",
		UpdatedAt: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		UpdatedBy: "admin",
	}); err != nil {
		t.Fatalf("UpsertAISettings: %v", err)
	}
	rawDB := openRawTestDB(t, env)
	q := `UPDATE ai_settings SET issue_analysis_context_budget_bytes = ? WHERE id = 1`
	if env.isPG {
		q = `UPDATE ai_settings SET issue_analysis_context_budget_bytes = $1 WHERE id = 1`
	}
	if _, err := rawDB.ExecContext(ctx, q, budgetBytes); err != nil {
		t.Fatalf("update issue_analysis_context_budget_bytes: %v", err)
	}
}

func countContextSnapshotRows(t *testing.T, env snapshotDialectEnv, jobID int) int {
	t.Helper()
	rawDB := openRawTestDB(t, env)
	q := `SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = ?`
	if env.isPG {
		q = `SELECT COUNT(*) FROM issue_ai_context_snapshots WHERE job_id = $1`
	}
	var count int
	if err := rawDB.QueryRowContext(context.Background(), q, jobID).Scan(&count); err != nil {
		t.Fatalf("count issue_ai_context_snapshots: %v", err)
	}
	return count
}

func createIssueAndClaimJob(
	t *testing.T,
	env snapshotDialectEnv,
	clock *snapshotAtomicClock,
	projectSlug string,
	fingerprint string,
	title string,
	budgetBytes int,
	idempotencyKey string,
	owner string,
) (meta.ProjectInfo, meta.IssueView, meta.IssueAIJobClaim) {
	t.Helper()
	ctx := context.Background()
	env.store.SetDatabaseClockForTest(clock.Now)
	t.Cleanup(func() { env.store.SetDatabaseClockForTest(nil) })

	configureSnapshotGlobalAI(t, env, budgetBytes)

	proj, err := env.store.ProjectBySlug(ctx, projectSlug)
	if err != nil {
		if !meta.IsNotFound(err) {
			t.Fatalf("ProjectBySlug: %v", err)
		}
		created, createErr := env.store.CreateProject(ctx, "Project "+projectSlug, projectSlug)
		if createErr != nil {
			t.Fatalf("CreateProject: %v", createErr)
		}
		proj = meta.ProjectInfo{ID: created.ID, Name: created.Name, Slug: created.Slug}
	}

	at := clock.Now().Add(-time.Minute)
	changes, err := env.store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
		ProjectID:   proj.ID,
		Fingerprint: fingerprint,
		Title:       title,
		Level:       "error",
		Count:       1,
		FirstSeen:   at,
		LastSeen:    at,
		LastEventID: "ev-initial",
		AcceptedAt:  at,
		AppliedAt:   at,
	}})
	if err != nil {
		t.Fatalf("ApplyIssueDeltas: %v", err)
	}
	var issueID int
	if len(changes) > 0 {
		issueID = changes[0].IssueID
	} else {
		list, listErr := env.store.ListIssues(ctx, proj.ID, meta.IssueListOptions{})
		if listErr != nil {
			t.Fatalf("ListIssues: %v", listErr)
		}
		for _, item := range list {
			if item.Fingerprint == fingerprint {
				issueID = item.ID
				break
			}
		}
	}
	issueRow, err := env.store.GetIssue(ctx, proj.ID, issueID)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}

	createRes, err := env.store.CreateManualIssueAIJob(ctx, meta.CreateManualIssueAIJobInput{
		ProjectID:      proj.ID,
		IssueID:        issueRow.ID,
		Actor:          "tester",
		IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		t.Fatalf("CreateManualIssueAIJob: %v", err)
	}
	if createRes.Outcome != meta.IssueAICreateOutcomeCreated {
		t.Fatalf("CreateManualIssueAIJob outcome=%s want=created", createRes.Outcome)
	}

	claimRes, err := env.store.ClaimIssueAIJobs(ctx, meta.ClaimIssueAIJobsInput{
		Owner:                    owner,
		Limit:                    1,
		LeaseDuration:            30 * time.Second,
		MaxInFlightPerOwner:      8,
		LeaseLostRetryDelay:      time.Second,
		PrepareFailureRetryDelay: time.Second,
		SweepLimit:               16,
	})
	if err != nil {
		t.Fatalf("ClaimIssueAIJobs: %v", err)
	}
	if len(claimRes.Claims) != 1 || claimRes.Claims[0].Job.ID != createRes.Job.ID {
		t.Fatalf("ClaimIssueAIJobs claims=%+v want job_id=%d", claimRes.Claims, createRes.Job.ID)
	}
	return proj, issueRow, claimRes.Claims[0]
}
