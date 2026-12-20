package meta

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/eimsound/lazy-observe/internal/db/ent"
)

type recordedStatement struct {
	Kind  string
	Query string
	Args  []any
}

type sqlRecorder struct {
	mu         sync.Mutex
	stmts      []recordedStatement
	dryRunExec bool
}

func (r *sqlRecorder) record(kind, query string, args []driver.NamedValue) {
	vals := make([]any, len(args))
	for i, arg := range args {
		vals[i] = arg.Value
	}
	r.mu.Lock()
	r.stmts = append(r.stmts, recordedStatement{Kind: kind, Query: query, Args: vals})
	r.mu.Unlock()
}

func (r *sqlRecorder) reset(dryRunExec bool) {
	r.mu.Lock()
	r.stmts = nil
	r.dryRunExec = dryRunExec
	r.mu.Unlock()
}

func (r *sqlRecorder) isDryRunExec() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dryRunExec
}

func (r *sqlRecorder) snapshot() []recordedStatement {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedStatement, len(r.stmts))
	copy(out, r.stmts)
	return out
}

type recordingConnector struct {
	base driver.Connector
	drv  driver.Driver
	dsn  string
	rec  *sqlRecorder
}

func (c *recordingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	var conn driver.Conn
	var err error
	if c.base != nil {
		conn, err = c.base.Connect(ctx)
	} else {
		conn, err = c.drv.Open(c.dsn)
	}
	if err != nil {
		return nil, err
	}
	return &recordingConn{Conn: conn, rec: c.rec}, nil
}

func (c *recordingConnector) Driver() driver.Driver { return c.drv }

type recordingConn struct {
	driver.Conn
	rec *sqlRecorder
}

func (c *recordingConn) QueryContext(
	ctx context.Context,
	query string,
	args []driver.NamedValue,
) (driver.Rows, error) {
	c.rec.record("query", query, args)
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *recordingConn) ExecContext(
	ctx context.Context,
	query string,
	args []driver.NamedValue,
) (driver.Result, error) {
	c.rec.record("exec", query, args)
	if c.rec.isDryRunExec() {
		return driver.RowsAffected(0), nil
	}
	if ec, ok := c.Conn.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *recordingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var st driver.Stmt
	var err error
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		st, err = pc.PrepareContext(ctx, query)
	} else {
		st, err = c.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &recordingStmt{Stmt: st, query: query, rec: c.rec}, nil
}

func (c *recordingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return nil, errors.New("connection does not implement ConnBeginTx")
}

func (c *recordingConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := c.Conn.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *recordingConn) ResetSession(ctx context.Context) error {
	if sr, ok := c.Conn.(driver.SessionResetter); ok {
		return sr.ResetSession(ctx)
	}
	return nil
}

type recordingStmt struct {
	driver.Stmt
	query string
	rec   *sqlRecorder
}

func (s *recordingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.rec.record("query", s.query, args)
	if qc, ok := s.Stmt.(driver.StmtQueryContext); ok {
		return qc.QueryContext(ctx, args)
	}
	return nil, errors.New("statement does not implement QueryContext")
}

func (s *recordingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.rec.record("exec", s.query, args)
	if s.rec.isDryRunExec() {
		return driver.RowsAffected(0), nil
	}
	if ec, ok := s.Stmt.(driver.StmtExecContext); ok {
		return ec.ExecContext(ctx, args)
	}
	return nil, errors.New("statement does not implement ExecContext")
}

