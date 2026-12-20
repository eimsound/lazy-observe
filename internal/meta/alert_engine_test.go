package meta

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"
)

func TestAlertEngineMembershipLeaseAndFencing(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.client.Project.Create().SetName("Ownership").SetSlug("ownership").Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.client.AlertRule.Create().
			SetProjectID(project.ID).
			SetName("Owned rule").
			SetExpr("up == 0").
			Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AcquireAlertRuleLease(
			ctx,
			rule.ID,
			"engine-a",
			time.Minute,
		); !errors.Is(
			err,
			ErrInactiveAlertEngineMember,
		) {
			t.Fatalf("inactive member acquire error=%v", err)
		}
		for _, memberID := range []string{"engine-a", "engine-b"} {
			member, err := store.HeartbeatAlertEngine(ctx, memberID, time.Minute)
			if err != nil || member.MemberID != memberID || !member.ExpiresAt.After(member.HeartbeatAt) {
				t.Fatalf("heartbeat member=%#v err=%v", member, err)
			}
		}
		members, err := store.ActiveAlertEngineMembers(ctx)
		if err != nil || len(members) != 2 || members[0].MemberID != "engine-a" || members[1].MemberID != "engine-b" {
			t.Fatalf("active members=%v err=%v", members, err)
		}

		leaseA, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-a", time.Minute)
		if err != nil || leaseA.Epoch != 1 || leaseA.OwnerID != "engine-a" {
			t.Fatalf("lease A=%#v err=%v", leaseA, err)
		}
		renewedA, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-a", time.Minute)
		if err != nil || renewedA.Epoch != leaseA.Epoch {
			t.Fatalf("same-owner acquire=%#v err=%v", renewedA, err)
		}
		if _, err := store.AcquireAlertRuleLease(
			ctx,
			rule.ID,
			"engine-b",
			time.Minute,
		); !errors.Is(
			err,
			ErrRuleLeaseHeld,
		) {
			t.Fatalf("competing acquire error=%v", err)
		}

		now := time.Now().UTC()
		pending := now.Add(-time.Minute)
		value := 1.5
		state := AlertRuleState{
			RuleID:          rule.ID,
			Fingerprint:     "instance=api-1",
			Status:          "pending",
			PendingSince:    &pending,
			LastEvaluatedAt: now,
			Labels:          map[string]string{"instance": "api-1"},
			Annotations:     map[string]string{"summary": "down"},
			Value:           &value,
		}
		if err := store.PutAlertRuleState(ctx, state, "engine-a", leaseA.Epoch); err != nil {
			t.Fatal(err)
		}
		expireLease := `UPDATE alert_rule_leases SET expires_at = datetime('now', '-1 hour') WHERE rule_id = ?`
		if store.dialect == "postgres" {
			expireLease = `UPDATE alert_rule_leases SET expires_at = CURRENT_TIMESTAMP - INTERVAL '1 hour' WHERE rule_id = ?`
		}
		if _, err := store.db.ExecContext(ctx, bind(store.dialect, expireLease), rule.ID); err != nil {
			t.Fatal(err)
		}
		leaseB, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-b", time.Minute)
		if err != nil || leaseB.Epoch != leaseA.Epoch+1 {
			t.Fatalf("lease B=%#v err=%v", leaseB, err)
		}
		if err := store.PutAlertRuleState(ctx, state, "engine-a", leaseA.Epoch); !errors.Is(err, ErrStaleRuleFence) {
			t.Fatalf("stale owner state error=%v", err)
		}
		firing := now
		state.Status = "firing"
		state.FiringSince = &firing
		state.LastEvaluatedAt = now.Add(time.Second)
		if err := store.PutAlertRuleState(ctx, state, "engine-b", leaseB.Epoch); err != nil {
			t.Fatal(err)
		}
		states, err := store.AlertRuleStates(ctx, rule.ID)
		if err != nil || len(states) != 1 || states[0].Status != "firing" || states[0].LeaseEpoch != leaseB.Epoch ||
			states[0].Labels["instance"] != "api-1" {
			t.Fatalf("states=%#v err=%v", states, err)
		}
		if _, err := store.RenewAlertRuleLease(
			ctx,
			rule.ID,
			"engine-a",
			leaseA.Epoch,
			time.Minute,
		); !errors.Is(
			err,
			ErrStaleRuleFence,
		) {
			t.Fatalf("stale renew error=%v", err)
		}
		if _, err := store.RenewAlertRuleLease(ctx, rule.ID, "engine-b", leaseB.Epoch, time.Minute); err != nil {
			t.Fatal(err)
		}
		if released, err := store.ReleaseAlertRuleLease(
			ctx,
			rule.ID,
			"engine-a",
			leaseA.Epoch,
		); err != nil ||
			released {
			t.Fatalf("stale release=%v err=%v", released, err)
		}
		if released, err := store.ReleaseAlertRuleLease(
			ctx,
			rule.ID,
			"engine-b",
			leaseB.Epoch,
		); err != nil ||
			!released {
			t.Fatalf("current release=%v err=%v", released, err)
		}
		if err := store.PutAlertRuleState(ctx, state, "engine-b", leaseB.Epoch); !errors.Is(err, ErrStaleRuleFence) {
			t.Fatalf("released lease write error=%v", err)
		}
		// Re-acquiring after release must advance epoch monotonically rather
		// than resetting back to 1.
		leaseAfterRelease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-a", time.Minute)
		if err != nil || leaseAfterRelease.Epoch != leaseB.Epoch+1 {
			t.Fatalf("re-acquire after release=%#v want epoch=%d err=%v", leaseAfterRelease, leaseB.Epoch+1, err)
		}
		if err := store.PauseAlertRuleEvaluation(ctx, rule.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.ActivateAlertRuleEvaluation(ctx, rule.ID, "native"); err != nil {
			t.Fatal(err)
		}
		leaseAfterPause, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-b", time.Minute)
		if err != nil || leaseAfterPause.Epoch <= leaseAfterRelease.Epoch {
			t.Fatalf(
				"re-acquire after pause=%#v want epoch>%d err=%v",
				leaseAfterPause,
				leaseAfterRelease.Epoch,
				err,
			)
		}
		renewed, stale, err := store.RenewAlertRuleLeases(ctx, "engine-b", []AlertRuleLease{
			leaseAfterPause,
			{RuleID: rule.ID, OwnerID: "engine-b", Epoch: leaseAfterRelease.Epoch},
		}, time.Minute)
		if err != nil || len(renewed) != 1 || len(stale) != 1 ||
			renewed[0].Epoch != leaseAfterPause.Epoch || stale[0].Epoch != leaseAfterRelease.Epoch {
			t.Fatalf("batch renew renewed=%#v stale=%#v err=%v", renewed, stale, err)
		}

		if _, err := store.db.ExecContext(
			ctx,
			`UPDATE alert_engine_members SET expires_at = CURRENT_TIMESTAMP`,
		); err != nil {
			t.Fatal(err)
		}
		if deleted, err := store.DeleteExpiredAlertEngineMembers(ctx); err != nil || deleted != 2 {
			t.Fatalf("deleted members=%d err=%v", deleted, err)
		}
	})
}

