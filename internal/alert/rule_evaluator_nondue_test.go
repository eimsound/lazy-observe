package alert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eimsound/lazy-observe/internal/alert/ownership"
	"github.com/eimsound/lazy-observe/internal/meta"
)

type countingEvaluatorStore struct {
	base evaluatorStore

	heartbeatCalls        atomic.Int64
	deleteExpiredCalls    atomic.Int64
	deleteMemberCalls     atomic.Int64
	activeMembersCalls    atomic.Int64
	evalRulesCalls        atomic.Int64
	activeLeasesCalls     atomic.Int64
	acquireLeaseCalls     atomic.Int64
	ruleByIDCalls         atomic.Int64
	renewLeasesCalls      atomic.Int64
	releaseLeaseCalls     atomic.Int64
	ruleStatesCalls       atomic.Int64
	policySnapshotCalls   atomic.Int64
	projectFiringCalls    atomic.Int64
	platformFiringCalls   atomic.Int64
	commitEvaluationCalls atomic.Int64
}

func (c *countingEvaluatorStore) reset() {
	c.heartbeatCalls.Store(0)
	c.deleteExpiredCalls.Store(0)
	c.deleteMemberCalls.Store(0)
	c.activeMembersCalls.Store(0)
	c.evalRulesCalls.Store(0)
	c.activeLeasesCalls.Store(0)
	c.acquireLeaseCalls.Store(0)
	c.ruleByIDCalls.Store(0)
	c.renewLeasesCalls.Store(0)
	c.releaseLeaseCalls.Store(0)
	c.ruleStatesCalls.Store(0)
	c.policySnapshotCalls.Store(0)
	c.projectFiringCalls.Store(0)
	c.platformFiringCalls.Store(0)
	c.commitEvaluationCalls.Store(0)
}

func (c *countingEvaluatorStore) total() int64 {
	return c.heartbeatCalls.Load() +
		c.deleteExpiredCalls.Load() +
		c.deleteMemberCalls.Load() +
		c.activeMembersCalls.Load() +
		c.evalRulesCalls.Load() +
		c.activeLeasesCalls.Load() +
		c.acquireLeaseCalls.Load() +
		c.ruleByIDCalls.Load() +
		c.renewLeasesCalls.Load() +
		c.releaseLeaseCalls.Load() +
		c.ruleStatesCalls.Load() +
		c.policySnapshotCalls.Load() +
		c.projectFiringCalls.Load() +
		c.platformFiringCalls.Load() +
		c.commitEvaluationCalls.Load()
}

func (c *countingEvaluatorStore) HeartbeatAlertEngine(
	ctx context.Context,
	memberID string,
	ttl time.Duration,
) (meta.AlertEngineMember, error) {
	c.heartbeatCalls.Add(1)
	return c.base.HeartbeatAlertEngine(ctx, memberID, ttl)
}

func (c *countingEvaluatorStore) DeleteExpiredAlertEngineMembers(ctx context.Context) (int64, error) {
	c.deleteExpiredCalls.Add(1)
	return c.base.DeleteExpiredAlertEngineMembers(ctx)
}

func (c *countingEvaluatorStore) DeleteAlertEngineMember(ctx context.Context, memberID string) (bool, error) {
	c.deleteMemberCalls.Add(1)
	return c.base.DeleteAlertEngineMember(ctx, memberID)
}

func (c *countingEvaluatorStore) ActiveAlertEngineMembers(ctx context.Context) ([]meta.AlertEngineMember, error) {
	c.activeMembersCalls.Add(1)
	return c.base.ActiveAlertEngineMembers(ctx)
}

func (c *countingEvaluatorStore) AlertEvaluationRules(ctx context.Context) ([]meta.AlertRuleView, error) {
	c.evalRulesCalls.Add(1)
	return c.base.AlertEvaluationRules(ctx)
}

func (c *countingEvaluatorStore) ActiveAlertRuleLeases(
	ctx context.Context,
	memberID string,
) ([]meta.AlertRuleLease, time.Time, error) {
	c.activeLeasesCalls.Add(1)
	return c.base.ActiveAlertRuleLeases(ctx, memberID)
}

func (c *countingEvaluatorStore) AcquireAlertRuleLease(
	ctx context.Context,
	ruleID int,
	memberID string,
	ttl time.Duration,
) (meta.AlertRuleLease, error) {
	c.acquireLeaseCalls.Add(1)
	return c.base.AcquireAlertRuleLease(ctx, ruleID, memberID, ttl)
}

func (c *countingEvaluatorStore) AlertRuleByID(ctx context.Context, id int) (meta.AlertRuleView, error) {
	c.ruleByIDCalls.Add(1)
	return c.base.AlertRuleByID(ctx, id)
}

func (c *countingEvaluatorStore) RenewAlertRuleLeases(
	ctx context.Context,
	memberID string,
	leases []meta.AlertRuleLease,
	ttl time.Duration,
) ([]meta.AlertRuleLease, []meta.AlertRuleLease, error) {
	c.renewLeasesCalls.Add(1)
	return c.base.RenewAlertRuleLeases(ctx, memberID, leases, ttl)
}

func (c *countingEvaluatorStore) ReleaseAlertRuleLease(
	ctx context.Context,
	ruleID int,
	memberID string,
	epoch int64,
) (bool, error) {
	c.releaseLeaseCalls.Add(1)
	return c.base.ReleaseAlertRuleLease(ctx, ruleID, memberID, epoch)
}

func (c *countingEvaluatorStore) AlertRuleStates(ctx context.Context, ruleID int) ([]meta.AlertRuleState, error) {
	c.ruleStatesCalls.Add(1)
	return c.base.AlertRuleStates(ctx, ruleID)
}

func (c *countingEvaluatorStore) AlertPolicySnapshot(
	ctx context.Context,
	projectID int,
	now time.Time,
) (meta.AlertPolicySnapshot, error) {
	c.policySnapshotCalls.Add(1)
	return c.base.AlertPolicySnapshot(ctx, projectID, now)
}

func (c *countingEvaluatorStore) ProjectFiringAlertRuleStates(
	ctx context.Context,
	projectID int,
) ([]meta.AlertRuleState, error) {
	c.projectFiringCalls.Add(1)
	return c.base.ProjectFiringAlertRuleStates(ctx, projectID)
}

func (c *countingEvaluatorStore) ProjectFiringPlatformAlertStates(
	ctx context.Context,
	projectID int,
) ([]meta.PlatformAlertState, error) {
	c.platformFiringCalls.Add(1)
	return c.base.ProjectFiringPlatformAlertStates(ctx, projectID)
}

func (c *countingEvaluatorStore) CommitNativeAlertEvaluation(
	ctx context.Context,
	evaluation meta.NativeAlertEvaluation,
) error {
	c.commitEvaluationCalls.Add(1)
	return c.base.CommitNativeAlertEvaluation(ctx, evaluation)
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func captureWarnLogs(t *testing.T) *lockedLogBuffer {
	t.Helper()
	buf := &lockedLogBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// TestNativeEvaluatorNonDueTickStoreCallsAreConstant verifies that an
// evaluation tick with N owned, eligible, non-due rules issues an exact O(1)
// number of store calls independent of N, and when D rules are due the
// per-rule work scales strictly with D.
func TestNativeEvaluatorNonDueTickStoreCallsAreConstant(t *testing.T) {
	run := func(t *testing.T, totalRules, dueRules int) *countingEvaluatorStore {
		t.Helper()
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "CountProj", "count-proj")
		if err != nil {
			t.Fatal(err)
		}
		for i := range totalRules {
			interval := "10m"
			if i < dueRules {
				interval = "5s"
			}
			if _, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               fmt.Sprintf("Rule-%04d", i),
				Signal:             "metrics",
				Expression:         "vector(0)",
				For:                "0s",
				EvaluationInterval: interval,
				Severity:           "warning",
			}); err != nil {
				t.Fatal(err)
			}
		}

		var cur atomic.Int64
		t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
		cur.Store(t0.UnixNano())
		query := &countingRuleQuery{}
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:           store,
			Query:           query,
			MemberID:        "count-member",
			TickInterval:    5 * time.Second,
			MetricsInterval: 5 * time.Second,
			LeaseTTL:        10 * time.Minute,
			MemberTTL:       10 * time.Minute,
			Now:             func() time.Time { return time.Unix(0, cur.Load()).UTC() },
		})
		counter := &countingEvaluatorStore{base: store}
		eval.store = counter

		// Warmup tick acquires leases and evaluates every rule once.
		eval.evaluateCycle(ctx)
		if got := int(query.calls.Load()); got != totalRules {
			t.Fatalf("warmup queries=%d want %d", got, totalRules)
		}

		// Second tick at +5s: only dueRules are due; all remaining rules are idle with held leases.
		query.calls.Store(0)
		counter.reset()
		cur.Store(t0.Add(5 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)
		if got := int(query.calls.Load()); got != dueRules {
			t.Fatalf("tick queries=%d want %d", got, dueRules)
		}
		return counter
	}

	// N = 1 and N = 200 with D = 0 due must execute the exact same 4 store calls:
	// HeartbeatAlertEngine + ActiveAlertEngineMembers + AlertEvaluationRules + ActiveAlertRuleLeases.
	for _, n := range []int{1, 200} {
		c := run(t, n, 0)
		if c.heartbeatCalls.Load() != 1 ||
			c.activeMembersCalls.Load() != 1 ||
			c.evalRulesCalls.Load() != 1 ||
			c.activeLeasesCalls.Load() != 1 ||
			c.acquireLeaseCalls.Load() != 0 ||
			c.ruleByIDCalls.Load() != 0 ||
			c.releaseLeaseCalls.Load() != 0 ||
			c.ruleStatesCalls.Load() != 0 ||
			c.commitEvaluationCalls.Load() != 0 ||
			c.total() != 4 {
			t.Fatalf(
				"N=%d D=0 unexpected store calls: total=%d heartbeat=%d members=%d rules=%d activeLeases=%d acquire=%d reload=%d release=%d states=%d commit=%d",
				n,
				c.total(),
				c.heartbeatCalls.Load(),
				c.activeMembersCalls.Load(),
				c.evalRulesCalls.Load(),
				c.activeLeasesCalls.Load(),
				c.acquireLeaseCalls.Load(),
				c.ruleByIDCalls.Load(),
				c.releaseLeaseCalls.Load(),
				c.ruleStatesCalls.Load(),
				c.commitEvaluationCalls.Load(),
			)
		}
	}

	// N = 200 with D = 5 due (non-firing): 4 O(1) calls + 4*D per-due-rule calls
	// (AcquireAlertRuleLease + AlertRuleByID + AlertRuleStates + CommitNativeAlertEvaluation).
	const due = 5
	cDue := run(t, 200, due)
	if cDue.heartbeatCalls.Load() != 1 ||
		cDue.activeMembersCalls.Load() != 1 ||
		cDue.evalRulesCalls.Load() != 1 ||
		cDue.activeLeasesCalls.Load() != 1 ||
		cDue.acquireLeaseCalls.Load() != due ||
		cDue.ruleByIDCalls.Load() != due ||
		cDue.ruleStatesCalls.Load() != due ||
		cDue.commitEvaluationCalls.Load() != due ||
		cDue.releaseLeaseCalls.Load() != 0 ||
		cDue.total() != 4+4*due {
		t.Fatalf(
			"N=200 D=%d unexpected store calls: total=%d (want %d) activeLeases=%d acquire=%d reload=%d states=%d commit=%d",
			due,
			cDue.total(),
			4+4*due,
			cDue.activeLeasesCalls.Load(),
			cDue.acquireLeaseCalls.Load(),
			cDue.ruleByIDCalls.Load(),
			cDue.ruleStatesCalls.Load(),
			cDue.commitEvaluationCalls.Load(),
		)
	}
}

