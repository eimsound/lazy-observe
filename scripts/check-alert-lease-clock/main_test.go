package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckFile(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "variable wrapped by clock helper",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"query := `UPDATE alert_rule_leases SET expires_at = ` + expiry + ` WHERE expires_at > CURRENT_TIMESTAMP`\n" +
				"if pg { query += ` FOR UPDATE` }\n" +
				"db.Exec(s.alertClockSQL(query))",
		},
		{
			name: "literal passed straight to clock helper",
			body: "db.Exec(s.alertClockSQL(`DELETE FROM alert_engine_members WHERE expires_at <= CURRENT_TIMESTAMP`))",
		},
		{
			name: "lease query without clock is not flagged",
			body: "db.Exec(bind(d, `DELETE FROM alert_rule_leases WHERE rule_id = ?`))",
		},
		{
			name: "unrelated tables keep plain bind",
			body: "db.Exec(bind(d, `UPDATE alert_rules SET updated_at = CURRENT_TIMESTAMP WHERE id = ?`))\n" +
				"db.Exec(bind(d, `UPDATE notification_outbox SET claim_until = datetime('now', ?) WHERE available_at <= CURRENT_TIMESTAMP`))",
		},
		{
			name: "variable bound without clock helper",
			body: "query := `SELECT 1 FROM alert_engine_members WHERE expires_at > CURRENT_TIMESTAMP`\n" +
				"db.Exec(bind(d, query))",
			want: []string{"used without alertClockSQL"},
		},
		{
			name: "variable that never reaches the clock helper",
			body: "var query string\n" +
				"query = `SELECT 1 FROM alert_engine_members WHERE expires_at > CURRENT_TIMESTAMP`",
			want: []string{"never reaches alertClockSQL"},
		},
		{
			name: "literal bound without clock helper",
			body: "db.Exec(bind(d, `SELECT 1 FROM alert_rule_leases WHERE expires_at > CURRENT_TIMESTAMP`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "second precision expiry",
			body: "db.Exec(s.alertClockSQL(`UPDATE alert_rule_leases SET expires_at = datetime('now', ?) WHERE rule_id = ?`))",
			want: []string{"second-precision datetime('now', ...)"},
		},
		{
			name: "one wrapped use does not excuse an unwrapped one",
			body: "query := `SELECT 1 FROM alert_rule_leases WHERE expires_at > CURRENT_TIMESTAMP`\n" +
				"db.Exec(s.alertClockSQL(query))\n" +
				"db.Exec(bind(d, query))",
			want: []string{"used without alertClockSQL"},
		},
		{
			name: "source_map_upload_pins wrapped by clock helper",
			body: "db.Exec(s.alertClockSQL(`DELETE FROM source_map_upload_pins WHERE expires_at <= CURRENT_TIMESTAMP`))",
		},
		{
			name: "source_map_upload_pins without clock helper",
			body: "db.Exec(bind(d, `SELECT sha256 FROM source_map_upload_pins WHERE expires_at > CURRENT_TIMESTAMP`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "source_map_sweep_claims wrapped by clock helper",
			body: "db.Exec(s.alertClockSQL(`DELETE FROM source_map_sweep_claims WHERE expires_at <= CURRENT_TIMESTAMP`))",
		},
		{
			name: "source_map_sweep_claims without clock helper",
			body: "db.Exec(bind(d, `SELECT sha256 FROM source_map_sweep_claims WHERE expires_at > CURRENT_TIMESTAMP`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "source_map_sweep_claims second precision expiry",
			body: "db.Exec(s.alertClockSQL(`UPDATE source_map_sweep_claims SET expires_at = datetime('now', ?) WHERE token = ?`))",
			want: []string{"second-precision datetime('now', ...)"},
		},
		{
			name: "source_map_sweep_claims bound caller timestamp on expires_at",
			body: "db.Exec(bind(d, `SELECT sha256 FROM source_map_sweep_claims WHERE project_id = ? AND expires_at > ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "INSERT VALUES binding placeholder to expires_at on source_map_sweep_claims",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO source_map_sweep_claims(token, project_id, sha256, expires_at) VALUES (?, ?, ?, ?)`))",
			want: []string{"INSERT binds caller timestamp to expires_at"},
		},
		{
			name: "INSERT VALUES using alertLeaseExpiry wrapped in alertClockSQL on source_map_sweep_claims is allowed",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"db.Exec(s.alertClockSQL(`INSERT INTO source_map_sweep_claims(token, project_id, sha256, expires_at) VALUES (?, ?, ?, ` + expiry + `)`))",
		},
		{
			name: "platform_alert_transitions wrapped by clock helper",
			body: "db.Exec(s.alertClockSQL(`SELECT id FROM platform_alert_transitions AS tr WHERE tr.claim_until <= CURRENT_TIMESTAMP`))",
		},
		{
			name: "platform_alert_transitions without clock helper",
			body: "db.Exec(bind(d, `SELECT id FROM platform_alert_transitions AS tr WHERE tr.claim_until <= CURRENT_TIMESTAMP`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "platform_alert_transitions second precision expiry",
			body: "db.Exec(s.alertClockSQL(`UPDATE platform_alert_transitions SET claim_until = datetime('now', ?) WHERE id = ?`))",
			want: []string{"second-precision datetime('now', ...)"},
		},
		{
			name: "receipt insert binds acceptance",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO telemetry_inbox(event_id, accepted_at) VALUES (?, ?)`))",
			want: []string{"INSERT binds caller timestamp to accepted_at"},
		},
		{
			name: "receipt update binds acceptance",
			body: "db.Exec(s.alertClockSQL(`UPDATE telemetry_inbox SET accepted_at = $1 WHERE id = $2`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "receipt filter binds acceptance in reverse",
			body: "db.Query(s.alertClockSQL(`SELECT id FROM telemetry_inbox WHERE $1 < accepted_at`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue filter binds status time",
			body: "db.Query(s.alertClockSQL(`SELECT id FROM issues WHERE status_changed_at > ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue insert binds status time",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO issues(status_changed_at, title) SELECT $1, $2`))",
			want: []string{"INSERT binds caller timestamp to status_changed_at"},
		},
		{
			name: "issue update binds status time",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = ? WHERE id = ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue regression binds status time",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = CASE WHEN ? THEN ? ELSE status_changed_at END`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue regression binds coalesced status time in then",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = CASE WHEN ? THEN COALESCE(?, CURRENT_TIMESTAMP(3)) ELSE status_changed_at END`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue regression binds cast status time in else",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = CASE WHEN ? THEN status_changed_at ELSE CAST($1 AS timestamp) END`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "unixepoch defaults to whole seconds",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = unixepoch('now')`))",
			want: []string{"second-precision"},
		},
		{
			name: "unixepoch with offset still uses whole seconds",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = unixepoch('now', '+1 second')`))",
			want: []string{"second-precision"},
		},
		{
			name: "unixepoch with subsec preserves milliseconds",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = unixepoch('now', 'subsec')`))",
		},
		{
			name: "unixepoch subsec applies only to its own call",
			body: "db.Query(s.alertClockSQL(`SELECT unixepoch('now', 'subsec'), unixepoch('now', 'utc') FROM issues`))",
			want: []string{"second-precision"},
		},
		{
			name: "issue status uses whole seconds",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = datetime('now')`))",
			want: []string{"second-precision"},
		},
		{
			name: "receipt uses whole seconds",
			body: "db.Exec(s.alertClockSQL(`UPDATE telemetry_inbox SET accepted_at = strftime('%Y-%m-%d %H:%M:%S', 'now')`))",
			want: []string{"second-precision"},
		},
		{
			name: "issue regression preserves unchanged cutoff",
			body: "db.Exec(s.alertClockSQL(`UPDATE issues SET status_changed_at = CASE WHEN ? THEN CURRENT_TIMESTAMP(3) ELSE status_changed_at END WHERE id = ?`))",
		},
		{
			name: "receipt insert uses millisecond clock",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO telemetry_inbox(occurred_at, accepted_at) VALUES (?, CURRENT_TIMESTAMP(3))`))",
		},
		{
			name: "telemetry_inbox wrapped by clock helper",
			body: "db.Exec(s.alertClockSQL(`SELECT id FROM telemetry_inbox WHERE (status = 'pending' AND available_at <= CURRENT_TIMESTAMP) OR (status = 'processing' AND claim_until <= CURRENT_TIMESTAMP)`))",
		},
		{
			name: "telemetry_inbox without clock helper",
			body: "db.Exec(bind(d, `UPDATE telemetry_inbox SET available_at = CURRENT_TIMESTAMP WHERE id = ?`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "telemetry_inbox second precision expiry",
			body: "db.Exec(s.alertClockSQL(`UPDATE telemetry_inbox SET claim_until = datetime('now', ?) WHERE id = ?`))",
			want: []string{"second-precision datetime('now', ...)"},
		},
		{
			name: "telemetry_inbox bound caller timestamp on claim_until",
			body: "db.Exec(bind(d, `SELECT id FROM telemetry_inbox WHERE status = 'processing' AND claim_until <= ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "telemetry_inbox_state is not matched as telemetry_inbox",
			body: "db.Exec(bind(d, `UPDATE telemetry_inbox_state SET retries_total = retries_total + 1, updated_at = CURRENT_TIMESTAMP WHERE id = 1`))",
		},
		{
			name: "issue_lifecycle_events wrapped by clock helper",
			body: "db.Exec(s.alertClockSQL(`SELECT id FROM issue_lifecycle_events WHERE (status = 'pending' AND available_at <= CURRENT_TIMESTAMP) OR (status = 'processing' AND claim_until <= CURRENT_TIMESTAMP)`))",
		},
		{
			name: "issue_lifecycle_events without clock helper",
			body: "db.Exec(bind(d, `UPDATE issue_lifecycle_events SET available_at = CURRENT_TIMESTAMP WHERE id = ?`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "issue_lifecycle_events bound caller timestamp on available_at",
			body: "db.Exec(bind(d, `UPDATE issue_lifecycle_events SET status = 'pending', available_at = ? WHERE id = ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "INSERT VALUES binding placeholder to available_at on telemetry_inbox",
			body: "db.Exec(bind(d, `INSERT INTO telemetry_inbox(event_id, status, available_at, created_at) VALUES (?, 'pending', ?, CURRENT_TIMESTAMP)`))",
			want: []string{
				"INSERT binds caller timestamp to available_at",
				"reads CURRENT_TIMESTAMP without alertClockSQL",
			},
		},
		{
			name: "INSERT VALUES binding $n placeholder to available_at on issue_lifecycle_events",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO issue_lifecycle_events(project_id, status, available_at) VALUES ($1, 'pending', $2)`))",
			want: []string{"INSERT binds caller timestamp to available_at"},
		},
		{
			name: "INSERT VALUES binding COALESCE placeholder to expires_at",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO source_map_upload_pins(token, expires_at) VALUES (?, COALESCE(?, CURRENT_TIMESTAMP))`))",
			want: []string{"INSERT binds caller timestamp to expires_at"},
		},
		{
			name: "INSERT VALUES using CURRENT_TIMESTAMP for available_at is allowed",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO telemetry_inbox(event_id, status, available_at, created_at) VALUES (?, 'pending', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`))",
		},
		{
			name: "INSERT VALUES using alertLeaseExpiry wrapped in alertClockSQL is allowed",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"db.Exec(s.alertClockSQL(`INSERT INTO source_map_upload_pins(token, expires_at) VALUES (?, ` + expiry + `)`))",
		},
		{
			name: "INSERT SELECT binding placeholder to expires_at",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO alert_rule_leases(rule_id, owner_id, expires_at) SELECT ?, ?, ? WHERE 1 = 1`))",
			want: []string{"INSERT binds caller timestamp to expires_at"},
		},
		{
			name: "reversed comparison placeholder >= claim_until",
			body: "db.Exec(bind(d, `SELECT id FROM telemetry_inbox WHERE status = 'processing' AND ? >= claim_until`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "reversed comparison $1 >= aliased claim_until",
			body: "db.Exec(bind(d, `SELECT id FROM platform_alert_transitions AS tr WHERE $1 >= tr.claim_until`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "dollar placeholder assignment claim_until = $1",
			body: "db.Exec(bind(d, `UPDATE issue_lifecycle_events SET claim_until = $1 WHERE id = $2`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "COALESCE wrapping placeholder assigned to claim_until",
			body: "db.Exec(s.alertClockSQL(`UPDATE telemetry_inbox SET claim_until = COALESCE(?, CURRENT_TIMESTAMP) WHERE id = ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "COALESCE wrapping placeholder and claim_until in WHERE",
			body: "db.Exec(s.alertClockSQL(`SELECT id FROM telemetry_inbox WHERE COALESCE(claim_until, ?) <= CURRENT_TIMESTAMP`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "alertLeaseExpiry fragment passed directly to bind without alertClockSQL",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"db.Exec(bind(d, `INSERT INTO source_map_upload_pins(token, expires_at) VALUES (?, ` + expiry + `)`))",
			want: []string{"query using alertLeaseExpiry is not wrapped in alertClockSQL"},
		},
		{
			name: "alertLeaseExpiry variable assigned to query then bound without alertClockSQL",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"query := `UPDATE telemetry_inbox SET claim_until = ` + expiry + ` WHERE id = ?`\n" +
				"db.Exec(bind(d, query))",
			want: []string{"holds a query using alertLeaseExpiry but is used without alertClockSQL"},
		},
		{
			name: "alertLeaseExpiry formatted with fmt.Sprintf then bound without alertClockSQL",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"db.Exec(bind(d, fmt.Sprintf(`UPDATE telemetry_inbox SET claim_until = %s WHERE id = ?`, expiry)))",
			want: []string{"alertLeaseExpiry result \"expiry\" formatted into query without alertClockSQL"},
		},
		{
			name: "SetDatabaseClockForTest called from non-test code is rejected",
			body: "s.SetDatabaseClockForTest(nil)",
			want: []string{"SetDatabaseClockForTest is test-only"},
		},
		{
			name: "issue_ai_jobs wrapped by clock helper",
			body: "expiry, _ := s.alertLeaseExpiry(ttl)\n" +
				"db.Exec(s.alertClockSQL(`UPDATE issue_ai_jobs SET lease_until = ` + expiry + `, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = 'running'`))",
		},
		{
			name: "issue_ai_jobs without clock helper",
			body: "db.Exec(bind(d, `SELECT id FROM issue_ai_jobs WHERE status = 'running' AND lease_until <= CURRENT_TIMESTAMP`))",
			want: []string{"reads CURRENT_TIMESTAMP without alertClockSQL"},
		},
		{
			name: "issue_ai_jobs second precision datetime",
			body: "db.Exec(s.alertClockSQL(`UPDATE issue_ai_jobs SET eligible_at = datetime('now', ?) WHERE id = ?`))",
			want: []string{"second-precision datetime('now', ...)"},
		},
		{
			name: "issue_ai_jobs bound caller timestamp on eligible_at",
			body: "db.Exec(bind(d, `SELECT id FROM issue_ai_jobs WHERE status = 'pending' AND eligible_at <= ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue_ai_jobs bound caller timestamp on lease_until",
			body: "db.Exec(bind(d, `UPDATE issue_ai_jobs SET lease_until = ? WHERE id = ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue_ai_jobs bound caller timestamp on created_at",
			body: "db.Exec(bind(d, `SELECT COUNT(*) FROM issue_ai_jobs WHERE project_id = ? AND trigger = 'automatic' AND created_at > ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue_ai_jobs bound caller timestamp on finished_at",
			body: "db.Exec(bind(d, `DELETE FROM issue_ai_jobs WHERE status = ? AND finished_at < ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue_ai_jobs bound caller timestamp on context_cutoff_at",
			body: "db.Exec(bind(d, `UPDATE issue_ai_jobs SET context_cutoff_at = ? WHERE id = ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "issue_ai_jobs INSERT binds caller timestamp to context_cutoff_at",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO issue_ai_jobs(project_id, context_cutoff_at, eligible_at, created_at) VALUES (?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`))",
			want: []string{"INSERT binds caller timestamp to context_cutoff_at"},
		},
		{
			name: "issue_ai_jobs INSERT binds caller timestamp to created_at",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO issue_ai_jobs(project_id, eligible_at, created_at) VALUES (?, CURRENT_TIMESTAMP, ?)`))",
			want: []string{"INSERT binds caller timestamp to created_at"},
		},
		{
			name: "ai_agents wrapped by clock helper",
			body: "db.Exec(s.alertClockSQL(`UPDATE ai_agents SET last_heartbeat_at = CURRENT_TIMESTAMP WHERE instance_id = ?`))",
		},
		{
			name: "ai_agents bound caller timestamp on last_heartbeat_at",
			body: "db.Exec(bind(d, `SELECT COUNT(*) FROM ai_agents WHERE last_heartbeat_at >= ?`))",
			want: []string{"binds caller timestamp"},
		},
		{
			name: "ai_agents INSERT binds caller timestamp to last_heartbeat_at",
			body: "db.Exec(s.alertClockSQL(`INSERT INTO ai_agents(instance_id, last_heartbeat_at) VALUES (?, ?)`))",
			want: []string{"INSERT binds caller timestamp to last_heartbeat_at"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			src := "package meta\nfunc (s *Store) f() {\n" + tc.body + "\n}\n"
			file, err := parser.ParseFile(fset, "case.go", src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			got := checkFile(fset, file)
			if len(got) != len(tc.want) {
				t.Fatalf("violations = %v, want %d matching %q", got, len(tc.want), tc.want)
			}
			for i, want := range tc.want {
				if !strings.Contains(got[i].message, want) {
					t.Errorf("violation %d = %q, want it to contain %q", i, got[i].message, want)
				}
			}
		})
	}
}

func TestAllGuardedTablesCoveredByQueryAndInsertChecks(t *testing.T) {
	foundTables := map[string]bool{}
	for _, table := range guardedLeaseTables {
		foundTables[table] = true
		t.Run(table, func(t *testing.T) {
			checks := []struct {
				name string
				body string
				want string
			}{
				{
					name: "unwrapped CURRENT_TIMESTAMP",
					body: "db.Exec(bind(d, `SELECT 1 FROM " + table + " WHERE expires_at > CURRENT_TIMESTAMP`))",
					want: "reads CURRENT_TIMESTAMP without alertClockSQL",
				},
				{
					name: "bound placeholder on expires_at",
					body: "db.Exec(bind(d, `SELECT 1 FROM " + table + " WHERE expires_at > ?`))",
					want: "binds caller timestamp",
				},
				{
					name: "INSERT binding placeholder to expires_at",
					body: "db.Exec(s.alertClockSQL(`INSERT INTO " + table + "(token, expires_at) VALUES (?, ?)`))",
					want: "INSERT binds caller timestamp to expires_at",
				},
			}
			for _, tc := range checks {
				t.Run(tc.name, func(t *testing.T) {
					fset := token.NewFileSet()
					src := "package meta\nfunc (s *Store) f() {\n" + tc.body + "\n}\n"
					file, err := parser.ParseFile(fset, "case.go", src, parser.SkipObjectResolution)
					if err != nil {
						t.Fatalf("parse: %v", err)
					}
					got := checkFile(fset, file)
					if len(got) != 1 || !strings.Contains(got[0].message, tc.want) {
						t.Fatalf("violations = %v, want 1 matching %q", got, tc.want)
					}
				})
			}
		})
	}
	for _, required := range []string{"source_map_sweep_claims", "issue_ai_jobs", "ai_agents"} {
		if !foundTables[required] {
			t.Fatalf("%s missing from guardedLeaseTables: %v", required, guardedLeaseTables)
		}
	}
}

func TestPackageLevelQueryMustBeWrapped(t *testing.T) {
	fset := token.NewFileSet()
	src := "package meta\nconst q = `SELECT 1 FROM alert_rule_leases WHERE expires_at > CURRENT_TIMESTAMP`\n"
	file, err := parser.ParseFile(fset, "case.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := checkFile(fset, file); len(got) != 1 {
		t.Fatalf("violations = %v, want one", got)
	}
}

func TestSetDatabaseClockForTestDefinitionAllowedButNonTestReferencesRejected(t *testing.T) {
	root := t.TempDir()
	metaDir := filepath.Join(root, "internal", "meta")
	otherDir := filepath.Join(root, "internal", "errortrack")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Definition in internal/meta/alert_engine.go is allowed.
	defSrc := "package meta\nimport \"time\"\ntype Store struct{}\nfunc (s *Store) SetDatabaseClockForTest(now func() time.Time) {}\n"
	if err := os.WriteFile(filepath.Join(metaDir, "alert_engine.go"), []byte(defSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	// Reference from a _test.go file is allowed.
	testSrc := "package errortrack_test\nfunc helper(s interface{ SetDatabaseClockForTest(func()) }) { s.SetDatabaseClockForTest(nil) }\n"
	if err := os.WriteFile(filepath.Join(otherDir, "inbox_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	if got, err := checkDir(metaDir); err != nil || len(got) != 0 {
		t.Fatalf("checkDir on definition-only dir = (%v, %v), want zero violations", got, err)
	}
	if got, err := checkTreeTestClockHook(
		[]string{filepath.Join(root, "internal")},
		metaDir,
	); err != nil ||
		len(got) != 0 {
		t.Fatalf("checkTreeTestClockHook with only _test.go reference = (%v, %v), want zero violations", got, err)
	}

	// Reference from a non-test file in another package is rejected.
	prodSrc := "package errortrack\nfunc bad(s interface{ SetDatabaseClockForTest(func()) }) { s.SetDatabaseClockForTest(nil) }\n"
	if err := os.WriteFile(filepath.Join(otherDir, "bad.go"), []byte(prodSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := checkTreeTestClockHook([]string{filepath.Join(root, "internal")}, metaDir)
	if err != nil {
		t.Fatalf("checkTreeTestClockHook: %v", err)
	}
	if len(got) == 0 || !strings.Contains(got[0].message, "SetDatabaseClockForTest is test-only") {
		t.Fatalf("expected violation for non-test SetDatabaseClockForTest reference, got %v", got)
	}
}