// A lease acquired mid-second must keep its full TTL. SQLite datetime() and CURRENT_TIMESTAMP
// have whole-second precision, so truncated expiries made a 1s lease die at the next second boundary.
func TestAlertRuleLeaseKeepsFullTTLAcrossSecondBoundary(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.client.Project.Create().SetName("Precision").SetSlug("precision").Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.client.AlertRule.Create().SetProjectID(project.ID).SetName("Precise").SetExpr("up").Save(ctx)
		if err != nil {
			t.Fatal(err)
		}
		const ttl = time.Second
		sleepUntilSubsecond(600 * time.Millisecond)
		before := time.Now()
		member, err := store.HeartbeatAlertEngine(ctx, "engine-precise", ttl)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-precise", ttl)
		if err != nil {
			t.Fatal(err)
		}
		minExpiry := before.Add(ttl - 50*time.Millisecond)
		if member.ExpiresAt.Before(minExpiry) || lease.ExpiresAt.Before(minExpiry) {
			t.Fatalf("expiries truncated: acquired=%s member=%s lease=%s", before.UTC().Format(time.StampMilli),
				member.ExpiresAt.UTC().Format(time.StampMilli), lease.ExpiresAt.UTC().Format(time.StampMilli))
		}
		sleepUntilSubsecond(50 * time.Millisecond)
		if _, err := store.RenewAlertRuleLease(ctx, rule.ID, "engine-precise", lease.Epoch, ttl); err != nil {
			t.Fatalf("renew %s after acquire within TTL: %v", time.Since(before).Round(time.Millisecond), err)
		}
	})
}

