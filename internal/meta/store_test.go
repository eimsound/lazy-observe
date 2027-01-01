package meta

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/crypto/argon2"
	_ "modernc.org/sqlite"
)

func TestMigrationEntriesIgnoreAppleDoubleFiles(t *testing.T) {
	files := fstest.MapFS{
		"migrations/001_baseline.sql":   {Data: []byte("SELECT 1;")},
		"migrations/._001_baseline.sql": {Data: []byte{0, 5, 22, 7}},
		"migrations/README.md":          {Data: []byte("ignored")},
	}

	entries, err := migrationEntries(files, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "001_baseline.sql" {
		t.Fatalf("unexpected migration entries: %v", entries)
	}
}

func TestArgon2IDPassword(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=1,p=4$") ||
		!VerifyPassword(hash, "correct horse battery staple") {
		t.Fatalf("valid password did not verify: %q", hash)
	}
	_, _, _, salt, key, ok := parseArgon2Hash(hash)
	if !ok || len(salt) != 16 || len(key) != 32 {
		t.Fatal("unexpected Argon2id salt or key length")
	}
	dummy, err := argon2DummyContext(t.Context(), "missing")
	if err != nil ||
		!bytes.Equal(dummy, argon2.IDKey([]byte("missing"), []byte("lazy-observe-dummy"), 1, 65536, 4, 32)) {
		t.Fatalf("dummy verification must use production Argon2id parameters: %v", err)
	}
	if VerifyPassword(hash, "wrong") || VerifyPassword("malformed", "wrong") {
		t.Fatal("invalid password/hash verified")
	}
}

func TestExpiredSessionIsRejected(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		u, err := store.CreateUser(ctx, "expired", "password", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		token := "los_expired"
		if err := store.CreateAccountSession(ctx, AccountSession{
			Token: token, UserID: u.ID, CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AuthenticateAccountSession(ctx, token, time.Now()); err == nil {
			t.Fatal("expired session authenticated")
		}
		count, err := store.client.Session.Query().Count(ctx)
		if err != nil || count != 0 {
			t.Fatalf("expired session cleanup: count=%d err=%v", count, err)
		}
	})
}

func TestBootstrapIdempotentOnSingleBaseline(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "meta.db")
	store, err := OpenStoreWithOptions(ctx, path, OpenOptions{ApplicationVersion: "baseline-test"})
	if err != nil {
		t.Fatalf("open baseline database: %v", err)
	}
	var count, version int
	var name, appVersion string
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(version), MAX(name), MAX(app_version) FROM schema_version`).
		Scan(&count, &version, &name, &appVersion); err != nil {
		t.Fatal(err)
	}
	if count != 1 || version != 1 || name != "001_baseline.sql" || appVersion != "baseline-test" {
		t.Fatalf("baseline history count=%d version=%d name=%q app_version=%q", count, version, name, appVersion)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	admin := BootstrapAdmin{GeneratedPasswordFile: filepath.Join(t.TempDir(), InitialAdminPasswordFileName)}
	if _, err := store.Bootstrap(ctx, logger, admin); err != nil {
		t.Fatal(err)
	}
	first := logs.String()
	if !strings.Contains(first, "created bootstrap admin") {
		t.Fatalf("first bootstrap did not log admin creation: %s", first)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	if _, err := store.Bootstrap(ctx, logger, admin); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "created bootstrap admin") {
		t.Fatalf("second bootstrap repeated admin creation: %s", logs.String())
	}
	users, err := store.ListUsers(ctx)
	if err != nil || len(users) != 1 || users[0].Username != "admin" {
		t.Fatalf("bootstrap users=%v err=%v", users, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenStoreRejectsIncompatibleBaselineMarker(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "newer.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(
		ctx,
		`CREATE TABLE schema_version (version INTEGER PRIMARY KEY, applied_at TIMESTAMP NOT NULL)`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO schema_version(version, applied_at) VALUES (999, ?)`,
		time.Now(),
	); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(ctx, path); err == nil || !strings.Contains(err.Error(), "recreate the database") {
		t.Fatalf("OpenStore error=%v, want incompatible-baseline rejection", err)
	}
}