// TestNativeEvaluatorNonDueDetectsLeaseTakeoverExpiryAndInactiveMember guards
// Invariant 1: a member whose lease was taken over, expired, or whose
// membership became inactive must never publish results and must notice
// (log + drop local state + increment LeaseLossesTotal) on the very next tick.
func TestNativeEvaluatorNonDueDetectsLeaseTakeoverExpiryAndInactiveMember(t *testing.T) {
	t.Run("lease taken over mid-idle is noticed on next non-due tick", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		baseTime := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
		var dbNow atomic.Int64
		dbNow.Store(baseTime.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
		defer store.SetDatabaseClockForTest(nil)

		proj, err := store.CreateProject(ctx, "Takeover", "takeover")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "IdleRule",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "10m",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		var evalNow atomic.Int64
		evalNow.Store(baseTime.UnixNano())
		query := &countingRuleQuery{samples: []RuleSample{{
			Fingerprint: "fp-takeover",
			Labels:      map[string]string{"project_id": proj.Slug, "alertname": "IdleRule"},
			Value:       1,
		}}}
		evalA := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "member-a",
			TickInterval: 5 * time.Second,
			LeaseTTL:     20 * time.Second,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, evalNow.Load()).UTC() },
		})

		// Tick 1: member-a acquires epoch 1 and evaluates once.
		evalA.evaluateCycle(ctx)
		if query.calls.Load() != 1 || evalA.Snapshot().OwnedLeases != 1 {
			t.Fatalf("tick 1: calls=%d snap=%+v", query.calls.Load(), evalA.Snapshot())
		}

		// Simulate member-a's lease expiring in DB and member-b taking over epoch 2 while rule is idle.
		dbNow.Store(baseTime.Add(25 * time.Second).UnixNano())
		if _, err := store.HeartbeatAlertEngine(ctx, "member-a", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "member-b", time.Minute); err != nil {
			t.Fatal(err)
		}
		leaseB, err := store.AcquireAlertRuleLease(ctx, rule.ID, "member-b", time.Minute)
		if err != nil || leaseB.Epoch != 2 {
			t.Fatalf("member-b takeover lease=%+v err=%v", leaseB, err)
		}

		logs := captureWarnLogs(t)
		// Even with a stale member list where member-a still thinks it owns the rule AND the rule is not due
		// (+5s < 10m), member-a must notice the takeover on this tick, log slog.Warn, drop local state, and not evaluate.
		rules, err := store.AlertEvaluationRules(ctx)
		if err != nil {
			t.Fatal(err)
		}
		query.calls.Store(0)
		evalNow.Store(baseTime.Add(5 * time.Second).UnixNano())
		evalA.evaluateRules(ctx, rules, []ownership.MemberID{"member-a"}, evalA.now().UTC())

		if query.calls.Load() != 0 {
			t.Fatalf("loser evaluated rule after takeover: calls=%d", query.calls.Load())
		}
		snap := evalA.Snapshot()
		if snap.OwnedLeases != 0 || snap.LeaseLossesTotal != 1 {
			t.Fatalf("loser must drop local lease and record loss: snap=%+v", snap)
		}
		out := logs.String()
		if !strings.Contains(out, "level=WARN") ||
			!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
			!strings.Contains(out, "member_id=member-a") ||
			!strings.Contains(out, "lease_epoch=1") {
			t.Fatalf("expected WARN log with rule/member/epoch, got:\n%s", out)
		}
	})

	t.Run("lease expired mid-idle is noticed logged and dropped on next non-due tick", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		baseTime := time.Date(2026, 12, 20, 11, 10, 0, 0, time.UTC)
		var dbNow atomic.Int64
		dbNow.Store(baseTime.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
		defer store.SetDatabaseClockForTest(nil)

		proj, err := store.CreateProject(ctx, "ExpireIdle", "expire-idle")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "ExpireRule",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "10m",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		var evalNow atomic.Int64
		evalNow.Store(baseTime.UnixNano())
		query := &countingRuleQuery{}
		evalA := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "member-a",
			TickInterval: 5 * time.Second,
			LeaseTTL:     20 * time.Second,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, evalNow.Load()).UTC() },
		})

		evalA.evaluateCycle(ctx)
		if evalA.Snapshot().OwnedLeases != 1 {
			t.Fatalf("expected 1 owned lease, got %+v", evalA.Snapshot())
		}

		// Expire lease in DB while rule is still non-due (+5s < 10m).
		dbNow.Store(baseTime.Add(25 * time.Second).UnixNano())
		evalNow.Store(baseTime.Add(5 * time.Second).UnixNano())
		logs := captureWarnLogs(t)

		evalA.evaluateCycle(ctx)

		snap := evalA.Snapshot()
		if snap.LeaseLossesTotal != 1 || snap.OwnedLeases != 1 {
			t.Fatalf("expected 1 lease loss and re-acquired lease: snap=%+v", snap)
		}
		evalA.mu.Lock()
		newEpoch := evalA.leases[rule.ID].Epoch
		evalA.mu.Unlock()
		if newEpoch != 2 {
			t.Fatalf("re-acquired epoch=%d want 2", newEpoch)
		}
		out := logs.String()
		if !strings.Contains(out, "level=WARN") ||
			!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
			!strings.Contains(out, "member_id=member-a") ||
			!strings.Contains(out, "lease_epoch=1") {
			t.Fatalf("expected WARN log for expired lease epoch=1, got:\n%s", out)
		}
	})

	t.Run("inactive member drops all idle local leases in O(1) store calls and logs each", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "Inactive", "inactive")
		if err != nil {
			t.Fatal(err)
		}
		var ruleIDs []int
		for i := range 5 {
			r, createErr := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               fmt.Sprintf("InactiveRule-%d", i),
				Signal:             "metrics",
				Expression:         "vector(0)",
				For:                "0s",
				EvaluationInterval: "10m",
				Severity:           "warning",
			})
			if createErr != nil {
				t.Fatal(createErr)
			}
			ruleIDs = append(ruleIDs, r.ID)
		}
		// Extra rule that will be disabled (absent from candidates) before
		// member-a becomes inactive, exercising releaseUnowned in the
		// ErrInactiveAlertEngineMember branch.
		unownedRule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "InactiveUnownedRule",
			Signal:             "metrics",
			Expression:         "vector(0)",
			For:                "0s",
			EvaluationInterval: "10m",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		var cur atomic.Int64
		t0 := time.Date(2026, 12, 20, 11, 20, 0, 0, time.UTC)
		cur.Store(t0.UnixNano())
		query := &countingRuleQuery{}
		evalA := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "member-a",
			TickInterval: 5 * time.Second,
			LeaseTTL:     time.Minute,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, cur.Load()).UTC() },
		})
		counter := &countingEvaluatorStore{base: store}
		evalA.store = counter

		evalA.evaluateCycle(ctx)
		if evalA.Snapshot().OwnedLeases != 6 {
			t.Fatalf("expected 6 owned leases, got %+v", evalA.Snapshot())
		}

		// Disable unownedRule so it is omitted from candidates on the next tick,
		// then delete member-a from alert_engine_members so membership is inactive.
		disabled := false
		if _, err := store.UpdateAlertRule(ctx, proj.Slug, unownedRule.ID, meta.AlertRuleUpdate{
			Enabled: &disabled,
		}); err != nil {
			t.Fatal(err)
		}
		if deleted, err := store.DeleteAlertEngineMember(ctx, "member-a"); err != nil || !deleted {
			t.Fatalf("delete member-a=%v err=%v", deleted, err)
		}
		rules, err := store.AlertEvaluationRules(ctx)
		if err != nil {
			t.Fatal(err)
		}
		query.calls.Store(0)
		counter.reset()
		logs := captureWarnLogs(t)
		cur.Store(t0.Add(5 * time.Second).UnixNano())
		evalA.evaluateRules(ctx, rules, []ownership.MemberID{"member-a"}, evalA.now().UTC())

		if query.calls.Load() != 0 {
			t.Fatalf("inactive member evaluated rules: calls=%d", query.calls.Load())
		}
		if counter.activeLeasesCalls.Load() != 1 || counter.acquireLeaseCalls.Load() != 0 {
			t.Fatalf("expected O(1) active lease check on inactive member: activeLeases=%d acquire=%d",
				counter.activeLeasesCalls.Load(), counter.acquireLeaseCalls.Load())
		}
		if counter.releaseLeaseCalls.Load() != 1 {
			t.Fatalf("inactive member must release non-candidate local lease via releaseUnowned: release=%d want 1",
				counter.releaseLeaseCalls.Load())
		}
		snap := evalA.Snapshot()
		// 5 candidate losses + 1 rejected release for unownedRule (its epoch was bumped by UpdateAlertRule).
		if snap.OwnedLeases != 0 || snap.LeaseLossesTotal != 6 {
			t.Fatalf("inactive member must drop all 6 local leases: snap=%+v", snap)
		}
		evalA.mu.Lock()
		remainingLastDue := len(evalA.lastDue)
		remainingWakeAt := len(evalA.wakeAt)
		evalA.mu.Unlock()
		if remainingLastDue != 0 || remainingWakeAt != 0 {
			t.Fatalf("inactive member retained schedule state: lastDue=%d wakeAt=%d want 0/0",
				remainingLastDue, remainingWakeAt)
		}
		if _, exists := snap.RuleStatuses[unownedRule.ID]; exists {
			t.Fatalf("inactive member must clear ruleStatuses for unowned rule %d", unownedRule.ID)
		}
		out := logs.String()
		for _, id := range ruleIDs {
			if !strings.Contains(out, fmt.Sprintf("rule_id=%d", id)) {
				t.Fatalf("missing WARN log for rule_id=%d:\n%s", id, out)
			}
		}
	})
}