// sleepUntilSubsecond sleeps until the wall clock next reaches the given offset within a second.
func sleepUntilSubsecond(offset time.Duration) {
	now := time.Now()
	target := now.Truncate(time.Second).Add(offset)
	if !target.After(now) {
		target = target.Add(time.Second)
	}
	time.Sleep(target.Sub(now))
}

func TestDeleteAlertEngineMember(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		if _, err := store.HeartbeatAlertEngine(ctx, "engine-graceful", time.Minute); err != nil {
			t.Fatal(err)
		}
		if deleted, err := store.DeleteAlertEngineMember(ctx, "engine-graceful"); err != nil || !deleted {
			t.Fatalf("delete member=%v err=%v", deleted, err)
		}
		if deleted, err := store.DeleteAlertEngineMember(ctx, "engine-graceful"); err != nil || deleted {
			t.Fatalf("delete missing member=%v err=%v", deleted, err)
		}
	})
}

func TestPostgresConcurrentAlertRuleLeaseHasOneWinner(t *testing.T) {
	if os.Getenv("LO_TEST_PG") != "1" {
		t.Skip("set LO_TEST_PG=1 to run PostgreSQL metadata tests")
	}
	store := newPostgresTestStore(t)
	ctx := context.Background()
	project, err := store.client.Project.Create().SetName("Lease race").SetSlug("lease-race").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.client.AlertRule.Create().SetProjectID(project.ID).SetName("Race").SetExpr("up").Save(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, memberID := range []string{"engine-a", "engine-b"} {
		if _, err := store.HeartbeatAlertEngine(ctx, memberID, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, memberID := range []string{"engine-a", "engine-b"} {
		wg.Add(1)
		go func(memberID string) {
			defer wg.Done()
			<-start
			_, err := store.AcquireAlertRuleLease(ctx, rule.ID, memberID, time.Minute)
			results <- err
		}(memberID)
	}
	close(start)
	wg.Wait()
	close(results)
	winners, held := 0, 0
	for err := range results {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, ErrRuleLeaseHeld):
			held++
		default:
			t.Fatal(fmt.Errorf("unexpected lease race result: %w", err))
		}
	}
	if winners != 1 || held != 1 {
		t.Fatalf("lease race winners=%d held=%d", winners, held)
	}
}

func TestActiveAlertRuleLeasesDualDialect(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()

		// Invalid member ID is rejected before querying.
		if _, _, err := store.ActiveAlertRuleLeases(ctx, ""); err == nil {
			t.Fatal("expected error for empty member ID")
		}
		if _, _, err := store.ActiveAlertRuleLeases(ctx, " padded "); err == nil {
			t.Fatal("expected error for whitespace-padded member ID")
		}

		// Missing member returns ErrInactiveAlertEngineMember.
		if _, _, err := store.ActiveAlertRuleLeases(
			ctx,
			"missing-member",
		); !errors.Is(
			err,
			ErrInactiveAlertEngineMember,
		) {
			t.Fatalf("missing member err=%v want ErrInactiveAlertEngineMember", err)
		}

		baseTime := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		curTime := baseTime
		store.SetDatabaseClockForTest(func() time.Time { return curTime })
		defer store.SetDatabaseClockForTest(nil)

		project, err := store.CreateProject(ctx, "ActiveLeases", "active-leases")
		if err != nil {
			t.Fatal(err)
		}
		var ruleIDs []int
		for i := range 4 {
			r, createErr := store.CreateAlertRule(ctx, AlertRuleCreate{
				ProjectSlug: project.Slug,
				Name:        fmt.Sprintf("LeaseRule-%d", i),
				Signal:      "metrics",
				Expression:  "up == 0",
				For:         "0s",
				Severity:    "warning",
			})
			if createErr != nil {
				t.Fatal(createErr)
			}
			ruleIDs = append(ruleIDs, r.ID)
		}

		if _, err := store.HeartbeatAlertEngine(ctx, "engine-a", 30*time.Second); err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "engine-b", 30*time.Second); err != nil {
			t.Fatal(err)
		}

		// Active member with 0 leases returns empty slice, database clock timestamp, and nil error.
		leases, dbNow, err := store.ActiveAlertRuleLeases(ctx, "engine-a")
		if err != nil || len(leases) != 0 || !dbNow.Equal(baseTime) {
			t.Fatalf("active member with 0 leases: leases=%#v dbNow=%v (want %v) err=%v",
				leases, dbNow, baseTime, err)
		}

		// Acquire: rule 0 (10s TTL), rule 1 (20s TTL), rule 2 (20s TTL then released), rule 3 (held by engine-b).
		lease0, err := store.AcquireAlertRuleLease(ctx, ruleIDs[0], "engine-a", 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		lease1, err := store.AcquireAlertRuleLease(ctx, ruleIDs[1], "engine-a", 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		lease2, err := store.AcquireAlertRuleLease(ctx, ruleIDs[2], "engine-a", 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if released, relErr := store.ReleaseAlertRuleLease(ctx, ruleIDs[2], "engine-a", lease2.Epoch); relErr != nil ||
			!released {
			t.Fatalf("release rule 2: released=%v err=%v", released, relErr)
		}
		if _, err := store.AcquireAlertRuleLease(ctx, ruleIDs[3], "engine-b", 20*time.Second); err != nil {
			t.Fatal(err)
		}

		// At t0 + 5.000s (exact TTL/2 boundary for rule 0's 10s TTL, 15s left for rule 1):
		// remaining life on the database clock matches exact expected durations on both dialects.
		curTime = baseTime.Add(5 * time.Second)
		leases, dbNow, err = store.ActiveAlertRuleLeases(ctx, "engine-a")
		if err != nil {
			t.Fatal(err)
		}
		if !dbNow.Equal(curTime) || len(leases) != 2 ||
			leases[0].ExpiresAt.Sub(dbNow) != 5*time.Second ||
			leases[1].ExpiresAt.Sub(dbNow) != 15*time.Second {
			t.Fatalf("at 5.000s: dbNow=%v leases=%#v want remaining [5s, 15s]", dbNow, leases)
		}

		// At t0 + 9.999s (1ms before rule 0 expires): both rule 0 and rule 1 are active with exact ms remaining.
		curTime = baseTime.Add(10*time.Second - time.Millisecond)
		leases, dbNow, err = store.ActiveAlertRuleLeases(ctx, "engine-a")
		if err != nil {
			t.Fatal(err)
		}
		if !dbNow.Equal(curTime) || len(leases) != 2 ||
			leases[0].RuleID != ruleIDs[0] || leases[0].OwnerID != "engine-a" || leases[0].Epoch != lease0.Epoch ||
			leases[0].ExpiresAt.IsZero() || leases[0].UpdatedAt.IsZero() ||
			leases[0].ExpiresAt.Sub(dbNow) != time.Millisecond ||
			leases[1].RuleID != ruleIDs[1] || leases[1].OwnerID != "engine-a" || leases[1].Epoch != lease1.Epoch ||
			leases[1].ExpiresAt.IsZero() || leases[1].UpdatedAt.IsZero() ||
			leases[1].ExpiresAt.Sub(dbNow) != 10*time.Second+time.Millisecond {
			t.Fatalf("leases at 9.999s=%#v dbNow=%v want rules [%d,%d]", leases, dbNow, ruleIDs[0], ruleIDs[1])
		}

		// At exact expiry boundary t0 + 10.000s: rule 0 is expired (expires_at > CURRENT_TIMESTAMP is false),
		// only rule 1 remains active with 10s remaining.
		curTime = baseTime.Add(10 * time.Second)
		leases, dbNow, err = store.ActiveAlertRuleLeases(ctx, "engine-a")
		if err != nil {
			t.Fatal(err)
		}
		if !dbNow.Equal(curTime) || len(leases) != 1 || leases[0].RuleID != ruleIDs[1] ||
			leases[0].Epoch != lease1.Epoch || leases[0].ExpiresAt.Sub(dbNow) != 10*time.Second {
			t.Fatalf("leases at 10.000s=%#v dbNow=%v want only rule %d with 10s remaining", leases, dbNow, ruleIDs[1])
		}

		// Renew rule 1 with 30s TTL (expires at t0 + 40s), then advance to member expiry boundary t0 + 30s:
		// even though rule 1 lease expires at t0 + 40s, engine-a's membership expired at t0 + 30s -> ErrInactiveAlertEngineMember.
		if _, err := store.RenewAlertRuleLease(ctx, ruleIDs[1], "engine-a", lease1.Epoch, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		curTime = baseTime.Add(30 * time.Second)
		if _, _, err := store.ActiveAlertRuleLeases(ctx, "engine-a"); !errors.Is(err, ErrInactiveAlertEngineMember) {
			t.Fatalf("expired member err=%v want ErrInactiveAlertEngineMember", err)
		}

		// Statement count check: ActiveAlertRuleLeases executes a single SQL statement regardless of lease count,
		// and works with the real database clock (no SetDatabaseClockForTest override).
		curTime = baseTime.Add(5 * time.Second)
		if _, err := store.HeartbeatAlertEngine(ctx, "engine-batch", time.Minute); err != nil {
			t.Fatal(err)
		}
		for i := range 20 {
			r, createErr := store.CreateAlertRule(ctx, AlertRuleCreate{
				ProjectSlug: project.Slug,
				Name:        fmt.Sprintf("BatchRule-%02d", i),
				Signal:      "metrics",
				Expression:  "up == 0",
				For:         "0s",
				Severity:    "warning",
			})
			if createErr != nil {
				t.Fatal(createErr)
			}
			if _, acqErr := store.AcquireAlertRuleLease(ctx, r.ID, "engine-batch", time.Minute); acqErr != nil {
				t.Fatal(acqErr)
			}
		}
		recStore, rec := openRecordingStore(t, store)
		recStore.SetDatabaseClockForTest(func() time.Time { return curTime })
		defer recStore.SetDatabaseClockForTest(nil)
		rec.reset(false)
		batchLeases, batchNow, err := recStore.ActiveAlertRuleLeases(ctx, "engine-batch")
		if err != nil {
			t.Fatal(err)
		}
		if len(batchLeases) != 20 || !batchNow.Equal(curTime) {
			t.Fatalf("batch leases=%d batchNow=%v want 20 / %v", len(batchLeases), batchNow, curTime)
		}
		if stmts := rec.snapshot(); len(stmts) != 1 {
			t.Fatalf("ActiveAlertRuleLeases issued %d SQL statements, want 1: %#v", len(stmts), stmts)
		}

		// Real database clock smoke check (without SetDatabaseClockForTest) on both SQLite and PostgreSQL.
		store.SetDatabaseClockForTest(nil)
		if _, err := store.HeartbeatAlertEngine(ctx, "engine-real-clock", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AcquireAlertRuleLease(ctx, ruleIDs[0], "engine-real-clock", 20*time.Second); err != nil {
			t.Fatal(err)
		}
		realLeases, realDBNow, err := store.ActiveAlertRuleLeases(ctx, "engine-real-clock")
		if err != nil {
			t.Fatal(err)
		}
		if len(realLeases) != 1 || realDBNow.IsZero() {
			t.Fatalf("real clock leases=%#v dbNow=%v", realLeases, realDBNow)
		}
		if rem := realLeases[0].ExpiresAt.Sub(realDBNow); rem <= 10*time.Second || rem > 21*time.Second {
			t.Fatalf("real clock remaining=%s want in (10s, 21s]", rem)
		}
	})
}