func TestBootstrapSelfMonitoringIsIdempotentAndSecret(t *testing.T) {
	store, err := OpenStore(context.Background(), filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	project1, token1, err := store.BootstrapSelfMonitoring(
		context.Background(),
		"lo_test-self-monitoring-derived-token-value",
	)
	if err != nil {
		t.Fatal(err)
	}
	project2, token2, err := store.BootstrapSelfMonitoring(
		context.Background(),
		"lo_test-self-monitoring-derived-token-value",
	)
	if err != nil {
		t.Fatal(err)
	}
	if project1.Slug != SelfMonitoringProjectSlug || project1.ID != project2.ID || token1 == "" || token1 != token2 {
		t.Fatalf("first=(%#v,%q) second=(%#v,%q)", project1, token1, project2, token2)
	}
	tokens, err := store.ListProjectAPITokens(context.Background(), project1.ID)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("token metadata=%v err=%v", tokens, err)
	}
	if strings.Contains(fmt.Sprint(tokens), token1) {
		t.Fatal("internal token leaked through token metadata")
	}
}

// Rotating the platform key changes the derived backend token; bootstrap must
// revoke the token derived from the previous key instead of leaving it active.
func TestBootstrapSelfMonitoringRevokesTokenFromRotatedKey(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		oldDerived := "lo_" + strings.Repeat("o", 48)
		newDerived := "lo_" + strings.Repeat("n", 48)
		webDerived := "lo_" + strings.Repeat("w", 48)

		selfProject, _, err := store.BootstrapSelfMonitoring(ctx, oldDerived)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.BootstrapSelfMonitoringWebToken(ctx, selfProject.ID, webDerived); err != nil {
			t.Fatal(err)
		}
		// A same-named token on another project is out of scope and must survive.
		other, err := store.CreateProject(ctx, "Other", "other-project")
		if err != nil {
			t.Fatal(err)
		}
		_, otherToken, err := store.CreateNamedProjectAPIToken(ctx, other.ID, SelfMonitoringTokenName)
		if err != nil {
			t.Fatal(err)
		}

		project, token, err := store.BootstrapSelfMonitoring(ctx, newDerived)
		if err != nil || token != newDerived || project.ID != selfProject.ID {
			t.Fatalf("rotated bootstrap project=%+v token=%q err=%v", project, token, err)
		}
		if _, err := store.AuthenticateProjectAPIToken(ctx, oldDerived); !errors.Is(err, ErrInvalidProjectAPIToken) {
			t.Fatalf("stale self-monitoring token auth err=%v, want ErrInvalidProjectAPIToken", err)
		}
		for name, value := range map[string]string{"rotated backend": newDerived, "web": webDerived} {
			if got, err := store.AuthenticateProjectAPIToken(ctx, value); err != nil || got.ID != selfProject.ID {
				t.Fatalf("%s token auth project=%+v err=%v", name, got, err)
			}
		}
		if got, err := store.AuthenticateProjectAPIToken(ctx, otherToken); err != nil || got.ID != other.ID {
			t.Fatalf("other project token auth project=%+v err=%v", got, err)
		}

		// Upgrading from a build that left a previous key's token active next to
		// the current one: the current token already exists, so only the
		// revocation may advance the auth revision that invalidates caches.
		if _, err := store.createProjectAPITokenValue(
			ctx,
			selfProject.ID,
			SelfMonitoringTokenName,
			oldDerived+"-legacy",
		); err != nil {
			t.Fatal(err)
		}
		before := store.Revision()
		if _, token, err := store.BootstrapSelfMonitoring(ctx, newDerived); err != nil || token != newDerived {
			t.Fatalf("upgrade bootstrap token=%q err=%v", token, err)
		}
		if store.Revision() == before {
			t.Fatal("revoking a stale self-monitoring token did not advance the auth revision")
		}
		if _, err := store.AuthenticateProjectAPIToken(
			ctx,
			oldDerived+"-legacy",
		); !errors.Is(err, ErrInvalidProjectAPIToken) {
			t.Fatalf("legacy self-monitoring token auth err=%v, want ErrInvalidProjectAPIToken", err)
		}

		// Re-running bootstrap with the same key is idempotent: nothing new is
		// created or revoked, so the auth revision stays put.
		settled := store.Revision()
		if _, token, err := store.BootstrapSelfMonitoring(ctx, newDerived); err != nil || token != newDerived {
			t.Fatalf("repeated bootstrap token=%q err=%v", token, err)
		}
		if store.Revision() != settled {
			t.Fatalf("repeated bootstrap advanced revision %d -> %d", settled, store.Revision())
		}
		tokens, err := store.ListProjectAPITokens(ctx, selfProject.ID)
		if err != nil {
			t.Fatal(err)
		}
		var active, revoked int
		for _, tok := range tokens {
			if tok.Name != SelfMonitoringTokenName {
				continue
			}
			if tok.Revoked {
				revoked++
			} else {
				active++
			}
		}
		if active != 1 || revoked != 2 {
			t.Fatalf("self-monitoring tokens active=%d revoked=%d want 1/2: %#v", active, revoked, tokens)
		}
	})
}