// TestNativeEvaluatorNonDueHonoursRuleMutations guards Invariant 2: rule edits
// committed while idle are picked up on the next evaluation, and stale
// snapshots racing with expr update / disable / pause / delete / signal move /
// interval lengthen never evaluate a stale definition or keep an invalid lease.
func TestNativeEvaluatorNonDueHonoursRuleMutations(t *testing.T) {
	t.Run("non-reset metadata update while idle is applied when rule becomes due", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "MetaEdit", "meta-edit")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "OldName",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "30s",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			seenNames []string
			seenSevs  []string
			curTime   atomic.Int64
			t0        = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		)
		curTime.Store(t0.UnixNano())
		query := ruleQueryFunc(func(
			_ context.Context,
			r *meta.AlertRuleView,
			_ *meta.ProjectInfo,
			_ time.Time,
		) ([]RuleSample, error) {
			mu.Lock()
			seenNames = append(seenNames, r.Name)
			seenSevs = append(seenSevs, r.Severity)
			mu.Unlock()
			return nil, nil
		})
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "meta-edit-member",
			TickInterval: 5 * time.Second,
			LeaseTTL:     5 * time.Minute,
			MemberTTL:    5 * time.Minute,
			Now:          func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
		})
		counter := &countingEvaluatorStore{base: store}
		eval.store = counter

		// T0: initial eval sees OldName / warning.
		eval.evaluateCycle(ctx)

		// T0+5s: update Name & Severity (does not reset state / bump epoch).
		newName := "NewName"
		newSev := "critical"
		if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
			Name:     &newName,
			Severity: &newSev,
		}); err != nil {
			t.Fatal(err)
		}

		// T0+10s: non-due tick skips per-rule acquire/reload.
		counter.reset()
		curTime.Store(t0.Add(10 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)
		if counter.acquireLeaseCalls.Load() != 0 || counter.ruleByIDCalls.Load() != 0 {
			t.Fatalf("non-due tick unexpectedly acquired/reloaded: acquire=%d reload=%d",
				counter.acquireLeaseCalls.Load(), counter.ruleByIDCalls.Load())
		}

		// T0+30s: due tick acquires & reloads and sees NewName / critical.
		curTime.Store(t0.Add(30 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(seenNames, []string{"OldName", "NewName"}) ||
			!slices.Equal(seenSevs, []string{"warning", "critical"}) {
			t.Fatalf("seen names=%v sevs=%v want [OldName NewName] / [warning critical]", seenNames, seenSevs)
		}
	})

	t.Run(
		"stale snapshot while holding idle lease catches expr update disable pause delete and signal move",
		func(t *testing.T) {
			for _, action := range []string{"expr", "disable", "pause", "delete", "signal_move"} {
				t.Run(action, func(t *testing.T) {
					ctx := context.Background()
					store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
					if err != nil {
						t.Fatal(err)
					}
					defer store.Close()

					proj, err := store.CreateProject(ctx, "StaleIdle", "stale-idle")
					if err != nil {
						t.Fatal(err)
					}
					rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
						ProjectSlug:        proj.Slug,
						Name:               "IdleMutate",
						Signal:             "metrics",
						Expression:         "up == 0",
						For:                "0s",
						EvaluationInterval: "10m",
						Severity:           "warning",
					})
					if err != nil {
						t.Fatal(err)
					}

					memberA := ownership.MemberID("idle-member-a")
					memberB := ownership.MemberID("idle-member-b")
					members := []ownership.MemberID{memberA}
					if action == "signal_move" {
						// Pick two members so metrics -> memberA and logs -> memberB.
						found := false
						for i := range 128 {
							a := ownership.MemberID(fmt.Sprintf("sig-a-%d", i))
							b := ownership.MemberID(fmt.Sprintf("sig-b-%d", i))
							o1, err1 := ownership.Owner(
								ownership.RuleKey{ProjectID: proj.ID, Signal: "metrics", RuleID: rule.ID},
								[]ownership.MemberID{a, b},
							)
							o2, err2 := ownership.Owner(
								ownership.RuleKey{ProjectID: proj.ID, Signal: "logs", RuleID: rule.ID},
								[]ownership.MemberID{a, b},
							)
							if err1 == nil && err2 == nil && o1 != o2 {
								memberA, memberB = o1, o2
								members = []ownership.MemberID{memberA, memberB}
								found = true
								break
							}
						}
						if !found {
							t.Fatal("failed to find distinct owners for metrics vs logs")
						}
						if _, err := store.HeartbeatAlertEngine(ctx, string(memberB), time.Minute); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := store.HeartbeatAlertEngine(ctx, string(memberA), time.Minute); err != nil {
						t.Fatal(err)
					}

					t0 := time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC)
					var curTime atomic.Int64
					curTime.Store(t0.UnixNano())
					query := &recordingExprRuleQuery{firingExpr: "up == 0"}
					evalA := NewRuleEvaluator(RuleEvaluatorConfig{
						Store:        store,
						Query:        query,
						MemberID:     string(memberA),
						TickInterval: 5 * time.Second,
						LeaseTTL:     time.Minute,
						MemberTTL:    time.Minute,
						Now:          func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
					})

					// Tick 1: memberA acquires epoch 1 and evaluates "up == 0".
					evalA.evaluateCycle(ctx)
					if !slices.Equal(query.Expressions(), []string{"up == 0"}) || evalA.Snapshot().OwnedLeases != 1 {
						t.Fatalf("tick 1 exprs=%v snap=%+v", query.Expressions(), evalA.Snapshot())
					}

					// Capture stale snapshot BEFORE committing mutation.
					staleRules, err := store.AlertEvaluationRules(ctx)
					if err != nil || len(staleRules) != 1 {
						t.Fatalf("staleRules=%#v err=%v", staleRules, err)
					}
					query.Reset()

					switch action {
					case "expr":
						newExpr := "vector(0) > 0"
						if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
							Expression: &newExpr,
						}); err != nil {
							t.Fatal(err)
						}
					case "disable":
						disabled := false
						if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
							Enabled: &disabled,
						}); err != nil {
							t.Fatal(err)
						}
					case "pause":
						if err := store.PauseAlertRuleEvaluation(ctx, rule.ID); err != nil {
							t.Fatal(err)
						}
					case "delete":
						if err := store.DeleteAlertRule(ctx, proj.Slug, rule.ID); err != nil {
							t.Fatal(err)
						}
					case "signal_move":
						logsSignal := "logs"
						if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
							Signal: &logsSignal,
						}); err != nil {
							t.Fatal(err)
						}
					}

					// Non-due tick (+5s < 10m) with stale snapshot: ActiveAlertRuleLeases must notice
					// the revoked lease, reload fresh rule, and act accurately on this tick.
					logs := captureWarnLogs(t)
					curTime.Store(t0.Add(5 * time.Second).UnixNano())
					evalA.evaluateRules(ctx, staleRules, members, evalA.now().UTC())

					switch action {
					case "expr":
						// Matches main: re-acquiring on an epoch jump keeps lastDue and
						// wakeAt (t0+30s default group_wait wake from the firing tick 1),
						// so the rule does not evaluate early at +5s or +20s, then runs
						// the NEW expression (never the old one) at its next scheduled
						// time (+30s).
						if got := query.Expressions(); len(got) != 0 {
							t.Fatalf("expr action evaluated early at +5s: queried %v want none", got)
						}
						snap := evalA.Snapshot()
						if snap.OwnedLeases != 1 || snap.LeaseLossesTotal != 1 {
							t.Fatalf("expr action should retain re-acquired lease with 1 loss: %+v", snap)
						}
						evalA.mu.Lock()
						reacquiredEpoch := evalA.leases[rule.ID].Epoch
						evalA.mu.Unlock()
						if reacquiredEpoch != 3 {
							t.Fatalf("expr action re-acquired epoch=%d want 3", reacquiredEpoch)
						}
						out := logs.String()
						if !strings.Contains(out, "level=WARN") ||
							!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
							!strings.Contains(out, fmt.Sprintf("member_id=%s", memberA)) ||
							!strings.Contains(out, "lease_epoch=1") ||
							!strings.Contains(out, "new_lease_epoch=3") {
							t.Fatalf("expr action missing WARN log with rule, member, and epochs 1->3:\n%s", out)
						}
						// Still before scheduled wakeAt (+20s < 30s): must not evaluate early.
						curTime.Store(t0.Add(20 * time.Second).UnixNano())
						evalA.evaluateRules(ctx, staleRules, members, evalA.now().UTC())
						if got := query.Expressions(); len(got) != 0 {
							t.Fatalf("expr action evaluated early at +20s: queried %v want none", got)
						}
						// At scheduled wakeAt (+30s): evaluates the NEW expression, never the old one.
						curTime.Store(t0.Add(30 * time.Second).UnixNano())
						evalA.evaluateRules(ctx, staleRules, members, evalA.now().UTC())
						if got := query.Expressions(); !slices.Equal(got, []string{"vector(0) > 0"}) {
							t.Fatalf("expr action at +30s queried %v want [vector(0) > 0]", got)
						}
						if evalA.Snapshot().OwnedLeases != 1 {
							t.Fatalf("expr action should retain lease after scheduled eval: %+v", evalA.Snapshot())
						}
					case "disable", "pause", "delete":
						if got := query.Expressions(); len(got) != 0 {
							t.Fatalf("%s action queried stale rule: %v", action, got)
						}
						if evalA.Snapshot().OwnedLeases != 0 {
							t.Fatalf("%s action retained local lease: %+v", action, evalA.Snapshot())
						}
					case "signal_move":
						if got := query.Expressions(); len(got) != 0 {
							t.Fatalf("signal_move queried stale rule: %v", got)
						}
						if evalA.Snapshot().OwnedLeases != 0 {
							t.Fatalf("signal_move retained local lease: %+v", evalA.Snapshot())
						}
						if _, err := store.AcquireAlertRuleLease(
							ctx,
							rule.ID,
							string(memberB),
							time.Minute,
						); err != nil {
							t.Fatalf("new owner failed to acquire released lease: %v", err)
						}
					}
				})
			}
		},
	)

	t.Run("interval lengthened between snapshot and lease acquire defers evaluation", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "LengthenRace", "lengthen-race")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "LengthenRule",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "10s",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
		var curTime atomic.Int64
		curTime.Store(t0.UnixNano())
		query := &countingRuleQuery{}
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "lengthen-member",
			TickInterval: 5 * time.Second,
			LeaseTTL:     time.Minute,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
		})

		eval.evaluateCycle(ctx)
		if query.calls.Load() != 1 {
			t.Fatalf("T0 calls=%d want 1", query.calls.Load())
		}

		// Capture stale snapshot saying 10s, then lengthen to 1h in DB.
		staleRules, err := store.AlertEvaluationRules(ctx)
		if err != nil {
			t.Fatal(err)
		}
		oneHour := "1h"
		if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
			EvaluationInterval: &oneHour,
		}); err != nil {
			t.Fatal(err)
		}

		// At +10s, stale snapshot says due -> acquires + reloads fresh (1h) -> must NOT evaluate!
		curTime.Store(t0.Add(10 * time.Second).UnixNano())
		eval.evaluateRules(ctx, staleRules, []ownership.MemberID{"lengthen-member"}, eval.now().UTC())
		if query.calls.Load() != 1 {
			t.Fatalf("lengthened rule evaluated prematurely: calls=%d want 1", query.calls.Load())
		}
	})
}

// TestNativeEvaluatorNonDuePicksUpNewEnabledAndHandedOverRulesImmediately guards
// Invariant 3 (newly created, re-enabled, and handed-over rules picked up on
// the very next tick without touching existing idle rules) and Invariant 5
// (disabled or unowned idle rules released on the very same tick).
func TestNativeEvaluatorNonDuePicksUpNewEnabledAndHandedOverRulesImmediately(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	proj, err := store.CreateProject(ctx, "Lifecycle", "lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	idleRule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "AlwaysIdle",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "10m",
		Severity:           "warning",
	})
	if err != nil {
		t.Fatal(err)
	}
	disabled := false
	disabledRule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "StartsDisabled",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "10m",
		Severity:           "warning",
		Enabled:            &disabled,
	})
	if err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	var curTime atomic.Int64
	curTime.Store(t0.UnixNano())
	perRule := &countingPerRuleQuery{}
	evalA := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:        store,
		Query:        perRule,
		MemberID:     "life-a",
		TickInterval: 5 * time.Second,
		LeaseTTL:     time.Minute,
		MemberTTL:    time.Minute,
		Now:          func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
	})
	counter := &countingEvaluatorStore{base: store}
	evalA.store = counter

	// Tick 1: evaluates idleRule only.
	evalA.evaluateCycle(ctx)
	if perRule.count(idleRule.ID) != 1 || perRule.count(disabledRule.ID) != 0 {
		t.Fatalf("tick 1 counts idle=%d disabled=%d", perRule.count(idleRule.ID), perRule.count(disabledRule.ID))
	}

	// Create a new rule AND enable disabledRule while idleRule is non-due.
	newRule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "BrandNew",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "10m",
		Severity:           "warning",
	})
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := store.UpdateAlertRule(ctx, proj.Slug, disabledRule.ID, meta.AlertRuleUpdate{
		Enabled: &enabled,
	}); err != nil {
		t.Fatal(err)
	}

	// Tick 2 (+5s): brand new and newly enabled rules are picked up immediately;
	// idleRule is verified via ActiveAlertRuleLeases (0 acquire/reload for idleRule).
	counter.reset()
	curTime.Store(t0.Add(5 * time.Second).UnixNano())
	evalA.evaluateCycle(ctx)
	if perRule.count(idleRule.ID) != 1 || perRule.count(newRule.ID) != 1 || perRule.count(disabledRule.ID) != 1 {
		t.Fatalf("tick 2 counts idle=%d new=%d reenabled=%d want 1/1/1",
			perRule.count(idleRule.ID), perRule.count(newRule.ID), perRule.count(disabledRule.ID))
	}
	if counter.acquireLeaseCalls.Load() != 2 || counter.ruleByIDCalls.Load() != 2 {
		t.Fatalf("expected acquire=2 reload=2 (only new + re-enabled, not idleRule), got acquire=%d reload=%d",
			counter.acquireLeaseCalls.Load(), counter.ruleByIDCalls.Load())
	}

	// Invariant 5: disable newRule and join member-b so ownership of at least one idle rule shifts to member-b.
	if _, err := store.UpdateAlertRule(ctx, proj.Slug, newRule.ID, meta.AlertRuleUpdate{
		Enabled: &disabled,
	}); err != nil {
		t.Fatal(err)
	}
	var peerID string
	var movedRuleID int
	for i := range 128 {
		candidate := fmt.Sprintf("life-peer-%d", i)
		for _, rid := range []int{idleRule.ID, disabledRule.ID} {
			owner, oErr := ownership.Owner(
				ownership.RuleKey{ProjectID: proj.ID, Signal: "metrics", RuleID: rid},
				[]ownership.MemberID{"life-a", ownership.MemberID(candidate)},
			)
			if oErr == nil && string(owner) == candidate {
				peerID = candidate
				movedRuleID = rid
				break
			}
		}
		if peerID != "" {
			break
		}
	}
	if peerID == "" {
		t.Fatal("failed to find peer member that takes ownership of an idle rule")
	}
	if _, err := store.HeartbeatAlertEngine(ctx, peerID, time.Minute); err != nil {
		t.Fatal(err)
	}

	// Tick 3 (+10s): evalA releases both disabled newRule and movedRuleID on this exact tick.
	curTime.Store(t0.Add(10 * time.Second).UnixNano())
	evalA.evaluateCycle(ctx)
	if evalA.Snapshot().OwnedLeases != 1 {
		t.Fatalf("expected 1 owned lease remaining on evalA, got %+v", evalA.Snapshot())
	}
	// Peer must immediately acquire movedRuleID without waiting for LeaseTTL, and evaluate it on its first tick.
	peerQuery := &countingPerRuleQuery{}
	evalPeer := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:        store,
		Query:        peerQuery,
		MemberID:     peerID,
		TickInterval: 5 * time.Second,
		LeaseTTL:     time.Minute,
		MemberTTL:    time.Minute,
		Now:          func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
	})
	evalPeer.evaluateCycle(ctx)
	if peerQuery.count(movedRuleID) != 1 {
		t.Fatalf("peer failed to pick up handed-over rule %d on first tick: count=%d",
			movedRuleID, peerQuery.count(movedRuleID))
	}
}