func (s *recordingStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := s.Stmt.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func openRecordingStore(t *testing.T, base *Store) (*Store, *sqlRecorder) {
	t.Helper()
	_, entDialect, dsn, _, err := parseDBURL(base.dbURL)
	if err != nil {
		t.Fatal(err)
	}
	rec := &sqlRecorder{}
	drv := base.db.Driver()
	var connector driver.Connector
	if dc, ok := drv.(driver.DriverContext); ok {
		opened, openErr := dc.OpenConnector(dsn)
		if openErr != nil {
			t.Fatal(openErr)
		}
		connector = &recordingConnector{base: opened, drv: drv, dsn: dsn, rec: rec}
	} else {
		connector = &recordingConnector{drv: drv, dsn: dsn, rec: rec}
	}
	db := sql.OpenDB(connector)
	if entDialect == "sqlite3" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Store{
		client:  dbent.NewClient(dbent.Driver(entsql.OpenDB(entDialect, db))),
		db:      db,
		dbURL:   base.dbURL,
		dialect: entDialect,
	}, rec
}

func explainCapturedPlan(t *testing.T, store *Store, stmt recordedStatement) string {
	t.Helper()
	prefix := "EXPLAIN QUERY PLAN "
	if store.dialect == "postgres" {
		prefix = "EXPLAIN "
	}
	rows, err := store.db.QueryContext(context.Background(), prefix+stmt.Query, stmt.Args...)
	if err != nil {
		t.Fatalf("explain %q (args=%v): %v", stmt.Query, stmt.Args, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("explain columns: %v", err)
	}
	var lines []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan explain row: %v", err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = fmt.Sprint(v)
		}
		lines = append(lines, strings.Join(parts, " | "))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate explain rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

func findCapturedStatement(t *testing.T, stmts []recordedStatement, needle string) recordedStatement {
	t.Helper()
	for _, stmt := range stmts {
		if strings.Contains(stmt.Query, needle) {
			return stmt
		}
	}
	t.Fatalf("no captured statement mentioning %q; captured=%d", needle, len(stmts))
	return recordedStatement{}
}

// TestRetentionSweepsAndAlertListQueryPlans captures the real SQL emitted by
// the production Store methods via a test-only recording driver wrapper and
// verifies their execution plans on SQLite (without ANALYZE) and PostgreSQL.
//
// PostgreSQL assertions deliberately check only version-stable planner
// invariants: the chosen index name, absence of full `Seq Scan on <table>`,
// and absence of `Sort` for index-ordered sweeps and single-rule list queries.
func TestRetentionSweepsAndAlertListQueryPlans(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()

		// Seed 6 active projects (1,000 events each = 6,000 rows, 2 rules each),
		// 1 quiet project (10 old events across 2 rules), 1 empty project (2 rules,
		// 0 events), and 1 project with no rules.
		var activeProjects []*Project
		var activeRules []AlertRuleView
		for p := range 6 {
			proj, err := store.CreateProject(ctx, fmt.Sprintf("QP%d", p), fmt.Sprintf("qp-%d", p))
			if err != nil {
				t.Fatal(err)
			}
			activeProjects = append(activeProjects, proj)
			for r := range 2 {
				rule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
					ProjectSlug: proj.Slug,
					Name:        fmt.Sprintf("Rule-%d-%d", p, r),
					Expression:  "up == 0",
				})
				if err != nil {
					t.Fatal(err)
				}
				activeRules = append(activeRules, rule)
			}
		}
		quietProj, err := store.CreateProject(ctx, "Quiet", "qp-quiet")
		if err != nil {
			t.Fatal(err)
		}
		var quietRules []AlertRuleView
		for r := range 2 {
			rule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
				ProjectSlug: quietProj.Slug,
				Name:        fmt.Sprintf("QuietRule-%d", r),
				Expression:  "up == 0",
			})
			if err != nil {
				t.Fatal(err)
			}
			quietRules = append(quietRules, rule)
		}
		emptyProj, err := store.CreateProject(ctx, "Empty", "qp-empty")
		if err != nil {
			t.Fatal(err)
		}
		for r := range 2 {
			if _, err := store.CreateAlertRule(ctx, AlertRuleCreate{
				ProjectSlug: emptyProj.Slug,
				Name:        fmt.Sprintf("EmptyRule-%d", r),
				Expression:  "up == 0",
			}); err != nil {
				t.Fatal(err)
			}
		}
		noRulesProj, err := store.CreateProject(ctx, "NoRules", "qp-norules")
		if err != nil {
			t.Fatal(err)
		}
		ch, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: activeProjects[0].Slug,
			Type:        "webhook",
			Name:        "qp-webhook",
			Config:      map[string]any{"url": "https://example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}

		base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// 10 old alert events for the quiet project.
		for i := range 10 {
			ts := base.Add(time.Duration(i) * time.Second)
			st := "resolved"
			if i%5 == 0 {
				st = "firing"
			}
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO alert_events(fingerprint, status, labels, annotations, starts_at, inhibited, updated_at, rule_id)
					 VALUES (?, ?, '{}', '{}', ?, FALSE, ?, ?)`,
				),
				fmt.Sprintf("qp-quiet-fp-%d", i),
				st,
				ts,
				ts,
				quietRules[i%len(quietRules)].ID,
			); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		const activeRows = 6000
		for i := range activeRows {
			ts := base.Add(time.Duration(i+100) * time.Second)
			proj := activeProjects[i%len(activeProjects)]
			rule := activeRules[i%len(activeRules)]
			alertStatus := "resolved"
			if i%5 == 0 {
				alertStatus = "firing"
			}
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO alert_events(fingerprint, status, labels, annotations, starts_at, inhibited, updated_at, rule_id)
					 VALUES (?, ?, '{}', '{}', ?, FALSE, ?, ?)`,
				),
				fmt.Sprintf("qp-fp-%d", i),
				alertStatus,
				ts,
				ts,
				rule.ID,
			); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			// Seed 2,000 rows in each of the other tables for the sweep and outbox plans.
			if i >= 2000 {
				continue
			}
			issueStatus := "open"
			if i%4 == 0 {
				issueStatus = "resolved"
			}
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO issues(fingerprint, title, level, status, first_seen, last_seen, status_changed_at, last_event_id, project_id)
					 VALUES (?, 't', 'error', ?, ?, ?, ?, 'e', ?)`,
				),
				fmt.Sprintf("qp-ifp-%d", i),
				issueStatus,
				ts,
				ts,
				ts,
				proj.ID,
			); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO replay_sessions(session_id, started_at, last_seen_at, project_id) VALUES (?, ?, ?, ?)`,
				),
				fmt.Sprintf("qp-sess-%d", i),
				ts,
				ts,
				proj.ID,
			); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO profile_metas(upload_id, payload_sha256, service, type, start, "end", size, blob_key, labels, project_id)
					 VALUES (?, ?, 'svc', 'cpu', ?, ?, 10, ?, '{}', ?)`,
				),
				fmt.Sprintf("qp-up-%d", i),
				fmt.Sprintf("qp-sha-%d", i),
				ts,
				ts,
				fmt.Sprintf("qp-bk-%d", i),
				proj.ID,
			); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO notification_outbox(idempotency_key, project_id, channel_id, payload, status, available_at, created_at, updated_at)
					 VALUES (?, ?, ?, '{}', 'delivered', ?, ?, ?)`,
				),
				fmt.Sprintf("qp-key-%d", i),
				proj.ID,
				ch.ID,
				ts,
				ts,
				ts,
			); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if store.dialect == "postgres" {
			// Update planner statistics on PostgreSQL; SQLite deliberately stays without
			// ANALYZE to match production behavior.
			if _, err := store.db.ExecContext(ctx, `ANALYZE`); err != nil {
				t.Fatal(err)
			}
		}

		recStore, rec := openRecordingStore(t, store)
		cutoff := base.Add(300 * time.Second)
		cursor := &AlertEventCursor{StartsAt: base.Add(4500 * time.Second), ID: 4500}
		quietCursor := &AlertEventCursor{StartsAt: base.Add(5 * time.Second), ID: 5}
		activeFP := "qp-fp-12"
		quietFP := "qp-quiet-fp-2"
		activeRuleName := "Rule-0-0"
		quietRuleName := "QuietRule-0"
		emptyRuleName := "EmptyRule-0"

		type capturedCase struct {
			name          string
			dryRunExec    bool
			run           func() error
			targetNeedle  string
			wantSQLiteIdx string
			wantPGIdxAny  []string
			requirePG     []string
			forbidSQLite  []string
			forbidPG      []string
		}

		cases := []capturedCase{
			// Four janitor sweeps + notification outbox list (captured from real Store methods).
			{
				name:       "DeleteExpiredAlertEvents",
				dryRunExec: true,
				run: func() error {
					_, err := recStore.DeleteExpiredAlertEvents(ctx, cutoff)
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_updated_at",
				wantPGIdxAny:  []string{"alert_events_updated_at"},
				requirePG:     []string{"Presorted Key: alert_events_1.updated_at"},
				forbidSQLite:  []string{"SCAN alert_events", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on alert_events alert_events_1"},
			},
			{
				name:       "DeleteExpiredClosedIssues",
				dryRunExec: true,
				run: func() error {
					_, err := recStore.DeleteExpiredClosedIssues(ctx, cutoff)
					return err
				},
				targetNeedle:  "issues",
				wantSQLiteIdx: "issues_status_last_seen",
				wantPGIdxAny:  []string{"issues_status_last_seen"},
				forbidSQLite:  []string{"SCAN issues"},
				forbidPG:      []string{"Seq Scan on issues issues_1"},
			},
			{
				name: "ListExpiredReplaySessions",
				run: func() error {
					_, err := recStore.ListExpiredReplaySessions(ctx, cutoff, 100)
					return err
				},
				targetNeedle:  "replay_sessions",
				wantSQLiteIdx: "replay_sessions_last_seen_at",
				wantPGIdxAny:  []string{"replay_sessions_last_seen_at"},
				requirePG:     []string{"Presorted Key: last_seen_at"},
				forbidSQLite:  []string{"SCAN replay_sessions", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on replay_sessions"},
			},
			{
				name: "ListExpiredProfiles",
				run: func() error {
					_, err := recStore.ListExpiredProfiles(ctx, cutoff, 100)
					return err
				},
				targetNeedle:  "profile_metas",
				wantSQLiteIdx: "profile_metas_end",
				wantPGIdxAny:  []string{"profile_metas_end"},
				requirePG:     []string{`Presorted Key: "end"`},
				forbidSQLite:  []string{"SCAN profile_metas", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on profile_metas"},
			},
			{
				name: "ListNotificationOutbox",
				run: func() error {
					_, err := recStore.ListNotificationOutbox(ctx, NotificationOutboxListOptions{
						ProjectID: quietProj.ID,
						Limit:     100,
					})
					return err
				},
				targetNeedle:  "notification_outbox",
				wantSQLiteIdx: "notification_outbox_project_id",
				wantPGIdxAny:  []string{"notification_outbox_project_id"},
				forbidSQLite:  []string{"SCAN o", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on notification_outbox"},
			},

			// ListAlertEvents — busy/active project (unfiltered, status, fingerprint, rule, with & without cursor).
			{
				name: "ListAlertEvents-active-unfiltered",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{Limit: 51})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id", "alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-unfiltered-cursor",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Before: cursor,
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-firing",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Status: "firing",
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-firing-cursor",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Status: "firing",
						Before: cursor,
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-resolved",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Status: "resolved",
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-resolved-cursor",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Status: "resolved",
						Before: cursor,
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-fingerprint",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Fingerprint: &activeFP,
						Limit:       51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_fingerprint_rule",
				wantPGIdxAny:  []string{"alert_events_fingerprint_rule"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-active-rule",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Rule:  &activeRuleName,
						Limit: 51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on alert_events", "Sort"},
			},
			{
				name: "ListAlertEvents-active-rule-cursor",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, activeProjects[0].Slug, AlertEventListOptions{
						Rule:   &activeRuleName,
						Before: cursor,
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on alert_events", "Sort"},
			},

			// ListAlertEvents — quiet project (10 old rows across 2 rules).
			{
				name: "ListAlertEvents-quiet-unfiltered",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, quietProj.Slug, AlertEventListOptions{Limit: 51})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id", "alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-quiet-cursor",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, quietProj.Slug, AlertEventListOptions{
						Before: quietCursor,
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-quiet-firing",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, quietProj.Slug, AlertEventListOptions{
						Status: "firing",
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-quiet-resolved",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, quietProj.Slug, AlertEventListOptions{
						Status: "resolved",
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-quiet-fingerprint",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, quietProj.Slug, AlertEventListOptions{
						Fingerprint: &quietFP,
						Limit:       51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_fingerprint_rule",
				wantPGIdxAny:  []string{"alert_events_fingerprint_rule"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-quiet-rule",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, quietProj.Slug, AlertEventListOptions{
						Rule:  &quietRuleName,
						Limit: 51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id", "alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},

			// ListAlertEvents — empty project (2 rules, 0 events).
			{
				name: "ListAlertEvents-empty-unfiltered",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, emptyProj.Slug, AlertEventListOptions{Limit: 51})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id", "alert_events_rule_status_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-empty-resolved",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, emptyProj.Slug, AlertEventListOptions{
						Status: "resolved",
						Limit:  51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_status_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_status_starts_at_id", "alert_events_rule_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events"},
				forbidPG:      []string{"Seq Scan on alert_events"},
			},
			{
				name: "ListAlertEvents-empty-rule",
				run: func() error {
					_, err := recStore.ListAlertEvents(ctx, emptyProj.Slug, AlertEventListOptions{
						Rule:  &emptyRuleName,
						Limit: 51,
					})
					return err
				},
				targetNeedle:  "alert_events",
				wantSQLiteIdx: "alert_events_rule_starts_at_id",
				wantPGIdxAny:  []string{"alert_events_rule_starts_at_id"},
				forbidSQLite:  []string{"SCAN alert_events", "USE TEMP B-TREE FOR ORDER BY"},
				forbidPG:      []string{"Seq Scan on alert_events", "Sort"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec.reset(tc.dryRunExec)
				if err := tc.run(); err != nil {
					t.Fatalf("%s call failed: %v", tc.name, err)
				}
				stmt := findCapturedStatement(t, rec.snapshot(), tc.targetNeedle)
				plan := explainCapturedPlan(t, store, stmt)
				t.Logf("%s (%s)\nSQL: %s\nPLAN:\n%s", tc.name, store.dialect, stmt.Query, plan)
				if store.dialect != "postgres" {
					if !strings.Contains(plan, tc.wantSQLiteIdx) {
						t.Fatalf("%s (%s) missing index %q\nSQL: %s\nPLAN:\n%s",
							tc.name, store.dialect, tc.wantSQLiteIdx, stmt.Query, plan)
					}
					for _, token := range tc.forbidSQLite {
						if strings.Contains(plan, token) {
							t.Fatalf("%s (%s) contains forbidden token %q\nSQL: %s\nPLAN:\n%s",
								tc.name, store.dialect, token, stmt.Query, plan)
						}
					}
					return
				}
				matchedIdx := false
				for _, idx := range tc.wantPGIdxAny {
					if strings.Contains(plan, idx) {
						matchedIdx = true
						break
					}
				}
				if !matchedIdx {
					t.Fatalf("%s (%s) missing any of indexes %v\nSQL: %s\nPLAN:\n%s",
						tc.name, store.dialect, tc.wantPGIdxAny, stmt.Query, plan)
				}
				for _, req := range tc.requirePG {
					if !strings.Contains(plan, req) {
						t.Fatalf("%s (%s) missing required token %q\nSQL: %s\nPLAN:\n%s",
							tc.name, store.dialect, req, stmt.Query, plan)
					}
				}
				for _, token := range tc.forbidPG {
					if strings.Contains(plan, token) {
						t.Fatalf("%s (%s) contains forbidden token %q\nSQL: %s\nPLAN:\n%s",
							tc.name, store.dialect, token, stmt.Query, plan)
					}
				}
			})
		}

		// A project with zero matching rules must never query alert_events at all.
		t.Run("ListAlertEvents-norules-skips-events-table", func(t *testing.T) {
			rec.reset(false)
			events, err := recStore.ListAlertEvents(ctx, noRulesProj.Slug, AlertEventListOptions{Limit: 51})
			if err != nil {
				t.Fatalf("ListAlertEvents(norules): %v", err)
			}
			if len(events) != 0 {
				t.Fatalf("expected 0 events, got %d", len(events))
			}
			for _, stmt := range rec.snapshot() {
				if strings.Contains(stmt.Query, "alert_events") {
					t.Fatalf("unexpected alert_events query for project with no rules: %s", stmt.Query)
				}
			}
		})
	})
}