func TestBootstrapSelfMonitoringWebTokenLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	selfProject, backendToken, err := store.BootstrapSelfMonitoring(
		ctx,
		"lo_test-self-monitoring-derived-backend-token",
	)
	if err != nil {
		t.Fatal(err)
	}
	const derivedWeb = "lo_test-self-monitoring-derived-web-token"
	webToken1, err := store.BootstrapSelfMonitoringWebToken(ctx, selfProject.ID, derivedWeb)
	if err != nil {
		t.Fatal(err)
	}
	webToken2, err := store.BootstrapSelfMonitoringWebToken(ctx, selfProject.ID, derivedWeb)
	if err != nil {
		t.Fatal(err)
	}
	if webToken1 != derivedWeb || webToken2 != derivedWeb || webToken1 == backendToken {
		t.Fatalf("web tokens=(%q, %q) backend=%q", webToken1, webToken2, backendToken)
	}

	tokens, err := store.ListProjectAPITokens(ctx, selfProject.ID)
	if err != nil || len(tokens) != 2 {
		t.Fatalf("tokens=%#v err=%v", tokens, err)
	}
	var webMeta ProjectAPITokenInfo
	var foundWeb bool
	for _, tok := range tokens {
		if tok.Name == SelfMonitoringWebTokenName {
			webMeta = tok
			foundWeb = true
		}
	}
	if !foundWeb || webMeta.Revoked {
		t.Fatalf("missing active web self-monitoring token metadata: %#v", tokens)
	}
	if strings.Contains(fmt.Sprint(tokens), webToken1) {
		t.Fatal("web self-monitoring token leaked through metadata")
	}

	// Revoking and re-bootstrapping reactivates the derived web token.
	if err := store.RevokeProjectAPITokenByID(ctx, selfProject.ID, webMeta.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthenticateProjectAPIToken(ctx, derivedWeb); err == nil {
		t.Fatal("revoked web self-monitoring token unexpectedly authenticated")
	}
	if _, err := store.BootstrapSelfMonitoringWebToken(ctx, selfProject.ID, derivedWeb); err != nil {
		t.Fatal(err)
	}
	authedProject, err := store.AuthenticateProjectAPIToken(ctx, derivedWeb)
	if err != nil || authedProject.ID != selfProject.ID {
		t.Fatalf("reactivated web token auth=(%#v, %v)", authedProject, err)
	}

	// Bootstrapping with a rotated derived token activates the new one and revokes previous self-monitoring-web tokens
	// while keeping the backend self-monitoring token untouched.
	const rotatedWeb = "lo_test-self-monitoring-rotated-web-token"
	if _, err := store.BootstrapSelfMonitoringWebToken(ctx, selfProject.ID, rotatedWeb); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthenticateProjectAPIToken(ctx, derivedWeb); err == nil {
		t.Fatal("stale web self-monitoring token unexpectedly authenticated after key rotation")
	}
	if authedProject, err := store.AuthenticateProjectAPIToken(
		ctx,
		rotatedWeb,
	); err != nil ||
		authedProject.ID != selfProject.ID {
		t.Fatalf("rotated web token auth=(%#v, %v)", authedProject, err)
	}
	if authedBackend, err := store.AuthenticateProjectAPIToken(
		ctx,
		backendToken,
	); err != nil ||
		authedBackend.ID != selfProject.ID {
		t.Fatalf("backend self-monitoring token must stay active=(%#v, %v)", authedBackend, err)
	}

	// RevokeSelfMonitoringWebTokens revokes active browser tokens without touching the backend token.
	if err := store.RevokeSelfMonitoringWebTokens(ctx, selfProject.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AuthenticateProjectAPIToken(ctx, rotatedWeb); err == nil {
		t.Fatal("revoked web self-monitoring token unexpectedly authenticated")
	}
	if authedBackend, err := store.AuthenticateProjectAPIToken(
		ctx,
		backendToken,
	); err != nil ||
		authedBackend.ID != selfProject.ID {
		t.Fatalf("backend self-monitoring token must stay active after web revoke=(%#v, %v)", authedBackend, err)
	}

	// Cross-project token collision and malformed derived token must fail closed.
	other, err := store.CreateProject(ctx, "Other", "other-project")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.BootstrapSelfMonitoringWebToken(ctx, other.ID, derivedWeb); err == nil {
		t.Fatal("expected cross-project web self-monitoring token collision to fail")
	}
	if _, err := store.BootstrapSelfMonitoringWebToken(ctx, selfProject.ID, "lo_short"); err == nil {
		t.Fatal("expected short derived web self-monitoring token to fail")
	}
}

func TestSQLiteDSNEnforcesConnectionPragmasAndUTCTime(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// Force database/sql to discard the initial connection and open a fresh one
	// so DSN-level PRAGMAs are exercised across reconnects.
	store.db.SetMaxIdleConns(0)
	var fk, busyTimeout int
	if err := store.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if fk != 1 || busyTimeout != 5000 {
		t.Fatalf("sqlite connection pragmas after reconnect: foreign_keys=%d busy_timeout=%d", fk, busyTimeout)
	}

	// Verify Ent default timestamps and non-UTC inputs compare consistently in UTC.
	u, err := store.CreateUser(ctx, "tz-user", "password123", RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	if u.CreatedAt.Location() != time.UTC {
		t.Fatalf("user created_at location=%v want UTC", u.CreatedAt.Location())
	}
	cst := time.FixedZone("CST", 8*3600)
	expiredAt := time.Date(2026, 7, 17, 10, 0, 0, 0, cst) // 02:00 UTC
	activeAt := time.Date(2026, 7, 17, 14, 0, 0, 0, cst)  // 06:00 UTC
	cutoffUTC := time.Date(2026, 7, 17, 4, 0, 0, 0, time.UTC)
	if err := store.CreateAccountSession(ctx, AccountSession{
		Token: "tok-expired", UserID: u.ID, CreatedAt: expiredAt.Add(-time.Hour), ExpiresAt: expiredAt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAccountSession(ctx, AccountSession{
		Token: "tok-active", UserID: u.ID, CreatedAt: activeAt.Add(-time.Hour), ExpiresAt: activeAt,
	}); err != nil {
		t.Fatal(err)
	}
	deleted, err := store.DeleteExpiredSessions(ctx, cutoffUTC)
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteExpiredSessions deleted=%d err=%v want 1", deleted, err)
	}
	remaining, err := store.ListAccountSessions(ctx, u.ID, "", cutoffUTC)
	if err != nil || len(remaining) != 1 {
		t.Fatalf("remaining sessions=%d err=%v want 1", len(remaining), err)
	}
}

func TestDeletedProjectSlugCannotBeReusedAndTracksBlobCleanup(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		p, err := store.CreateProject(ctx, "Disposable", "reused-slug")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteProject(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		pending, err := store.ListPendingDeletedProjectBlobs(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 1 || pending[0] != "reused-slug" {
			t.Fatalf("pending deleted project blobs=%v want [reused-slug]", pending)
		}
		if _, err := store.CreateProject(ctx, "Reincarnated", "reused-slug"); !errors.Is(err, ErrProjectSlugReserved) {
			t.Fatalf("CreateProject with deleted slug err=%v want ErrProjectSlugReserved", err)
		}
		// Another project must not be able to mutate its slug (including onto a tombstoned slug).
		other, err := store.CreateProject(ctx, "Other", "other-slug")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateProject(ctx, other.ID, "Other", "reused-slug"); !errors.Is(
			err,
			ErrProjectSlugImmutable,
		) {
			t.Fatalf("UpdateProject slug mutation err=%v want ErrProjectSlugImmutable", err)
		}
		if _, err := store.UpdateProject(ctx, other.ID, "Other", "brand-new-slug"); !errors.Is(
			err,
			ErrProjectSlugImmutable,
		) {
			t.Fatalf("UpdateProject slug rename err=%v want ErrProjectSlugImmutable", err)
		}
		renamed, err := store.UpdateProject(ctx, other.ID, "Other Renamed", "other-slug")
		if err != nil || renamed.Name != "Other Renamed" || renamed.Slug != "other-slug" {
			t.Fatalf("UpdateProject same-slug rename=%+v err=%v", renamed, err)
		}
		if err := store.MarkDeletedProjectBlobsCleaned(ctx, "reused-slug", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		pending, err = store.ListPendingDeletedProjectBlobs(ctx, 10)
		if err != nil || len(pending) != 0 {
			t.Fatalf("pending after mark cleaned=%v err=%v", pending, err)
		}
	})
}

func TestDeleteProjectCleansAlertLeasesStatesOutboxAndReplays(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
		p, err := store.CreateProject(ctx, "Doomed", "doomed-full")
		if err != nil {
			t.Fatal(err)
		}
		survivor, err := store.CreateProject(ctx, "Survivor", "survivor-full")
		if err != nil {
			t.Fatal(err)
		}
		ch, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: p.Slug,
			Type:        "webhook",
			Name:        "shared-hook-name",
			Config:      map[string]any{"url": "https://example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		survivorCh, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: survivor.Slug,
			Type:        "webhook",
			Name:        "shared-hook-name",
			Config:      map[string]any{"url": "https://example.invalid/survivor"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutProjectAlertConfig(ctx, p.ID, ProjectAlertConfigUpdate{
			NewIssue: true, Regression: true, ChannelIDs: []int{ch.ID},
		}); err != nil {
			t.Fatal(err)
		}
		enabled := true
		rule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: p.Slug,
			Name:        "doomed-rule",
			Signal:      "metrics",
			Expression:  "up == 0",
			For:         "0s",
			Severity:    "warning",
			Labels:      map[string]string{},
			Annotations: map[string]string{},
			Enabled:     &enabled,
			ChannelIDs:  []int{ch.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "member-1", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AcquireAlertRuleLease(ctx, rule.ID, "member-1", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(
				store.dialect,
				`INSERT INTO notification_outbox(idempotency_key, project_id, rule_id, channel_id, payload, status, available_at, created_at, updated_at)
				 VALUES (?, ?, ?, ?, '{}', 'pending', ?, ?, ?)`,
			),
			"doomed-outbox-key",
			p.ID,
			rule.ID,
			ch.ID,
			now,
			now,
			now,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertReplaySegment(ctx, ReplaySegmentInput{
			ProjectID:     p.ID,
			SessionID:     "doomed-sess",
			Seq:           0,
			StartedAt:     now,
			LastSeenAt:    now,
			EventCount:    1,
			SizeBytes:     32,
			PayloadSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			MarkersJSON:   "[]",
			MaxSegments:   10,
			MaxBytes:      1024,
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := store.PinSourceMapUploads(
			ctx,
			p.ID,
			[]string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			15*time.Minute,
		); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.ClaimSourceMapOrphans(
			ctx,
			p.ID,
			[]string{"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
			5*time.Minute,
		); err != nil {
			t.Fatal(err)
		}

		if _, err := store.db.ExecContext(
			ctx,
			bind(
				store.dialect,
				`INSERT INTO notification_deliveries(channel_id, rule_id, status, error, attempts, created_at)
				 VALUES (?, NULL, 'sent', '', 1, ?), (?, ?, 'sent', '', 1, ?)`,
			),
			ch.ID,
			now,
			ch.ID,
			rule.ID,
			now,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(
			ctx,
			bind(
				store.dialect,
				`INSERT INTO notification_deliveries(channel_id, rule_id, status, error, attempts, created_at)
				 VALUES (?, NULL, 'sent', '', 1, ?)`,
			),
			survivorCh.ID,
			now,
		); err != nil {
			t.Fatal(err)
		}

		if err := store.DeleteProject(ctx, p.ID); err != nil {
			t.Fatalf("DeleteProject: %v", err)
		}
		for _, check := range []struct {
			table string
			query string
			arg   int
		}{
			{"notification_channels", `SELECT COUNT(*) FROM notification_channels WHERE project_id = ?`, p.ID},
			{"notification_deliveries", `SELECT COUNT(*) FROM notification_deliveries WHERE channel_id = ?`, ch.ID},
			{"alert_rule_channels", `SELECT COUNT(*) FROM alert_rule_channels WHERE alert_rule_id = ?`, rule.ID},
			{"project_alert_configs", `SELECT COUNT(*) FROM project_alert_configs WHERE project_id = ?`, p.ID},
			{"alert_rule_leases", `SELECT COUNT(*) FROM alert_rule_leases WHERE rule_id = ?`, rule.ID},
			{"alert_rule_states", `SELECT COUNT(*) FROM alert_rule_states WHERE rule_id = ?`, rule.ID},
			{"notification_outbox", `SELECT COUNT(*) FROM notification_outbox WHERE project_id = ?`, p.ID},
			{"replay_segments", `SELECT COUNT(*) FROM replay_segments WHERE project_id = ?`, p.ID},
			{"replay_sessions", `SELECT COUNT(*) FROM replay_sessions WHERE project_id = ?`, p.ID},
			{"source_map_upload_pins", `SELECT COUNT(*) FROM source_map_upload_pins WHERE project_id = ?`, p.ID},
			{"source_map_sweep_claims", `SELECT COUNT(*) FROM source_map_sweep_claims WHERE project_id = ?`, p.ID},
		} {
			var count int
			if err := store.db.QueryRowContext(ctx, bind(store.dialect, check.query), check.arg).
				Scan(&count); err != nil {
				t.Fatalf("query %s: %v", check.table, err)
			}
			if count != 0 {
				t.Fatalf("%s retained %d rows after DeleteProject", check.table, count)
			}
		}
		var survivorDeliveries int
		if err := store.db.QueryRowContext(
			ctx,
			bind(store.dialect, `SELECT COUNT(*) FROM notification_deliveries WHERE channel_id = ?`),
			survivorCh.ID,
		).Scan(&survivorDeliveries); err != nil || survivorDeliveries != 1 {
			t.Fatalf("survivor deliveries=%d err=%v want 1", survivorDeliveries, err)
		}
		if _, err := store.NotificationChannelForProject(ctx, survivor.Slug, survivorCh.ID); err != nil {
			t.Fatalf("survivor channel unexpectedly deleted: %v", err)
		}
	})
}

func TestBatchedRetentionDeletesAcrossBatchesAndNewTables(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		p, err := store.CreateProject(ctx, "Retain", "retain-batch")
		if err != nil {
			t.Fatal(err)
		}
		u, err := store.CreateUser(ctx, "retain-user", "password123", RoleUser)
		if err != nil {
			t.Fatal(err)
		}
		ch, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: p.Slug,
			Type:        "webhook",
			Name:        "retain-hook",
			Config:      map[string]any{"url": "https://example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
		old := now.Add(-48 * time.Hour)
		fresh := now.Add(-1 * time.Hour)
		cutoff := now.Add(-24 * time.Hour)

		// Seed > retentionDeleteBatchSize expired audit rows to exercise multi-batch deletion.
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		insertAudit := bind(
			store.dialect,
			`INSERT INTO audit_events(action, actor_username, created_at) VALUES ('test', 'bot', ?)`,
		)
		for i := range retentionDeleteBatchSize + 37 {
			ts := old
			if i == retentionDeleteBatchSize+36 {
				ts = fresh
			}
			if _, err := tx.ExecContext(ctx, insertAudit, ts); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		deletedAudit, err := store.DeleteAuditBefore(ctx, cutoff)
		if err != nil || deletedAudit != retentionDeleteBatchSize+36 {
			t.Fatalf("DeleteAuditBefore deleted=%d err=%v want %d", deletedAudit, err, retentionDeleteBatchSize+36)
		}

		// Seed expired + active sessions.
		if err := store.CreateAccountSession(ctx, AccountSession{
			Token: "sess-old", UserID: u.ID, CreatedAt: old, ExpiresAt: old,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateAccountSession(ctx, AccountSession{
			Token: "sess-fresh", UserID: u.ID, CreatedAt: fresh, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if n, err := store.DeleteExpiredSessions(ctx, cutoff); err != nil || n != 1 {
			t.Fatalf("DeleteExpiredSessions n=%d err=%v want 1", n, err)
		}

		// Seed expired + fresh notification_deliveries.
		for _, ts := range []time.Time{old, fresh} {
			if _, err := store.db.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO notification_deliveries(channel_id, status, error, attempts, created_at) VALUES (?, 'sent', '', 1, ?)`,
				),
				ch.ID,
				ts,
			); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := store.DeleteExpiredNotificationDeliveries(ctx, cutoff); err != nil || n != 1 {
			t.Fatalf("DeleteExpiredNotificationDeliveries n=%d err=%v want 1", n, err)
		}

		// Seed notification_outbox: old delivered & dead should be deleted; old pending & fresh delivered kept.
		for _, item := range []struct {
			key, status string
			ts          time.Time
		}{
			{"old-delivered", "delivered", old},
			{"old-dead", "dead", old},
			{"old-pending", "pending", old},
			{"fresh-delivered", "delivered", fresh},
		} {
			if _, err := store.db.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO notification_outbox(idempotency_key, project_id, channel_id, payload, status, available_at, created_at, updated_at)
					 VALUES (?, ?, ?, '{}', ?, ?, ?, ?)`,
				),
				item.key,
				p.ID,
				ch.ID,
				item.status,
				item.ts,
				item.ts,
				item.ts,
			); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := store.DeleteExpiredNotificationOutbox(ctx, cutoff); err != nil || n != 2 {
			t.Fatalf("DeleteExpiredNotificationOutbox n=%d err=%v want 2", n, err)
		}
		var outboxRemaining int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_outbox`).
			Scan(&outboxRemaining); err != nil ||
			outboxRemaining != 2 {
			t.Fatalf("remaining outbox=%d err=%v want 2", outboxRemaining, err)
		}
	})
}