// TestNativeEvaluatorIdleLeasesStayAliveViaBatchRenewal guards Invariant 4 and
// Invariant 6: leases of owned-but-not-due rules stay alive across multiple
// LeaseTTL intervals via renewLeases without re-evaluating or losing epochs.
func TestNativeEvaluatorIdleLeasesStayAliveViaBatchRenewal(t *testing.T) {
	synctest.Test(t, testIdleLeaseRenewal)
}

func testIdleLeaseRenewal(t *testing.T) {
	ctx := t.Context()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetDatabaseClockForTest(time.Now)

	proj, err := store.CreateProject(ctx, "IdleRenew", "idle-renew")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "LongIdleRule",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "10m",
		Severity:           "warning",
	})
	if err != nil {
		t.Fatal(err)
	}

	query := &countingRuleQuery{}
	eval := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:             store,
		Query:             query,
		MemberID:          "idle-renew-member",
		TickInterval:      7500 * time.Millisecond,
		MetricsInterval:   10 * time.Minute,
		HeartbeatInterval: time.Second,
		MemberTTL:         20 * time.Second,
		LeaseTTL:          3 * time.Second,
	})
	counted := &countingEvaluatorStore{base: store}
	eval.store = counted
	eval.Start()
	defer eval.Close()

	// Cross two lease lifetimes before the next evaluation can reacquire the lease.
	time.Sleep(7 * time.Second)
	synctest.Wait()
	active, dbNow, err := store.ActiveAlertRuleLeases(ctx, eval.memberID)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].RuleID != rule.ID || active[0].Epoch != 1 ||
		!dbNow.Equal(time.Now()) || !active[0].ExpiresAt.After(dbNow) {
		t.Fatalf("expected original lease to remain active at %v, got %+v", dbNow, active)
	}

	// Let the next idle evaluation verify ownership without refreshing the lease.
	time.Sleep(500 * time.Millisecond)
	synctest.Wait()
	if got := counted.renewLeasesCalls.Load(); got < 2 {
		t.Fatalf("batch renewals=%d want at least 2", got)
	}
	if counted.activeLeasesCalls.Load() == 0 || counted.acquireLeaseCalls.Load() != 1 {
		t.Fatalf(
			"idle lease checks=%d acquisitions=%d",
			counted.activeLeasesCalls.Load(),
			counted.acquireLeaseCalls.Load(),
		)
	}

	snap := eval.Snapshot()
	if got := query.calls.Load(); got != 1 {
		t.Fatalf("idle rule re-evaluated: calls=%d want 1", got)
	}
	if snap.OwnedLeases != 1 || snap.LeaseRenewalsTotal < 2 || snap.LeaseLossesTotal != 0 ||
		snap.LeaseRenewalFailuresTotal != 0 {
		t.Fatalf("unexpected snapshot after idle renewal window: %+v", snap)
	}
	eval.mu.Lock()
	epoch := eval.leases[rule.ID].Epoch
	eval.mu.Unlock()
	if epoch != 1 {
		t.Fatalf("idle lease epoch changed without loss: epoch=%d want 1", epoch)
	}
}

// TestNativeEvaluatorConcurrentOwnershipFlipTakeoverAndMutations exercises two
// evaluators sharing one store under -race while ownership flips, a lease is
// taken over mid-idle, and rules are updated/disabled/deleted between and
// during ticks.
func TestNativeEvaluatorConcurrentOwnershipFlipTakeoverAndMutations(t *testing.T) {
	t.Run("two evaluators never double-evaluate a due rule within one interval", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "RaceDouble", "race-double")
		if err != nil {
			t.Fatal(err)
		}
		var ruleIDs []int
		for i := range 12 {
			r, createErr := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               fmt.Sprintf("RaceRule-%02d", i),
				Signal:             "metrics",
				Expression:         "up == 0",
				For:                "0s",
				EvaluationInterval: "30s",
				Severity:           "warning",
			})
			if createErr != nil {
				t.Fatal(createErr)
			}
			ruleIDs = append(ruleIDs, r.ID)
		}
		for _, m := range []string{"race-a", "race-b"} {
			if _, err := store.HeartbeatAlertEngine(ctx, m, time.Minute); err != nil {
				t.Fatal(err)
			}
		}

		t0 := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
		var curTime atomic.Int64
		curTime.Store(t0.UnixNano())
		perRule := &countingPerRuleQuery{}

		evalA := NewRuleEvaluator(RuleEvaluatorConfig{
			Store: store, Query: perRule, MemberID: "race-a",
			TickInterval: 5 * time.Second, LeaseTTL: time.Minute, MemberTTL: time.Minute,
			MaxConcurrency: 4,
			Now:            func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
		})
		evalB := NewRuleEvaluator(RuleEvaluatorConfig{
			Store: store, Query: perRule, MemberID: "race-b",
			TickInterval: 5 * time.Second, LeaseTTL: time.Minute, MemberTTL: time.Minute,
			MaxConcurrency: 4,
			Now:            func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
		})

		// Run 6 ticks spanning one 30s interval (0s, 5s, 10s, 15s, 20s, 25s) concurrently across both evaluators
		// alongside concurrent renewLeases calls.
		for tick := range 6 {
			curTime.Store(t0.Add(time.Duration(tick) * 5 * time.Second).UnixNano())
			var wg sync.WaitGroup
			wg.Add(4)
			go func() { defer wg.Done(); evalA.evaluateCycle(ctx) }()
			go func() { defer wg.Done(); evalB.evaluateCycle(ctx) }()
			go func() { defer wg.Done(); evalA.renewLeases(ctx) }()
			go func() { defer wg.Done(); evalB.renewLeases(ctx) }()
			wg.Wait()
		}

		// Every rule must have been evaluated exactly once during the 30s interval.
		for _, id := range ruleIDs {
			if got := perRule.count(id); got != 1 {
				t.Fatalf("rule %d evaluated %d times in one 30s interval, want 1", id, got)
			}
		}
		// Advance to +30s: next interval triggers exactly 1 more evaluation per rule.
		curTime.Store(t0.Add(30 * time.Second).UnixNano())
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); evalA.evaluateCycle(ctx) }()
		go func() { defer wg.Done(); evalB.evaluateCycle(ctx) }()
		wg.Wait()
		for _, id := range ruleIDs {
			if got := perRule.count(id); got != 2 {
				t.Fatalf("rule %d evaluated %d times across two 30s intervals, want 2", id, got)
			}
		}
	})

	t.Run("mid-tick update and takeover fence out stale commit with WARN log", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "RaceFence", "race-fence")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "FenceRule",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "10m",
			Severity:           "critical",
		})
		if err != nil {
			t.Fatal(err)
		}

		inQuery := make(chan struct{})
		releaseQuery := make(chan struct{})
		var enteredOnce sync.Once
		queryA := ruleQueryFunc(func(
			_ context.Context,
			r *meta.AlertRuleView,
			p *meta.ProjectInfo,
			_ time.Time,
		) ([]RuleSample, error) {
			enteredOnce.Do(func() { close(inQuery) })
			<-releaseQuery
			return []RuleSample{{
				Fingerprint: "stale-commit-fp",
				Labels:      map[string]string{"project_id": p.Slug, "alertname": r.Name},
				Value:       1,
			}}, nil
		})
		evalA := NewRuleEvaluator(RuleEvaluatorConfig{
			Store: store, Query: queryA, MemberID: "fence-a",
			TickInterval: 5 * time.Second, LeaseTTL: time.Minute, MemberTTL: time.Minute,
		})

		logs := captureWarnLogs(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			evalA.evaluateCycle(ctx)
		}()

		<-inQuery
		// While evalA's query is in flight, update expression (advances epoch & clears owner_id)
		// and have fence-b acquire the new lease.
		newExpr := "vector(0) > 0"
		if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
			Expression: &newExpr,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "fence-b", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AcquireAlertRuleLease(ctx, rule.ID, "fence-b", time.Minute); err != nil {
			t.Fatal(err)
		}
		close(releaseQuery)
		<-done

		// Stale commit must be rejected by DB fence, no state persisted, local state dropped, and WARN logged.
		states, err := store.AlertRuleStates(ctx, rule.ID)
		if err != nil || len(states) != 0 {
			t.Fatalf("stale evaluation committed states=%#v err=%v", states, err)
		}
		snap := evalA.Snapshot()
		if snap.OwnedLeases != 0 || snap.LeaseLossesTotal != 1 {
			t.Fatalf("fenced evaluator state=%+v want OwnedLeases=0 LeaseLossesTotal=1", snap)
		}
		out := logs.String()
		if !strings.Contains(out, "level=WARN") ||
			!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
			!strings.Contains(out, "member_id=fence-a") ||
			!strings.Contains(out, "lease_epoch=1") {
			t.Fatalf("missing WARN fence log:\n%s", out)
		}
	})

	t.Run("concurrent ownership flips and rule updates disable delete under race", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		proj, err := store.CreateProject(ctx, "RaceChurn", "race-churn")
		if err != nil {
			t.Fatal(err)
		}
		var ruleIDs []int
		for i := range 6 {
			r, createErr := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               fmt.Sprintf("ChurnRule-%d", i),
				Signal:             "metrics",
				Expression:         "up == 0",
				For:                "0s",
				EvaluationInterval: "10m",
				Severity:           "warning",
			})
			if createErr != nil {
				t.Fatal(createErr)
			}
			ruleIDs = append(ruleIDs, r.ID)
		}

		t0 := time.Date(2026, 12, 20, 15, 30, 0, 0, time.UTC)
		var curTime atomic.Int64
		curTime.Store(t0.UnixNano())
		query := &recordingExprRuleQuery{firingExpr: "up == 0"}
		evalA := NewRuleEvaluator(RuleEvaluatorConfig{
			Store: store, Query: query, MemberID: "churn-a",
			TickInterval: 5 * time.Second, LeaseTTL: time.Minute, MemberTTL: time.Minute,
			Now: func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
		})
		evalB := NewRuleEvaluator(RuleEvaluatorConfig{
			Store: store, Query: query, MemberID: "churn-b",
			TickInterval: 5 * time.Second, LeaseTTL: time.Minute, MemberTTL: time.Minute,
			Now: func() time.Time { return time.Unix(0, curTime.Load()).UTC() },
		})

		// Initial tick on both evaluators.
		evalA.evaluateCycle(ctx)
		evalB.evaluateCycle(ctx)

		// Concurrently run ticks, lease renewals, membership churn, and rule mutations (update, disable, delete).
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			for i := range 10 {
				curTime.Store(t0.Add(time.Duration(i+1) * 5 * time.Second).UnixNano())
				evalA.evaluateCycle(ctx)
				evalA.renewLeases(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				evalB.evaluateCycle(ctx)
				evalB.renewLeases(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			// Flip membership visibility of churn-b to induce ownership churn.
			for range 5 {
				_, _ = store.DeleteAlertEngineMember(ctx, "churn-b")
				time.Sleep(2 * time.Millisecond)
				_, _ = store.HeartbeatAlertEngine(ctx, "churn-b", time.Minute)
				time.Sleep(2 * time.Millisecond)
			}
		}()
		go func() {
			defer wg.Done()
			newExpr := "vector(0) > 0"
			disabled := false
			_, _ = store.UpdateAlertRule(ctx, proj.Slug, ruleIDs[0], meta.AlertRuleUpdate{Expression: &newExpr})
			_, _ = store.UpdateAlertRule(ctx, proj.Slug, ruleIDs[1], meta.AlertRuleUpdate{Enabled: &disabled})
			_ = store.DeleteAlertRule(ctx, proj.Slug, ruleIDs[2])
		}()
		wg.Wait()

		// After churn settles, deleted and disabled rules must have zero states and zero leases held by either evaluator.
		evalA.evaluateCycle(ctx)
		evalB.evaluateCycle(ctx)
		for _, id := range []int{ruleIDs[1], ruleIDs[2]} {
			evalA.mu.Lock()
			_, heldA := evalA.leases[id]
			evalA.mu.Unlock()
			evalB.mu.Lock()
			_, heldB := evalB.leases[id]
			evalB.mu.Unlock()
			if heldA || heldB {
				t.Fatalf("disabled/deleted rule %d still held locally: A=%v B=%v", id, heldA, heldB)
			}
		}
		states, err := store.AlertRuleStates(ctx, ruleIDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if len(states) != 0 {
			t.Fatalf("updated non-firing rule %d has unexpected states=%#v", ruleIDs[0], states)
		}
	})
}

type ruleQueryFunc func(context.Context, *meta.AlertRuleView, *meta.ProjectInfo, time.Time) ([]RuleSample, error)

func (f ruleQueryFunc) Evaluate(
	ctx context.Context,
	rule *meta.AlertRuleView,
	project *meta.ProjectInfo,
	at time.Time,
) ([]RuleSample, error) {
	return f(ctx, rule, project, at)
}

type faultInjectingEvaluatorStore struct {
	*countingEvaluatorStore
	failActiveLeases func() error
	failRenewLeases  func() error
}

func (f *faultInjectingEvaluatorStore) ActiveAlertRuleLeases(
	ctx context.Context,
	memberID string,
) ([]meta.AlertRuleLease, time.Time, error) {
	if f.failActiveLeases != nil {
		if err := f.failActiveLeases(); err != nil {
			f.activeLeasesCalls.Add(1)
			return nil, time.Time{}, err
		}
	}
	return f.countingEvaluatorStore.ActiveAlertRuleLeases(ctx, memberID)
}

func (f *faultInjectingEvaluatorStore) RenewAlertRuleLeases(
	ctx context.Context,
	memberID string,
	leases []meta.AlertRuleLease,
	ttl time.Duration,
) ([]meta.AlertRuleLease, []meta.AlertRuleLease, error) {
	if f.failRenewLeases != nil {
		if err := f.failRenewLeases(); err != nil {
			f.renewLeasesCalls.Add(1)
			return nil, nil, err
		}
	}
	return f.countingEvaluatorStore.RenewAlertRuleLeases(ctx, memberID, leases, ttl)
}

// TestNativeEvaluatorNonDueBatchReadErrorFallsBackToPerRuleAcquire pins Item 1:
// a transient error from ActiveAlertRuleLeases must log at Warn and fall
// through to per-rule AcquireAlertRuleLease so due rules and newly created
// rules are evaluated on the exact same schedule as without failures.
func TestNativeEvaluatorNonDueBatchReadErrorFallsBackToPerRuleAcquire(t *testing.T) {
	type mode struct {
		name      string
		failTicks func(tick int) bool
		wantWarn  bool
	}
	modes := []mode{
		{
			name:      "never",
			failTicks: func(int) bool { return false },
			wantWarn:  false,
		},
		{
			name:      "once",
			failTicks: func(tick int) bool { return tick == 4 }, // 20s tick
			wantWarn:  true,
		},
		{
			name:      "5_ticks",
			failTicks: func(tick int) bool { return tick >= 3 && tick <= 7 }, // 15s..35s
			wantWarn:  true,
		},
		{
			name:      "always",
			failTicks: func(tick int) bool { return tick >= 1 },
			wantWarn:  true,
		},
	}

	runMode := func(t *testing.T, m mode) (dueEvals int, newRuleFirstAt time.Duration, warnLog string) {
		t.Helper()
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		t0 := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
		var simNow atomic.Int64
		simNow.Store(t0.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, simNow.Load()).UTC() })
		defer store.SetDatabaseClockForTest(nil)

		proj, err := store.CreateProject(ctx, "BatchErr", "batch-err")
		if err != nil {
			t.Fatal(err)
		}
		dueRule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "Due10s",
			Signal:             "metrics",
			Expression:         "vector(0)",
			For:                "0s",
			EvaluationInterval: "10s",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			if _, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               fmt.Sprintf("Idle1h-%d", i),
				Signal:             "metrics",
				Expression:         "vector(0)",
				For:                "0s",
				EvaluationInterval: "1h",
				Severity:           "warning",
			}); err != nil {
				t.Fatal(err)
			}
		}

		var (
			mu            sync.Mutex
			evalTimes     = make(map[int][]time.Duration)
			currentTick   atomic.Int64
			injectedError = errors.New("injected active leases read error")
		)
		query := ruleQueryFunc(func(
			_ context.Context,
			r *meta.AlertRuleView,
			_ *meta.ProjectInfo,
			at time.Time,
		) ([]RuleSample, error) {
			mu.Lock()
			evalTimes[r.ID] = append(evalTimes[r.ID], at.Sub(t0))
			mu.Unlock()
			return nil, nil
		})
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "batch-err-member",
			TickInterval: 5 * time.Second,
			LeaseTTL:     20 * time.Second,
			MemberTTL:    30 * time.Second,
			Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC() },
		})
		faulty := &faultInjectingEvaluatorStore{
			countingEvaluatorStore: &countingEvaluatorStore{base: store},
			failActiveLeases: func() error {
				if m.failTicks(int(currentTick.Load())) {
					return injectedError
				}
				return nil
			},
		}
		eval.store = faulty

		logs := captureWarnLogs(t)
		var newRuleID int
		// 120s at 5s tick -> ticks 0..24 (0s, 5s, ..., 120s).
		for tick := 0; tick <= 24; tick++ {
			currentTick.Store(int64(tick))
			simNow.Store(t0.Add(time.Duration(tick) * 5 * time.Second).UnixNano())
			eval.evaluateCycle(ctx)
			eval.renewLeases(ctx)
			if tick == 4 {
				// Create a new rule during the outage (after 20s tick, before 25s tick).
				created, createErr := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
					ProjectSlug:        proj.Slug,
					Name:               "CreatedDuringOutage",
					Signal:             "metrics",
					Expression:         "vector(0)",
					For:                "0s",
					EvaluationInterval: "1h",
					Severity:           "warning",
				})
				if createErr != nil {
					t.Fatal(createErr)
				}
				newRuleID = created.ID
			}
		}

		mu.Lock()
		defer mu.Unlock()
		dueEvals = len(evalTimes[dueRule.ID])
		newRuleFirstAt = -1
		if ts := evalTimes[newRuleID]; len(ts) > 0 {
			newRuleFirstAt = ts[0]
		}
		return dueEvals, newRuleFirstAt, logs.String()
	}

	baselineEvals, baselineNewAt, _ := runMode(t, modes[0])
	if baselineEvals != 13 || baselineNewAt != 25*time.Second {
		t.Fatalf("unexpected baseline: dueEvals=%d (want 13) newRuleFirstAt=%s (want 25s)",
			baselineEvals, baselineNewAt)
	}

	for _, m := range modes[1:] {
		t.Run(m.name, func(t *testing.T) {
			gotEvals, gotNewAt, warnLog := runMode(t, m)
			if gotEvals != baselineEvals {
				t.Fatalf("mode %s: 10s rule evaluations=%d want %d (baseline)", m.name, gotEvals, baselineEvals)
			}
			if gotNewAt != baselineNewAt {
				t.Fatalf("mode %s: rule created during outage first evaluated at %s, want %s",
					m.name, gotNewAt, baselineNewAt)
			}
			if m.wantWarn {
				if !strings.Contains(warnLog, "level=WARN") ||
					!strings.Contains(warnLog, "member_id=batch-err-member") ||
					!strings.Contains(warnLog, "idle_candidates=") ||
					!strings.Contains(warnLog, "injected active leases read error") {
					t.Fatalf("mode %s: expected WARN log with member, idle_candidates, and error, got:\n%s",
						m.name, warnLog)
				}
			}
		})
	}

	t.Run("stolen_idle_lease_detected_during_outage", func(t *testing.T) {
		runStolen := func(t *testing.T, failBatch bool) (detectedTick int) {
			t.Helper()
			ctx := context.Background()
			store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			t0 := time.Date(2026, 12, 20, 16, 5, 0, 0, time.UTC)
			var hostNow atomic.Int64
			var dbNow atomic.Int64
			hostNow.Store(t0.UnixNano())
			dbNow.Store(t0.UnixNano())
			store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
			defer store.SetDatabaseClockForTest(nil)

			proj, err := store.CreateProject(ctx, "BatchErrSteal", "batch-err-steal")
			if err != nil {
				t.Fatal(err)
			}
			rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               "IdleStolen1h",
				Signal:             "metrics",
				Expression:         "vector(0)",
				For:                "0s",
				EvaluationInterval: "1h",
				Severity:           "warning",
			})
			if err != nil {
				t.Fatal(err)
			}

			query := &countingRuleQuery{}
			evalA := NewRuleEvaluator(RuleEvaluatorConfig{
				Store:        store,
				Query:        query,
				MemberID:     "batch-steal-a",
				TickInterval: 5 * time.Second,
				LeaseTTL:     20 * time.Second,
				MemberTTL:    time.Minute,
				Now:          func() time.Time { return time.Unix(0, hostNow.Load()).UTC() },
			})
			var outageActive atomic.Bool
			faulty := &faultInjectingEvaluatorStore{
				countingEvaluatorStore: &countingEvaluatorStore{base: store},
				failActiveLeases: func() error {
					if failBatch && outageActive.Load() {
						return errors.New("injected active leases read error")
					}
					return nil
				},
			}
			evalA.store = faulty

			// Tick 0: member A acquires epoch 1 and evaluates the 1h idle rule once.
			evalA.evaluateCycle(ctx)
			if query.calls.Load() != 1 || evalA.Snapshot().OwnedLeases != 1 {
				t.Fatalf("tick 0 calls=%d snap=%+v", query.calls.Load(), evalA.Snapshot())
			}

			// Steal the idle rule's lease in the DB through real store operations:
			// member A's lease expires on DB clock and member B acquires epoch 2.
			dbNow.Store(t0.Add(25 * time.Second).UnixNano())
			if _, err := store.HeartbeatAlertEngine(ctx, "batch-steal-a", time.Minute); err != nil {
				t.Fatal(err)
			}
			if _, err := store.HeartbeatAlertEngine(ctx, "batch-steal-b", time.Minute); err != nil {
				t.Fatal(err)
			}
			leaseB, err := store.AcquireAlertRuleLease(ctx, rule.ID, "batch-steal-b", time.Minute)
			if err != nil || leaseB.Epoch != 2 {
				t.Fatalf("thief acquire lease=%+v err=%v", leaseB, err)
			}

			rules, err := store.AlertEvaluationRules(ctx)
			if err != nil {
				t.Fatal(err)
			}
			query.calls.Store(0)
			logs := captureWarnLogs(t)
			outageActive.Store(true)

			// Run non-due ticks (+5s, +10s, +15s) with stale membership so A still
			// considers itself the owner and classifies the rule as idle.
			for tick := 1; tick <= 3; tick++ {
				hostNow.Store(t0.Add(time.Duration(tick) * 5 * time.Second).UnixNano())
				evalA.evaluateRules(ctx, rules, []ownership.MemberID{"batch-steal-a"}, evalA.now().UTC())
				snap := evalA.Snapshot()
				if detectedTick == 0 && snap.OwnedLeases == 0 && snap.LeaseLossesTotal > 0 {
					detectedTick = tick
					break
				}
			}

			if query.calls.Load() != 0 {
				t.Fatalf("failBatch=%v: loser evaluated stolen rule: calls=%d", failBatch, query.calls.Load())
			}
			snap := evalA.Snapshot()
			if detectedTick == 0 || snap.OwnedLeases != 0 || snap.LeaseLossesTotal != 1 {
				t.Fatalf("failBatch=%v: stolen idle lease not detected: detectedTick=%d snap=%+v",
					failBatch, detectedTick, snap)
			}
			out := logs.String()
			if !strings.Contains(out, "level=WARN") ||
				!strings.Contains(out, "skip alert rule evaluation after lease rejection") ||
				!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
				!strings.Contains(out, "member_id=batch-steal-a") ||
				!strings.Contains(out, "lease_epoch=1") {
				t.Fatalf("failBatch=%v: missing lease rejection WARN with rule/member/epoch:\n%s", failBatch, out)
			}
			return detectedTick
		}

		baselineTick := runStolen(t, false)
		outageTick := runStolen(t, true)
		if outageTick != baselineTick {
			t.Fatalf("outage detected stolen lease at tick %d, want baseline tick %d", outageTick, baselineTick)
		}
	})
}

// TestNativeEvaluatorNonDueRenewalFailureExtendsIdleLeasesWithoutEarlyEvaluation
// pins Item 2(a): when RenewAlertRuleLeases consistently fails, idle leases
// with remaining database-clock life <= TTL/2 fall through to
// AcquireAlertRuleLease so they stay alive at epoch 1 with 0 losses and 1
// evaluation over 600s, matching main, regardless of host-vs-DB clock skew.
func TestNativeEvaluatorNonDueRenewalFailureExtendsIdleLeasesWithoutEarlyEvaluation(t *testing.T) {
	cases := []struct {
		name       string
		hostOffset time.Duration
	}{
		{name: "host_synced", hostOffset: 0},
		{name: "host_15s_behind_db", hostOffset: -15 * time.Second},
		{name: "host_15s_ahead_of_db", hostOffset: 15 * time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			t0 := time.Date(2026, 12, 20, 16, 10, 0, 0, time.UTC)
			var simNow atomic.Int64
			simNow.Store(t0.UnixNano())
			store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, simNow.Load()).UTC() })
			defer store.SetDatabaseClockForTest(nil)

			proj, err := store.CreateProject(ctx, "RenewFail", "renew-fail")
			if err != nil {
				t.Fatal(err)
			}
			rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               "Idle1hRule",
				Signal:             "metrics",
				Expression:         "vector(0)",
				For:                "0s",
				EvaluationInterval: "1h",
				Severity:           "warning",
			})
			if err != nil {
				t.Fatal(err)
			}

			query := &countingRuleQuery{}
			eval := NewRuleEvaluator(RuleEvaluatorConfig{
				Store:        store,
				Query:        query,
				MemberID:     "renew-fail-member",
				TickInterval: 5 * time.Second,
				LeaseTTL:     20 * time.Second,
				MemberTTL:    30 * time.Second,
				Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC().Add(tc.hostOffset) },
			})
			faulty := &faultInjectingEvaluatorStore{
				countingEvaluatorStore: &countingEvaluatorStore{base: store},
				failRenewLeases: func() error {
					return errors.New("injected renewal tx failure")
				},
			}
			eval.store = faulty

			// Simulate 600s: tick every 5s, renewal attempt every 5s (always failing).
			for elapsed := time.Duration(0); elapsed <= 600*time.Second; elapsed += 5 * time.Second {
				simNow.Store(t0.Add(elapsed).UnixNano())
				eval.evaluateCycle(ctx)
				if elapsed == 5*time.Second && faulty.acquireLeaseCalls.Load() != 1 {
					// At +5s remaining DB-clock life is 15s (> 10s TTL/2), so the tick
					// must confirm via ActiveAlertRuleLeases without per-rule acquire
					// even when the host clock is ahead of the DB clock.
					t.Fatalf("at +5s (15s DB remaining > 10s TTL/2): acquireCalls=%d want 1",
						faulty.acquireLeaseCalls.Load())
				}
				eval.renewLeases(ctx)
			}

			snap := eval.Snapshot()
			eval.mu.Lock()
			finalEpoch := eval.leases[rule.ID].Epoch
			eval.mu.Unlock()
			if got := query.calls.Load(); got != 1 {
				t.Fatalf("evaluations=%d want 1 (main behaviour)", got)
			}
			if finalEpoch != 1 {
				t.Fatalf("final epoch=%d want 1", finalEpoch)
			}
			if snap.LeaseLossesTotal != 0 {
				t.Fatalf("lease losses=%d want 0", snap.LeaseLossesTotal)
			}
			if snap.LeaseRenewalFailuresTotal == 0 {
				t.Fatalf("expected renewal failures to be recorded, got %+v", snap)
			}
		})
	}

	t.Run("half_ttl_boundary", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		t0 := time.Date(2026, 12, 20, 16, 15, 0, 0, time.UTC)
		var dbNow atomic.Int64
		var hostNow atomic.Int64
		dbNow.Store(t0.UnixNano())
		hostNow.Store(t0.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
		defer store.SetDatabaseClockForTest(nil)

		proj, err := store.CreateProject(ctx, "HalfTTL", "half-ttl")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "BoundaryRule",
			Signal:             "metrics",
			Expression:         "vector(0)",
			For:                "0s",
			EvaluationInterval: "1h",
			Severity:           "warning",
		}); err != nil {
			t.Fatal(err)
		}

		query := &countingRuleQuery{}
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "half-ttl-member",
			TickInterval: 5 * time.Second,
			LeaseTTL:     20 * time.Second,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, hostNow.Load()).UTC() },
		})
		counter := &countingEvaluatorStore{base: store}
		eval.store = counter

		// T0: acquire lease expiring at t0 + 20s (TTL/2 = 10s).
		eval.evaluateCycle(ctx)
		if query.calls.Load() != 1 {
			t.Fatalf("initial calls=%d want 1", query.calls.Load())
		}

		// Remaining life = 10.001s (> TTL/2): confirmed via batch read, 0 per-rule acquires.
		hostNow.Store(t0.Add(5 * time.Second).UnixNano())
		dbNow.Store(t0.Add(10*time.Second - time.Millisecond).UnixNano())
		counter.reset()
		eval.evaluateCycle(ctx)
		if counter.activeLeasesCalls.Load() != 1 || counter.acquireLeaseCalls.Load() != 0 {
			t.Fatalf("remaining 10.001s (> TTL/2): activeLeases=%d acquire=%d want 1/0",
				counter.activeLeasesCalls.Load(), counter.acquireLeaseCalls.Load())
		}

		// Remaining life = 10.000s (== TTL/2): routed to AcquireAlertRuleLease, extending expiry to t0+30s.
		dbNow.Store(t0.Add(10 * time.Second).UnixNano())
		counter.reset()
		eval.evaluateCycle(ctx)
		if counter.activeLeasesCalls.Load() != 1 || counter.acquireLeaseCalls.Load() != 1 {
			t.Fatalf("remaining 10.000s (== TTL/2): activeLeases=%d acquire=%d want 1/1",
				counter.activeLeasesCalls.Load(), counter.acquireLeaseCalls.Load())
		}

		// Remaining life = 9.999s (< TTL/2 against new t0+30s expiry): routed to AcquireAlertRuleLease.
		dbNow.Store(t0.Add(20*time.Second + time.Millisecond).UnixNano())
		counter.reset()
		eval.evaluateCycle(ctx)
		if counter.activeLeasesCalls.Load() != 1 || counter.acquireLeaseCalls.Load() != 1 {
			t.Fatalf("remaining 9.999s (< TTL/2): activeLeases=%d acquire=%d want 1/1",
				counter.activeLeasesCalls.Load(), counter.acquireLeaseCalls.Load())
		}
		if query.calls.Load() != 1 || eval.Snapshot().LeaseLossesTotal != 0 {
			t.Fatalf("boundary ticks caused early eval or loss: calls=%d snap=%+v", query.calls.Load(), eval.Snapshot())
		}
	})
}

// TestNativeEvaluatorNonDueSingleUncontestedExpiryDoesNotEvaluateEarly pins
// Item 2(b): when the same member re-acquires its own expired lease without
// contention or a rule mutation, it preserves lastDue so the rule is not
// evaluated early.
func TestNativeEvaluatorNonDueSingleUncontestedExpiryDoesNotEvaluateEarly(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 20, 16, 20, 0, 0, time.UTC)
	var simNow atomic.Int64
	simNow.Store(t0.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, simNow.Load()).UTC() })
	defer store.SetDatabaseClockForTest(nil)

	proj, err := store.CreateProject(ctx, "UncontestedExpire", "uncontested-expire")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "Idle1h",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "1h",
		Severity:           "warning",
	})
	if err != nil {
		t.Fatal(err)
	}

	query := &countingRuleQuery{}
	eval := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:        store,
		Query:        query,
		MemberID:     "uncontested-member",
		TickInterval: 5 * time.Second,
		LeaseTTL:     20 * time.Second,
		MemberTTL:    time.Minute,
		Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC() },
	})

	// T=0s: initial acquire (epoch 1) and evaluation.
	eval.evaluateCycle(ctx)
	if query.calls.Load() != 1 {
		t.Fatalf("T=0s calls=%d want 1", query.calls.Load())
	}

	// T=25s (> 20s TTL): uncontested expiry on DB clock; renewLeases did not run.
	simNow.Store(t0.Add(25 * time.Second).UnixNano())
	logs := captureWarnLogs(t)
	eval.evaluateCycle(ctx)

	if query.calls.Load() != 1 {
		t.Fatalf("uncontested expiry caused early evaluation at 25s: calls=%d want 1", query.calls.Load())
	}
	eval.mu.Lock()
	epoch := eval.leases[rule.ID].Epoch
	eval.mu.Unlock()
	if epoch != 2 {
		t.Fatalf("re-acquired epoch=%d want 2", epoch)
	}
	if snap := eval.Snapshot(); snap.LeaseLossesTotal != 1 || snap.OwnedLeases != 1 {
		t.Fatalf("unexpected snapshot after uncontested expiry: %+v", snap)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") ||
		!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
		!strings.Contains(out, "member_id=uncontested-member") ||
		!strings.Contains(out, "lease_epoch=1") {
		t.Fatalf("expected WARN log for stale epoch=1, got:\n%s", out)
	}

	// T=1h: rule still evaluates normally on schedule.
	simNow.Store(t0.Add(time.Hour).UnixNano())
	eval.evaluateCycle(ctx)
	if query.calls.Load() != 2 {
		t.Fatalf("scheduled 1h evaluation did not fire: calls=%d want 2", query.calls.Load())
	}
}

// TestNativeEvaluatorNonDueHandBackEpochPlusTwoDoesNotEvaluateEarly pins Item 1:
// when member A holds epoch E for a 1h rule, another member takes over (E+1)
// and releases the lease before A's next tick, and A re-acquires at E+2, A
// keeps its schedule as on main (no early evaluation before 1h), counts one
// loss, and emits one Warn with rule, member, and both epochs.
func TestNativeEvaluatorNonDueHandBackEpochPlusTwoDoesNotEvaluateEarly(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 20, 16, 25, 0, 0, time.UTC)
	var hostNow atomic.Int64
	var dbNow atomic.Int64
	hostNow.Store(t0.UnixNano())
	dbNow.Store(t0.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })
	defer store.SetDatabaseClockForTest(nil)

	proj, err := store.CreateProject(ctx, "HandBack", "hand-back")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "Idle1hHandBack",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "1h",
		Severity:           "warning",
	})
	if err != nil {
		t.Fatal(err)
	}

	query := &countingRuleQuery{}
	evalA := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:        store,
		Query:        query,
		MemberID:     "handback-a",
		TickInterval: 5 * time.Second,
		LeaseTTL:     20 * time.Second,
		MemberTTL:    time.Minute,
		Now:          func() time.Time { return time.Unix(0, hostNow.Load()).UTC() },
	})

	// T=0s: member A acquires epoch 1 (E) and evaluates the 1h rule once.
	evalA.evaluateCycle(ctx)
	if query.calls.Load() != 1 {
		t.Fatalf("T=0s calls=%d want 1", query.calls.Load())
	}
	evalA.mu.Lock()
	initialEpoch := evalA.leases[rule.ID].Epoch
	evalA.mu.Unlock()
	if initialEpoch != 1 {
		t.Fatalf("initial epoch=%d want 1", initialEpoch)
	}

	// Before A's next tick: A's lease expires on DB clock, member B takes over
	// at epoch 2 (E+1), releases the lease, and exits.
	dbNow.Store(t0.Add(25 * time.Second).UnixNano())
	if _, err := store.HeartbeatAlertEngine(ctx, "handback-b", time.Minute); err != nil {
		t.Fatal(err)
	}
	leaseB, err := store.AcquireAlertRuleLease(ctx, rule.ID, "handback-b", 20*time.Second)
	if err != nil || leaseB.Epoch != initialEpoch+1 {
		t.Fatalf("member B takeover lease=%+v err=%v want epoch %d", leaseB, err, initialEpoch+1)
	}
	released, err := store.ReleaseAlertRuleLease(ctx, rule.ID, "handback-b", leaseB.Epoch)
	if err != nil || !released {
		t.Fatalf("member B release=%v err=%v", released, err)
	}
	if deleted, err := store.DeleteAlertEngineMember(ctx, "handback-b"); err != nil || !deleted {
		t.Fatalf("delete member B=%v err=%v", deleted, err)
	}

	// A's next tick at +5s: A re-acquires at epoch 3 (E+2).
	// Must NOT evaluate early, must record 1 loss and 1 Warn with rule, member, and both epochs.
	hostNow.Store(t0.Add(5 * time.Second).UnixNano())
	logs := captureWarnLogs(t)
	evalA.evaluateCycle(ctx)

	if query.calls.Load() != 1 {
		t.Fatalf("E+2 hand-back caused early evaluation at +5s: calls=%d want 1", query.calls.Load())
	}
	evalA.mu.Lock()
	reacquiredEpoch := evalA.leases[rule.ID].Epoch
	evalA.mu.Unlock()
	if reacquiredEpoch != initialEpoch+2 {
		t.Fatalf("re-acquired epoch=%d want %d", reacquiredEpoch, initialEpoch+2)
	}
	if snap := evalA.Snapshot(); snap.LeaseLossesTotal != 1 || snap.OwnedLeases != 1 {
		t.Fatalf("unexpected snapshot after E+2 hand-back: %+v", snap)
	}
	out := logs.String()
	warnLines := 0
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, "level=WARN") {
			warnLines++
		}
	}
	if warnLines != 1 ||
		!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
		!strings.Contains(out, "member_id=handback-a") ||
		!strings.Contains(out, fmt.Sprintf("lease_epoch=%d", initialEpoch)) ||
		!strings.Contains(out, fmt.Sprintf("new_lease_epoch=%d", initialEpoch+2)) {
		t.Fatalf("expected 1 WARN log with rule, member, and epochs %d->%d, got (%d warn lines):\n%s",
			initialEpoch, initialEpoch+2, warnLines, out)
	}

	// Still before scheduled 1h time (+30m on host clock, lease still live on DB clock): no evaluation.
	hostNow.Store(t0.Add(30 * time.Minute).UnixNano())
	evalA.evaluateCycle(ctx)
	if query.calls.Load() != 1 {
		t.Fatalf("rule evaluated early at +30m: calls=%d want 1", query.calls.Load())
	}

	// At scheduled 1h time: rule evaluates normally.
	hostNow.Store(t0.Add(time.Hour).UnixNano())
	evalA.evaluateCycle(ctx)
	if query.calls.Load() != 2 {
		t.Fatalf("scheduled 1h evaluation did not fire: calls=%d want 2", query.calls.Load())
	}
}

// runDatabaseClockJumpScenario simulates two evaluators over 8 deterministic
// seeds x 300s with a +25s database clock jump (exceeding the 20s LeaseTTL)
// and returns the total number of early evaluations (re-evaluations before
// a rule's interval elapsed).
func runDatabaseClockJumpScenario(t *testing.T) int {
	t.Helper()
	const (
		numSeeds      = 8
		numRules      = 6
		simDuration   = 300 * time.Second
		tickInterval  = 5 * time.Second
		leaseTTL      = 20 * time.Second
		memberTTL     = 30 * time.Second
		renewInterval = leaseTTL / 3
		ruleInterval  = 10 * time.Minute
		clockJump     = 25 * time.Second
	)

	totalEarly := 0
	for seed := uint64(1); seed <= numSeeds; seed++ {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), fmt.Sprintf("jump-%d.db", seed)))
		if err != nil {
			t.Fatal(err)
		}

		rng := rand.New(rand.NewPCG(seed, seed*7919+17))
		t0 := time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)
		var hostNow atomic.Int64
		var dbNow atomic.Int64
		hostNow.Store(t0.UnixNano())
		dbNow.Store(t0.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, dbNow.Load()).UTC() })

		proj, err := store.CreateProject(ctx, fmt.Sprintf("Jump-%d", seed), fmt.Sprintf("jump-%d", seed))
		if err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		for i := range numRules {
			if _, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
				ProjectSlug:        proj.Slug,
				Name:               fmt.Sprintf("JumpRule-%d", i),
				Signal:             "metrics",
				Expression:         "vector(0)",
				For:                "0s",
				EvaluationInterval: "10m",
				Severity:           "warning",
			}); err != nil {
				_ = store.Close()
				t.Fatal(err)
			}
		}

		var (
			mu       sync.Mutex
			lastEval = make(map[int]time.Time)
		)
		query := ruleQueryFunc(func(
			_ context.Context,
			r *meta.AlertRuleView,
			_ *meta.ProjectInfo,
			at time.Time,
		) ([]RuleSample, error) {
			mu.Lock()
			if prev, ok := lastEval[r.ID]; ok && at.Sub(prev) < ruleInterval-maxEvaluationDueSlack {
				totalEarly++
			}
			lastEval[r.ID] = at
			mu.Unlock()
			return nil, nil
		})
		nowFn := func() time.Time { return time.Unix(0, hostNow.Load()).UTC() }
		evals := []*RuleEvaluator{
			NewRuleEvaluator(RuleEvaluatorConfig{
				Store: store, Query: query, MemberID: "jump-a",
				TickInterval: tickInterval, LeaseTTL: leaseTTL, MemberTTL: memberTTL, Now: nowFn,
			}),
			NewRuleEvaluator(RuleEvaluatorConfig{
				Store: store, Query: query, MemberID: "jump-b",
				TickInterval: tickInterval, LeaseTTL: leaseTTL, MemberTTL: memberTTL, Now: nowFn,
			}),
		}

		// Register both members before the first tick so initial ownership is stable.
		for _, ev := range evals {
			if _, err := store.HeartbeatAlertEngine(ctx, ev.memberID, memberTTL); err != nil {
				_ = store.Close()
				t.Fatal(err)
			}
		}

		// Deterministic event schedule for ticks, renewals, heartbeats, and DB clock jumps.
		type eventKind int
		const (
			evTick eventKind = iota
			evRenew
			evJump
		)
		type simEvent struct {
			at    time.Duration
			kind  eventKind
			index int
		}
		var events []simEvent
		for idx := range evals {
			tickPhase := time.Duration(rng.IntN(int(tickInterval/time.Millisecond))) * time.Millisecond
			for at := tickPhase; at <= simDuration; at += tickInterval {
				events = append(events, simEvent{at: at, kind: evTick, index: idx})
			}
			renewPhase := time.Duration(rng.IntN(int(renewInterval/time.Millisecond))) * time.Millisecond
			for at := renewPhase; at <= simDuration; at += renewInterval {
				events = append(events, simEvent{at: at, kind: evRenew, index: idx})
			}
		}
		// Inject two +25s DB clock jumps per seed at seeded times.
		jump1 := time.Duration(40+rng.IntN(80)) * time.Second
		jump2 := time.Duration(160+rng.IntN(80)) * time.Second
		events = append(events, simEvent{at: jump1, kind: evJump}, simEvent{at: jump2, kind: evJump})
		slices.SortFunc(events, func(a, b simEvent) int {
			if a.at != b.at {
				if a.at < b.at {
					return -1
				}
				return 1
			}
			if a.kind != b.kind {
				if a.kind < b.kind {
					return -1
				}
				return 1
			}
			return a.index - b.index
		})

		var dbOffset time.Duration
		for _, ev := range events {
			hostNow.Store(t0.Add(ev.at).UnixNano())
			if ev.kind == evJump {
				dbOffset += clockJump
				dbNow.Store(t0.Add(ev.at + dbOffset).UnixNano())
				continue
			}
			dbNow.Store(t0.Add(ev.at + dbOffset).UnixNano())
			switch ev.kind {
			case evTick:
				evals[ev.index].evaluateCycle(ctx)
			case evRenew:
				evals[ev.index].renewLeases(ctx)
			}
		}

		store.SetDatabaseClockForTest(nil)
		_ = store.Close()
	}
	return totalEarly
}

// TestNativeEvaluatorNonDueDatabaseClockJumpNotWorseThanMain pins Item 2(b)
// under a 2-replica, 8-seed x 300s simulated-clock harness with +25s database
// clock jumps: early evaluations must not exceed main's count.
func TestNativeEvaluatorNonDueDatabaseClockJumpNotWorseThanMain(t *testing.T) {
	early := runDatabaseClockJumpScenario(t)
	// Exact measured baseline on main (166ccd1) under this deterministic harness: 32
	// (round 1 regressed to 96 by dropping lastDue on uncontested re-acquire).
	const mainBaselineEarly = 32
	t.Logf("database clock jump (+25s, 8 seeds x 300s, 2 replicas): early evaluations = %d (main=%d)",
		early, mainBaselineEarly)
	if early > mainBaselineEarly {
		t.Fatalf("early evaluations=%d exceeds main baseline %d", early, mainBaselineEarly)
	}
}

// TestNativeEvaluatorNonDueShortenedIntervalContract pins Item 3:
// an interval shortened between ticks takes effect on the same tick as main;
// an interval shortened mid-tick (after AlertEvaluationRules is read) is
// picked up on the very next tick at the latest.
func TestNativeEvaluatorNonDueShortenedIntervalContract(t *testing.T) {
	t.Run("shortened inside a tick is evaluated on the next tick at latest", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		t0 := time.Date(2026, 12, 20, 17, 10, 0, 0, time.UTC)
		var simNow atomic.Int64
		simNow.Store(t0.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, simNow.Load()).UTC() })
		defer store.SetDatabaseClockForTest(nil)

		proj, err := store.CreateProject(ctx, "ShortenInside", "shorten-inside")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "ShortenRule",
			Signal:             "metrics",
			Expression:         "vector(0)",
			For:                "0s",
			EvaluationInterval: "30s",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			evalTimes []time.Duration
		)
		query := ruleQueryFunc(func(
			_ context.Context,
			_ *meta.AlertRuleView,
			_ *meta.ProjectInfo,
			at time.Time,
		) ([]RuleSample, error) {
			mu.Lock()
			evalTimes = append(evalTimes, at.Sub(t0))
			mu.Unlock()
			return nil, nil
		})
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "shorten-inside-member",
			TickInterval: 5 * time.Second,
			LeaseTTL:     time.Minute,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC() },
		})

		// T=0s: initial evaluation under 30s interval.
		eval.evaluateCycle(ctx)
		// T=15s: capture AlertEvaluationRules snapshot (30s), then commit 10s
		// inside the tick before evaluateRules classifies it.
		simNow.Store(t0.Add(15 * time.Second).UnixNano())
		snapshotRules, err := store.AlertEvaluationRules(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tenSec := "10s"
		if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
			EvaluationInterval: &tenSec,
		}); err != nil {
			t.Fatal(err)
		}
		eval.evaluateRules(ctx, snapshotRules, []ownership.MemberID{"shorten-inside-member"}, eval.now().UTC())

		// T=20s (very next tick): must pick up 10s interval and evaluate, never
		// waiting for the old 30s schedule.
		simNow.Store(t0.Add(20 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)
		// T=25s (idle under 10s schedule) and T=30s (due under 10s schedule).
		simNow.Store(t0.Add(25 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)
		simNow.Store(t0.Add(30 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)

		mu.Lock()
		defer mu.Unlock()
		want := []time.Duration{0, 20 * time.Second, 30 * time.Second}
		if !slices.Equal(evalTimes, want) {
			t.Fatalf("mid-tick shortened interval evalTimes=%v want %v", evalTimes, want)
		}
	})

	t.Run("shortened between ticks is evaluated on the same tick as main", func(t *testing.T) {
		ctx := context.Background()
		store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		t0 := time.Date(2026, 12, 20, 17, 15, 0, 0, time.UTC)
		var simNow atomic.Int64
		simNow.Store(t0.UnixNano())
		store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, simNow.Load()).UTC() })
		defer store.SetDatabaseClockForTest(nil)

		proj, err := store.CreateProject(ctx, "ShortenBetween", "shorten-between")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               "ShortenBetweenRule",
			Signal:             "metrics",
			Expression:         "vector(0)",
			For:                "0s",
			EvaluationInterval: "30s",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}

		var (
			mu        sync.Mutex
			evalTimes []time.Duration
		)
		query := ruleQueryFunc(func(
			_ context.Context,
			_ *meta.AlertRuleView,
			_ *meta.ProjectInfo,
			at time.Time,
		) ([]RuleSample, error) {
			mu.Lock()
			evalTimes = append(evalTimes, at.Sub(t0))
			mu.Unlock()
			return nil, nil
		})
		eval := NewRuleEvaluator(RuleEvaluatorConfig{
			Store:        store,
			Query:        query,
			MemberID:     "shorten-between-member",
			TickInterval: 5 * time.Second,
			LeaseTTL:     time.Minute,
			MemberTTL:    time.Minute,
			Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC() },
		})

		// T=0s: initial eval. T=10s: idle under 30s.
		eval.evaluateCycle(ctx)
		simNow.Store(t0.Add(10 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)

		// Between ticks (before T=15s): shorten interval to 10s.
		tenSec := "10s"
		if _, err := store.UpdateAlertRule(ctx, proj.Slug, rule.ID, meta.AlertRuleUpdate{
			EvaluationInterval: &tenSec,
		}); err != nil {
			t.Fatal(err)
		}

		// T=15s: evaluated immediately (same tick as main).
		simNow.Store(t0.Add(15 * time.Second).UnixNano())
		eval.evaluateCycle(ctx)

		mu.Lock()
		defer mu.Unlock()
		want := []time.Duration{0, 15 * time.Second}
		if !slices.Equal(evalTimes, want) {
			t.Fatalf("between-tick shortened interval evalTimes=%v want %v", evalTimes, want)
		}
	})
}

// TestNativeEvaluatorNonDueDetectsSameOwnerEpochJumpWhileIdle pins Item 4:
// when a lease advances from epoch 1 to epoch 3 under the SAME owner while the
// rule is idle, the evaluator must detect the epoch mismatch, update its local
// epoch to 3, record 1 lease loss, and emit a Warn log with rule, member, and
// epoch. Kills the mutant that ignores dbLease.Epoch == idle.localLease.Epoch.
func TestNativeEvaluatorNonDueDetectsSameOwnerEpochJumpWhileIdle(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 20, 17, 20, 0, 0, time.UTC)
	var simNow atomic.Int64
	simNow.Store(t0.UnixNano())
	store.SetDatabaseClockForTest(func() time.Time { return time.Unix(0, simNow.Load()).UTC() })
	defer store.SetDatabaseClockForTest(nil)

	proj, err := store.CreateProject(ctx, "SameOwnerEpoch", "same-owner-epoch")
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug:        proj.Slug,
		Name:               "SameOwnerRule",
		Signal:             "metrics",
		Expression:         "vector(0)",
		For:                "0s",
		EvaluationInterval: "1h",
		Severity:           "warning",
	})
	if err != nil {
		t.Fatal(err)
	}

	query := &countingRuleQuery{}
	eval := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:        store,
		Query:        query,
		MemberID:     "epoch-member",
		TickInterval: 5 * time.Second,
		LeaseTTL:     time.Minute,
		MemberTTL:    time.Minute,
		Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC() },
	})

	// Tick 1 at T=0s: acquires epoch 1 and evaluates once.
	eval.evaluateCycle(ctx)
	eval.mu.Lock()
	initialEpoch := eval.leases[rule.ID].Epoch
	eval.mu.Unlock()
	if initialEpoch != 1 {
		t.Fatalf("initial epoch=%d want 1", initialEpoch)
	}

	// Advance lease from epoch 1 to epoch 3 under the SAME owner while the rule
	// is idle (full 60s TTL remaining so the TTL/2 check alone would accept it).
	simNow.Store(t0.Add(5 * time.Second).UnixNano())
	if err := store.PauseAlertRuleEvaluation(ctx, rule.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ActivateAlertRuleEvaluation(ctx, rule.ID, "native"); err != nil {
		t.Fatal(err)
	}
	lease3, err := store.AcquireAlertRuleLease(ctx, rule.ID, "epoch-member", time.Minute)
	if err != nil || lease3.Epoch != 3 {
		t.Fatalf("advance lease to epoch 3: lease=%+v err=%v", lease3, err)
	}

	logs := captureWarnLogs(t)
	eval.evaluateCycle(ctx)

	eval.mu.Lock()
	gotEpoch := eval.leases[rule.ID].Epoch
	eval.mu.Unlock()
	if gotEpoch != 3 {
		t.Fatalf("local epoch=%d want 3 after same-owner epoch jump", gotEpoch)
	}
	snap := eval.Snapshot()
	if snap.LeaseLossesTotal != 1 || snap.OwnedLeases != 1 {
		t.Fatalf("expected 1 lease loss and 1 owned lease, got %+v", snap)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") ||
		!strings.Contains(out, fmt.Sprintf("rule_id=%d", rule.ID)) ||
		!strings.Contains(out, "member_id=epoch-member") ||
		!strings.Contains(out, "lease_epoch=1") ||
		!strings.Contains(out, "new_lease_epoch=3") {
		t.Fatalf("expected WARN log with rule, member, and epoch 1->3, got:\n%s", out)
	}
}

// TestNativeEvaluatorNonDueWarnedIntervalsCleanedAcrossCreateDeleteCycles pins
// Item 5(a): warnedIntervals must return to 0 after rules with invalid
// intervals are deleted or fail lease acquisition, matching main.
func TestNativeEvaluatorNonDueWarnedIntervalsCleanedAcrossCreateDeleteCycles(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	proj, err := store.CreateProject(ctx, "WarnClean", "warn-clean")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.HeartbeatAlertEngine(ctx, "warn-member-a", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.HeartbeatAlertEngine(ctx, "warn-member-b", time.Minute); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 20, 17, 30, 0, 0, time.UTC)
	var simNow atomic.Int64
	simNow.Store(t0.UnixNano())
	query := &countingRuleQuery{}
	evalA := NewRuleEvaluator(RuleEvaluatorConfig{
		Store:        store,
		Query:        query,
		MemberID:     "warn-member-a",
		TickInterval: 5 * time.Second,
		LeaseTTL:     time.Minute,
		MemberTTL:    time.Minute,
		Now:          func() time.Time { return time.Unix(0, simNow.Load()).UTC() },
	})

	// Suppress expected invalid-interval Warn log noise during cycles.
	_ = captureWarnLogs(t)

	for i := range 200 {
		created, createErr := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
			ProjectSlug:        proj.Slug,
			Name:               fmt.Sprintf("InvalidInt-%d", i),
			Signal:             "metrics",
			Expression:         "vector(0)",
			For:                "0s",
			EvaluationInterval: "not-a-duration",
			Severity:           "warning",
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		if i%2 == 0 {
			// Half the rules have their lease held by warn-member-b so
			// ruleInterval runs before AcquireAlertRuleLease returns ErrRuleLeaseHeld.
			if _, acqErr := store.AcquireAlertRuleLease(ctx, created.ID, "warn-member-b", time.Minute); acqErr != nil {
				t.Fatal(acqErr)
			}
		}
		rules, listErr := store.AlertEvaluationRules(ctx)
		if listErr != nil {
			t.Fatal(listErr)
		}
		simNow.Store(t0.Add(time.Duration(i*2+1) * 5 * time.Second).UnixNano())
		evalA.evaluateRules(ctx, rules, []ownership.MemberID{"warn-member-a"}, evalA.now().UTC())

		if delErr := store.DeleteAlertRule(ctx, proj.Slug, created.ID); delErr != nil {
			t.Fatal(delErr)
		}
		simNow.Store(t0.Add(time.Duration(i*2+2) * 5 * time.Second).UnixNano())
		evalA.evaluateRules(ctx, nil, []ownership.MemberID{"warn-member-a"}, evalA.now().UTC())
	}

	evalA.mu.Lock()
	warnedCount := len(evalA.warnedIntervals)
	evalA.mu.Unlock()
	if warnedCount != 0 {
		t.Fatalf("warnedIntervals retained %d entries for deleted rules, want 0", warnedCount)
	}
}
