package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/secret"
)

func TestAlertRulePersistenceListAndCreateAreProjectScoped(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		if _, err := store.CreateProject(ctx, "Alpha", "alpha"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateProject(ctx, "Beta", "beta"); err != nil {
			t.Fatal(err)
		}
		created, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: "alpha",
			Name:        "InstanceDown",
			Signal:      "metrics",
			Expression:  "up == 0",
			For:         "1m",
			Severity:    "critical",
		})
		if err != nil {
			t.Fatal(err)
		}
		if created.Project.Slug != "alpha" || created.Name != "InstanceDown" {
			t.Fatalf("created rule = %+v", created)
		}
		alpha, err := store.ListAlertRules(ctx, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		if len(alpha) != 1 || alpha[0].ID != created.ID {
			t.Fatalf("alpha rules = %+v", alpha)
		}
		beta, err := store.ListAlertRules(ctx, "beta")
		if err != nil {
			t.Fatal(err)
		}
		if len(beta) != 0 {
			t.Fatalf("beta rules = %+v", beta)
		}
		name := "CrossProject"
		if _, err := store.UpdateAlertRule(
			ctx,
			"beta",
			created.ID,
			AlertRuleUpdate{Name: &name},
		); !IsNotFound(err) {
			t.Fatalf("cross-project rule update error=%v, want not found", err)
		}
		if err := store.DeleteAlertRule(ctx, "beta", created.ID); !IsNotFound(err) {
			t.Fatalf("cross-project rule delete error=%v, want not found", err)
		}
		preserved, err := store.AlertRule(ctx, "alpha", created.ID)
		if err != nil || preserved.Name != "InstanceDown" {
			t.Fatalf("alpha rule after cross-project writes=%+v err=%v", preserved, err)
		}
		byID, err := store.AlertRuleByID(ctx, created.ID)
		if err != nil || byID.ID != created.ID || byID.Project.Slug != "alpha" || byID.Name != "InstanceDown" {
			t.Fatalf("AlertRuleByID=%+v err=%v", byID, err)
		}
		if _, err := store.AlertRuleByID(ctx, created.ID+999999); !IsNotFound(err) {
			t.Fatalf("missing AlertRuleByID error=%v, want not found", err)
		}
	})
}

func TestUpdateAlertRulePersistenceIsAtomic(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		if _, err := store.CreateProject(ctx, "Alpha", "alpha"); err != nil {
			t.Fatal(err)
		}
		created, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: "alpha",
			Name:        "Original",
			Signal:      "metrics",
			Expression:  "up == 0",
			For:         "0s",
			Severity:    "warning",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PauseAlertRuleEvaluation(ctx, created.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateAlertEvent(ctx, AlertEventCreate{
			RuleID:      created.ID,
			Fingerprint: "atomic-update",
			Status:      "firing",
			Labels:      map[string]string{"alertname": "Original"},
			Annotations: map[string]string{},
			StartsAt:    time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		name := "Changed"
		missingChannels := []int{999999}
		_, err = store.UpdateAlertRule(ctx, "alpha", created.ID, AlertRuleUpdate{
			Name:               &name,
			ChannelIDs:         &missingChannels,
			ActivateEvaluation: true,
			ResolveFiring:      true,
		})
		if err == nil {
			t.Fatal("update unexpectedly succeeded")
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected error: %v", err)
		}
		unchanged, err := store.AlertRule(ctx, "alpha", created.ID)
		if err != nil {
			t.Fatal(err)
		}
		if unchanged.Name != "Original" || unchanged.EvaluationEngine != "paused" {
			t.Fatalf("partial update persisted: %+v", unchanged)
		}
		events, err := store.ListAlertEvents(ctx, "alpha", AlertEventListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 1 || events[0].Status != "firing" || events[0].EndsAt != nil {
			t.Fatalf("firing event was partially resolved: %+v", events)
		}
	})
}

func TestAlertEvaluationSnapshotIsProjectScoped(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		for _, project := range []struct{ name, slug string }{{"Alpha", "alpha"}, {"Beta", "beta"}} {
			if _, err := store.CreateProject(ctx, project.name, project.slug); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: "alpha",
			Name:        "AlphaRule",
			Signal:      "metrics",
			Expression:  "up == 0",
			For:         "0s",
			Severity:    "warning",
		}); err != nil {
			t.Fatal(err)
		}
		disabled := false
		if _, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: "beta",
			Name:        "BetaRule",
			Signal:      "logs",
			Expression:  "error",
			For:         "0s",
			Severity:    "warning",
			Enabled:     &disabled,
		}); err != nil {
			t.Fatal(err)
		}
		rules, err := store.AlertEvaluationRules(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) != 1 || rules[0].Project.Slug != "alpha" || rules[0].Name != "AlphaRule" {
			t.Fatalf("evaluation rules = %+v", rules)
		}
	})
}

func TestNotificationChannelPatchPreservesUnspecifiedConfig(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "PatchProj", "patch-proj")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: proj.Slug,
			Type:        "webhook",
			Name:        "primary",
			Config:      map[string]any{"url": "https://example.test/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		name := "renamed"
		updated, err := store.UpdateNotificationChannel(
			ctx,
			proj.Slug,
			channel.ID,
			NotificationChannelUpdate{Name: &name},
		)
		if err != nil {
			t.Fatal(err)
		}
		if updated.Name != "renamed" || updated.Config["url"] != "https://example.test/hook" ||
			updated.ProjectID != proj.ID || updated.ProjectSlug != proj.Slug {
			t.Fatalf("updated channel = %+v", updated)
		}
		loaded, err := store.NotificationChannelForProject(ctx, proj.Slug, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Config["url"] != "https://example.test/hook" || loaded.ProjectID != proj.ID {
			t.Fatalf("loaded channel = %+v", loaded)
		}
	})
}

func TestNotificationChannelConfigEncryptedAtRest(t *testing.T) {
	box, err := secret.LoadOrCreate(t.TempDir() + "/secret.key")
	if err != nil {
		t.Fatal(err)
	}
	forEachDialect(t, func(t *testing.T, store *Store) {
		store.SetSecretBox(box)
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "EncProj", "enc-proj")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: proj.Slug,
			Type:        "dingtalk",
			Name:        "encrypted-dingtalk",
			Config: map[string]any{
				"url":      "https://oapi.dingtalk.com/robot/send?access_token=ding-plain-secret",
				"secret":   "SEC-signing-secret",
				"password": "smtp-plain-password",
				"headers":  map[string]any{"Authorization": "Bearer header-plain-secret"},
				"host":     "smtp.example.com",
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Raw database column must store ciphertext, never plaintext secrets.
		var rawConfig string
		if err := store.db.QueryRowContext(
			ctx,
			bind(store.dialect, `SELECT config FROM notification_channels WHERE id = ?`),
			channel.ID,
		).Scan(&rawConfig); err != nil {
			t.Fatal(err)
		}
		for _, secretVal := range []string{"ding-plain-secret", "SEC-signing-secret", "smtp-plain-password", "header-plain-secret"} {
			if strings.Contains(rawConfig, secretVal) {
				t.Fatalf("raw DB config leaked %q: %s", secretVal, rawConfig)
			}
		}
		if !strings.Contains(rawConfig, channelConfigCipherPrefix) {
			t.Fatalf("raw DB config missing %q prefix: %s", channelConfigCipherPrefix, rawConfig)
		}

		// Decrypted view returns exact plaintext for internal delivery.
		loaded, err := store.NotificationChannel(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Config["url"] != "https://oapi.dingtalk.com/robot/send?access_token=ding-plain-secret" ||
			loaded.Config["secret"] != "SEC-signing-secret" ||
			loaded.Config["password"] != "smtp-plain-password" ||
			loaded.Config["host"] != "smtp.example.com" {
			t.Fatalf("decrypted channel config = %#v", loaded.Config)
		}
		headers, ok := loaded.Config["headers"].(map[string]any)
		if !ok || headers["Authorization"] != "Bearer header-plain-secret" {
			t.Fatalf("decrypted headers = %#v", loaded.Config["headers"])
		}
	})
}

func TestProjectAlertConfigIsProjectScoped(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
		if err != nil {
			t.Fatal(err)
		}
		beta, err := store.CreateProject(ctx, "Beta", "beta")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: alpha.Slug,
			Type:        "webhook",
			Name:        "primary",
			Config:      map[string]any{"url": "https://example.test/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		alphaConfig, err := store.PutProjectAlertConfig(ctx, alpha.ID, ProjectAlertConfigUpdate{
			NewIssue: true, Regression: false, ErrorRateThresholdPerMinute: 7, ChannelIDs: []int{channel.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(alphaConfig.ChannelIDs) != 1 || alphaConfig.ChannelIDs[0] != channel.ID {
			t.Fatalf("alpha config = %+v", alphaConfig)
		}
		// Binding alpha's channel into beta's project alert config must fail with ErrInvalidProjectChannel.
		if _, err := store.PutProjectAlertConfig(ctx, beta.ID, ProjectAlertConfigUpdate{
			NewIssue: true, Regression: true, ErrorRateThresholdPerMinute: 5, ChannelIDs: []int{channel.ID},
		}); !errors.Is(err, ErrInvalidProjectChannel) {
			t.Fatalf("cross-project PutProjectAlertConfig err=%v want ErrInvalidProjectChannel", err)
		}
		betaConfig, err := store.ProjectAlertConfig(ctx, beta.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !betaConfig.NewIssue || !betaConfig.Regression || len(betaConfig.ChannelIDs) != 0 {
			t.Fatalf("beta config = %+v", betaConfig)
		}
	})
}

func TestSilenceAndInhibitionPersistenceIsProjectScoped(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		for _, project := range []struct{ name, slug string }{{"Alpha", "alpha"}, {"Beta", "beta"}} {
			if _, err := store.CreateProject(ctx, project.name, project.slug); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
		var alphaSilence SilenceView
		var alphaInhibition InhibitionRuleView
		for _, slug := range []string{"alpha", "beta"} {
			createdSilence, err := store.CreateSilence(ctx, SilenceCreate{
				ProjectSlug: slug,
				Matchers:    []map[string]string{{"name": "alertname", "op": "=", "value": "Down"}},
				StartsAt:    now.Add(-time.Minute),
				EndsAt:      now.Add(time.Minute),
				Creator:     "test",
			})
			if err != nil {
				t.Fatal(err)
			}
			createdInhibition, err := store.CreateInhibitionRule(ctx, InhibitionRuleCreate{
				ProjectSlug:    slug,
				SourceMatchers: []map[string]string{{"name": "role", "op": "=", "value": "host"}},
				TargetMatchers: []map[string]string{{"name": "role", "op": "=", "value": "service"}},
				EqualLabels:    []string{"instance"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if slug == "alpha" {
				alphaSilence = createdSilence
				alphaInhibition = createdInhibition
			}
		}
		if _, err := store.CreateSilence(ctx, SilenceCreate{
			ProjectSlug: "alpha",
			Matchers:    []map[string]string{{"name": "alertname", "op": "=", "value": "Expired"}},
			StartsAt:    now.Add(-2 * time.Minute),
			EndsAt:      now.Add(-time.Minute),
			Creator:     "test",
		}); err != nil {
			t.Fatal(err)
		}
		comment := "cross-project"
		if _, err := store.UpdateSilence(
			ctx,
			"beta",
			alphaSilence.ID,
			SilenceUpdate{Comment: &comment},
		); !IsNotFound(
			err,
		) {
			t.Fatalf("cross-project silence update error=%v, want not found", err)
		}
		if err := store.DeleteSilence(ctx, "beta", alphaSilence.ID); !IsNotFound(err) {
			t.Fatalf("cross-project silence delete error=%v, want not found", err)
		}
		if _, err := store.UpdateInhibitionRule(
			ctx,
			"beta",
			alphaInhibition.ID,
			InhibitionRuleUpdate{Comment: &comment},
		); !IsNotFound(err) {
			t.Fatalf("cross-project inhibition update error=%v, want not found", err)
		}
		if _, err := store.DeleteInhibitionRule(ctx, "beta", alphaInhibition.ID); !IsNotFound(err) {
			t.Fatalf("cross-project inhibition delete error=%v, want not found", err)
		}
		silences, err := store.ListSilences(ctx, "alpha")
		if err != nil || len(silences) != 2 || silences[0].ProjectSlug != "alpha" ||
			silences[1].ProjectSlug != "alpha" {
			t.Fatalf("alpha silences=%+v err=%v", silences, err)
		}
		inhibitions, err := store.ListInhibitionRules(ctx, "beta")
		if err != nil || len(inhibitions) != 1 || inhibitions[0].ProjectSlug != "beta" {
			t.Fatalf("beta inhibitions=%+v err=%v", inhibitions, err)
		}
		policy, err := store.AlertPolicySnapshot(ctx, silences[0].ProjectID, now)
		if err != nil || len(policy.Silences) != 1 || len(policy.InhibitionRules) != 1 {
			t.Fatalf("alpha policy=%+v err=%v", policy, err)
		}
	})
}

func TestUpdateAlertRuleResetsStateAndFencesInFlightEvaluation(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "Fence", "fence")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: project.Slug,
			Type:        "webhook",
			Name:        "fence-hook",
			Config:      map[string]any{"url": "https://example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: "fence", Name: "HighErr", Signal: "metrics", Expression: "up == 0", For: "0s",
			Severity: "critical", ChannelIDs: []int{channel.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "engine-a", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-a", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		state := AlertRuleState{
			RuleID: rule.ID, Fingerprint: "fp-a", Status: "firing", FiringSince: &now, LastEvaluatedAt: now,
			Labels: map[string]string{"alertname": "HighErr"}, Annotations: map[string]string{},
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID: rule.ID, MemberID: "engine-a", LeaseEpoch: lease.Epoch, States: []AlertRuleState{state},
		}); err != nil {
			t.Fatal(err)
		}

		// Updating expression must clear alert_rule_states, resolve firing
		// alert_events, atomically enqueue resolved notifications via the
		// callback, and advance the lease epoch to fence in-flight commits.
		newExpr := "up == 2"
		ruleID := rule.ID
		if _, err := store.UpdateAlertRule(ctx, "fence", rule.ID, AlertRuleUpdate{
			Expression: &newExpr,
			BuildResolveNotifications: func(
				resolved []AlertRuleState,
				enabledChannelIDs []int,
				_ time.Time,
			) ([]NotificationOutboxEnqueue, error) {
				if len(resolved) != 1 || resolved[0].Fingerprint != "fp-a" ||
					len(enabledChannelIDs) != 1 || enabledChannelIDs[0] != channel.ID {
					return nil, errors.New("unexpected firing states or channels passed to resolve builder")
				}
				return []NotificationOutboxEnqueue{{
					IdempotencyKey: "update-rule-resolved-1",
					ProjectID:      project.ID,
					RuleID:         &ruleID,
					ChannelID:      channel.ID,
					Payload:        json.RawMessage(`{"status":"resolved","rule":"HighErr"}`),
					Priority:       100,
				}}, nil
			},
		}); err != nil {
			t.Fatal(err)
		}
		states, err := store.AlertRuleStates(ctx, rule.ID)
		if err != nil || len(states) != 0 {
			t.Fatalf("states after expr change=%#v err=%v", states, err)
		}
		events, err := store.ListAlertEvents(ctx, "fence", AlertEventListOptions{})
		if err != nil || len(events) != 1 || events[0].Status != "resolved" {
			t.Fatalf("events after expr change=%#v err=%v", events, err)
		}
		outbox, err := store.ListNotificationOutbox(ctx, NotificationOutboxListOptions{ProjectID: project.ID})
		if err != nil || len(outbox) != 1 || outbox[0].Priority != 100 {
			t.Fatalf("resolved outbox after expr change=%#v err=%v", outbox, err)
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID: rule.ID, MemberID: "engine-a", LeaseEpoch: lease.Epoch, States: []AlertRuleState{state},
		}); !errors.Is(err, ErrStaleRuleFence) {
			t.Fatalf("in-flight commit after expr update err=%v want ErrStaleRuleFence", err)
		}
		nextLease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-a", time.Minute)
		if err != nil || nextLease.Epoch <= lease.Epoch {
			t.Fatalf("lease after update=%#v want epoch>%d err=%v", nextLease, lease.Epoch, err)
		}
	})
}

func TestDeleteAlertRuleWithFiringEventsSucceeds(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "DeleteRule", "delete-rule")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: project.Slug,
			Type:        "webhook",
			Name:        "del-rule-hook",
			Config:      map[string]any{"url": "https://example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: project.Slug, Name: "Deletable", Signal: "metrics", Expression: "up == 0", For: "0s",
			Severity: "warning", ChannelIDs: []int{channel.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "engine-del", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "engine-del", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		ruleID := rule.ID
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID: rule.ID, MemberID: "engine-del", LeaseEpoch: lease.Epoch,
			States: []AlertRuleState{{
				RuleID: rule.ID, Fingerprint: "fp-del", Status: "firing", FiringSince: &now, LastEvaluatedAt: now,
				Labels: map[string]string{"alertname": "Deletable"}, Annotations: map[string]string{},
			}},
			Notifications: []NotificationOutboxEnqueue{{
				IdempotencyKey: "del-rule-outbox", ProjectID: project.ID, RuleID: &ruleID, ChannelID: channel.ID,
				Payload: json.RawMessage(`{"status":"firing"}`),
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordNotificationDelivery(ctx, channel.ID, rule.ID, "sent", "", 1); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteAlertRule(ctx, project.Slug, rule.ID); err != nil {
			t.Fatalf("DeleteAlertRule with existing alert_events failed: %v", err)
		}
		events, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{})
		if err != nil || len(events) != 0 {
			t.Fatalf("events after rule delete=%#v err=%v", events, err)
		}
		outbox, err := store.ListNotificationOutbox(ctx, NotificationOutboxListOptions{ProjectID: project.ID})
		if err != nil || len(outbox) != 1 || outbox[0].RuleID != nil {
			t.Fatalf("outbox after rule delete=%#v err=%v", outbox, err)
		}
	})
}

func TestPutProjectAlertConfigConcurrentFirstWrite(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "ConcurrentCfg", "concurrent-cfg")
		if err != nil {
			t.Fatal(err)
		}
		channel, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: project.Slug,
			Type:        "webhook",
			Name:        "concurrent-cfg-hook",
			Config:      map[string]any{"url": "https://example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		const workers = 6
		start := make(chan struct{})
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(threshold int) {
				defer wg.Done()
				<-start
				_, putErr := store.PutProjectAlertConfig(ctx, project.ID, ProjectAlertConfigUpdate{
					NewIssue: true, Regression: true, ErrorRateThresholdPerMinute: threshold + 1,
					ChannelIDs: []int{channel.ID, channel.ID},
				})
				errs <- putErr
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)
		for putErr := range errs {
			if putErr != nil {
				t.Fatalf("concurrent PutProjectAlertConfig failed: %v", putErr)
			}
		}
		cfg, err := store.ProjectAlertConfig(ctx, project.ID)
		if err != nil || len(cfg.ChannelIDs) != 1 || cfg.ChannelIDs[0] != channel.ID {
			t.Fatalf("final project alert config=%#v err=%v", cfg, err)
		}
	})
}

func TestPlatformErrorRateDurableSpikeRecoveryAndNextCycle(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "Spike", "spike")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.PutProjectAlertConfig(ctx, project.ID, ProjectAlertConfigUpdate{
			NewIssue: false, Regression: false, ErrorRateThresholdPerMinute: 1,
		}); err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		window := 5 * time.Minute
		var fired PlatformErrorSpikeTransition
		for i := range 6 {
			tr, err := store.RecordPlatformErrorRate(
				ctx,
				project.ID,
				t0.Add(time.Duration(i)*time.Second),
				t0.Add(time.Duration(i)*time.Second),
				window,
				1,
			)
			if err != nil {
				t.Fatal(err)
			}
			if tr.Transition == "firing" {
				fired = tr
			}
		}
		if fired.Transition != "firing" || fired.Cycle != 1 {
			t.Fatalf("first spike transition=%#v want firing cycle=1", fired)
		}
		// While still within window, no recovery occurs.
		recoveries, err := store.CheckPlatformErrorRateRecoveries(ctx, t0.Add(2*time.Minute), window)
		if err != nil || len(recoveries) != 0 {
			t.Fatalf("premature recoveries=%#v err=%v", recoveries, err)
		}
		// Once window elapses with no new errors, durable state resolves.
		recoveries, err = store.CheckPlatformErrorRateRecoveries(ctx, t0.Add(6*time.Minute), window)
		if err != nil || len(recoveries) != 1 || recoveries[0].Cycle != 1 || recoveries[0].ProjectID != project.ID {
			t.Fatalf("recoveries=%#v err=%v", recoveries, err)
		}
		// A second spike advances active_cycle to 2.
		t1 := t0.Add(10 * time.Minute)
		var second PlatformErrorSpikeTransition
		for i := range 6 {
			tr, err := store.RecordPlatformErrorRate(
				ctx,
				project.ID,
				t1.Add(time.Duration(i)*time.Second),
				t1.Add(time.Duration(i)*time.Second),
				window,
				1,
			)
			if err != nil {
				t.Fatal(err)
			}
			if tr.Transition == "firing" {
				second = tr
			}
		}
		if second.Transition != "firing" || second.Cycle != 2 {
			t.Fatalf("second spike transition=%#v want firing cycle=2", second)
		}
	})
}

func TestAlertRuleEvaluationIntervalPersistenceAndNoReset(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "EvalInterval", "eval-interval")
		if err != nil {
			t.Fatal(err)
		}
		defaultRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: project.Slug,
			Name:        "DefaultInterval",
			Signal:      "metrics",
			Expression:  "up == 0",
			For:         "0s",
			Severity:    "warning",
		})
		if err != nil {
			t.Fatal(err)
		}
		if defaultRule.EvaluationInterval != "" {
			t.Fatalf("default EvaluationInterval=%q want empty", defaultRule.EvaluationInterval)
		}

		customRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug:        project.Slug,
			Name:               "CustomInterval",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "30s",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}
		if customRule.EvaluationInterval != "30s" {
			t.Fatalf("created EvaluationInterval=%q want 30s", customRule.EvaluationInterval)
		}

		if _, err := store.HeartbeatAlertEngine(ctx, "engine-eval", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, customRule.ID, "engine-eval", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		firingState := AlertRuleState{
			RuleID:          customRule.ID,
			Fingerprint:     "fp-eval-1",
			Status:          "firing",
			FiringSince:     &now,
			LastEvaluatedAt: now,
			Labels:          map[string]string{"alertname": "CustomInterval"},
			Annotations:     map[string]string{},
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID:     customRule.ID,
			MemberID:   "engine-eval",
			LeaseEpoch: lease.Epoch,
			States:     []AlertRuleState{firingState},
		}); err != nil {
			t.Fatal(err)
		}

		// Update with EvaluationInterval=nil keeps existing value.
		sev := "critical"
		kept, err := store.UpdateAlertRule(ctx, project.Slug, customRule.ID, AlertRuleUpdate{
			Severity: &sev,
		})
		if err != nil {
			t.Fatal(err)
		}
		if kept.EvaluationInterval != "30s" || kept.Severity != "critical" {
			t.Fatalf("update nil EvaluationInterval=%+v", kept)
		}

		// Interval-only change must update value without resetting rule state, resolving events, or bumping lease epoch.
		oneMin := "1m"
		updated, err := store.UpdateAlertRule(ctx, project.Slug, customRule.ID, AlertRuleUpdate{
			EvaluationInterval: &oneMin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if updated.EvaluationInterval != "1m" {
			t.Fatalf("updated EvaluationInterval=%q want 1m", updated.EvaluationInterval)
		}
		states, err := store.AlertRuleStates(ctx, customRule.ID)
		if err != nil || len(states) != 1 || states[0].Status != "firing" {
			t.Fatalf("states after interval-only update=%#v err=%v", states, err)
		}
		events, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{})
		if err != nil || len(events) != 1 || events[0].Status != "firing" || events[0].EndsAt != nil {
			t.Fatalf("events after interval-only update=%#v err=%v", events, err)
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID:     customRule.ID,
			MemberID:   "engine-eval",
			LeaseEpoch: lease.Epoch,
			States:     []AlertRuleState{firingState},
		}); err != nil {
			t.Fatalf("commit with original lease epoch after interval-only update failed: %v", err)
		}

		// Explicit empty string resets back to default "" without resetting rule state.
		reset := ""
		cleared, err := store.UpdateAlertRule(ctx, project.Slug, customRule.ID, AlertRuleUpdate{
			EvaluationInterval: &reset,
		})
		if err != nil {
			t.Fatal(err)
		}
		if cleared.EvaluationInterval != "" {
			t.Fatalf("reset EvaluationInterval=%q want empty", cleared.EvaluationInterval)
		}
		states, err = store.AlertRuleStates(ctx, customRule.ID)
		if err != nil || len(states) != 1 || states[0].Status != "firing" {
			t.Fatalf("states after interval reset=%#v err=%v", states, err)
		}
	})
}

func TestAlertRuleRepeatIntervalPersistenceAndNoReset(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "RepeatInterval", "repeat-interval")
		if err != nil {
			t.Fatal(err)
		}
		defaultRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: project.Slug,
			Name:        "DefaultRepeat",
			Signal:      "metrics",
			Expression:  "up == 0",
			For:         "0s",
			Severity:    "warning",
		})
		if err != nil {
			t.Fatal(err)
		}
		if defaultRule.RepeatInterval != "" {
			t.Fatalf("default RepeatInterval=%q want empty", defaultRule.RepeatInterval)
		}
		var rawDefault string
		if err := store.db.QueryRowContext(
			ctx,
			bind(store.dialect, `SELECT repeat_interval FROM alert_rules WHERE id = ?`),
			defaultRule.ID,
		).Scan(&rawDefault); err != nil || rawDefault != "" {
			t.Fatalf("baseline repeat_interval default=%q err=%v want empty", rawDefault, err)
		}

		customRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug:        project.Slug,
			Name:               "CustomRepeat",
			Signal:             "metrics",
			Expression:         "up == 0",
			For:                "0s",
			EvaluationInterval: "30s",
			RepeatInterval:     "15m",
			Severity:           "warning",
		})
		if err != nil {
			t.Fatal(err)
		}
		if customRule.RepeatInterval != "15m" || customRule.EvaluationInterval != "30s" {
			t.Fatalf("created rule=%+v want repeat 15m eval 30s", customRule)
		}
		reloaded, err := store.AlertRuleByID(ctx, customRule.ID)
		if err != nil || reloaded.RepeatInterval != "15m" {
			t.Fatalf("reloaded RepeatInterval=%q err=%v want 15m", reloaded.RepeatInterval, err)
		}

		if _, err := store.HeartbeatAlertEngine(ctx, "engine-repeat", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, customRule.ID, "engine-repeat", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		firingState := AlertRuleState{
			RuleID:          customRule.ID,
			Fingerprint:     "fp-repeat-1",
			Status:          "firing",
			FiringSince:     &now,
			LastEvaluatedAt: now,
			LastNotifiedAt:  &now,
			Labels:          map[string]string{"alertname": "CustomRepeat"},
			Annotations:     map[string]string{},
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID:     customRule.ID,
			MemberID:   "engine-repeat",
			LeaseEpoch: lease.Epoch,
			States:     []AlertRuleState{firingState},
		}); err != nil {
			t.Fatal(err)
		}

		// Omitting RepeatInterval keeps the stored value.
		sev := "critical"
		kept, err := store.UpdateAlertRule(ctx, project.Slug, customRule.ID, AlertRuleUpdate{Severity: &sev})
		if err != nil {
			t.Fatal(err)
		}
		if kept.RepeatInterval != "15m" || kept.EvaluationInterval != "30s" {
			t.Fatalf("update nil RepeatInterval=%+v", kept)
		}

		// A repeat-only change persists without resetting firing state, events,
		// LastNotifiedAt, or the lease epoch.
		twoHours := "2h"
		updated, err := store.UpdateAlertRule(ctx, project.Slug, customRule.ID, AlertRuleUpdate{
			RepeatInterval: &twoHours,
		})
		if err != nil {
			t.Fatal(err)
		}
		if updated.RepeatInterval != "2h" || updated.EvaluationInterval != "30s" {
			t.Fatalf("updated rule=%+v want repeat 2h eval 30s", updated)
		}
		states, err := store.AlertRuleStates(ctx, customRule.ID)
		if err != nil || len(states) != 1 || states[0].Status != "firing" || states[0].LastNotifiedAt == nil {
			t.Fatalf("states after repeat-only update=%#v err=%v", states, err)
		}
		events, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{})
		if err != nil || len(events) != 1 || events[0].Status != "firing" || events[0].EndsAt != nil {
			t.Fatalf("events after repeat-only update=%#v err=%v", events, err)
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID:     customRule.ID,
			MemberID:   "engine-repeat",
			LeaseEpoch: lease.Epoch,
			States:     []AlertRuleState{firingState},
		}); err != nil {
			t.Fatalf("commit with original lease epoch after repeat-only update failed: %v", err)
		}

		// Explicit empty string resets to the global default without touching state.
		reset := ""
		cleared, err := store.UpdateAlertRule(ctx, project.Slug, customRule.ID, AlertRuleUpdate{
			RepeatInterval: &reset,
		})
		if err != nil {
			t.Fatal(err)
		}
		if cleared.RepeatInterval != "" || cleared.EvaluationInterval != "30s" {
			t.Fatalf("reset rule=%+v want empty repeat, eval 30s", cleared)
		}
		states, err = store.AlertRuleStates(ctx, customRule.ID)
		if err != nil || len(states) != 1 || states[0].Status != "firing" {
			t.Fatalf("states after repeat reset=%#v err=%v", states, err)
		}
	})
}

func TestNotificationChannelProjectIsolationAndBindingValidation(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		alpha, err := store.CreateProject(ctx, "Alpha", "alpha")
		if err != nil {
			t.Fatal(err)
		}
		beta, err := store.CreateProject(ctx, "Beta", "beta")
		if err != nil {
			t.Fatal(err)
		}

		// Two distinct projects can create channels with the same name.
		alphaCh, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: alpha.Slug,
			Type:        "webhook",
			Name:        "shared-ops",
			Config:      map[string]any{"url": "https://alpha.example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		betaCh, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: beta.Slug,
			Type:        "webhook",
			Name:        "shared-ops",
			Config:      map[string]any{"url": "https://beta.example.invalid/hook"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if alphaCh.ProjectID != alpha.ID || alphaCh.ProjectSlug != alpha.Slug ||
			betaCh.ProjectID != beta.ID || betaCh.ProjectSlug != beta.Slug {
			t.Fatalf("unexpected project fields: alpha=%+v beta=%+v", alphaCh, betaCh)
		}

		// Duplicate name within the same project fails with constraint violation.
		if _, err := store.CreateNotificationChannel(ctx, NotificationChannelCreate{
			ProjectSlug: alpha.Slug,
			Type:        "webhook",
			Name:        "shared-ops",
			Config:      map[string]any{"url": "https://alpha.example.invalid/dup"},
		}); !IsConstraintError(err) {
			t.Fatalf("same-project duplicate channel name err=%v want IsConstraintError", err)
		}

		// ListNotificationChannels is strictly scoped per project.
		alphaList, err := store.ListNotificationChannels(ctx, alpha.Slug)
		if err != nil || len(alphaList) != 1 || alphaList[0].ID != alphaCh.ID {
			t.Fatalf("alpha list=%+v err=%v", alphaList, err)
		}
		betaList, err := store.ListNotificationChannels(ctx, beta.Slug)
		if err != nil || len(betaList) != 1 || betaList[0].ID != betaCh.ID {
			t.Fatalf("beta list=%+v err=%v", betaList, err)
		}

		// Cross-project lookup, update, and delete fail with not found.
		if _, err := store.NotificationChannelForProject(ctx, beta.Slug, alphaCh.ID); !IsNotFound(err) {
			t.Fatalf("cross-project get err=%v want not found", err)
		}
		newName := "hijacked"
		if _, err := store.UpdateNotificationChannel(ctx, beta.Slug, alphaCh.ID, NotificationChannelUpdate{
			Name: &newName,
		}); !IsNotFound(err) {
			t.Fatalf("cross-project update err=%v want not found", err)
		}
		if err := store.DeleteNotificationChannel(ctx, beta.Slug, alphaCh.ID); !IsNotFound(err) {
			t.Fatalf("cross-project delete err=%v want not found", err)
		}

		// Binding cross-project or missing channel IDs to CreateAlertRule, UpdateAlertRule,
		// and PutProjectAlertConfig fails with ErrInvalidProjectChannel without mutating state.
		if _, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: beta.Slug,
			Name:        "CrossChannelRule",
			Signal:      "metrics",
			Expression:  "up == 0",
			ChannelIDs:  []int{alphaCh.ID},
		}); !errors.Is(err, ErrInvalidProjectChannel) {
			t.Fatalf("CreateAlertRule cross-project channel err=%v want ErrInvalidProjectChannel", err)
		}
		betaRules, err := store.ListAlertRules(ctx, beta.Slug)
		if err != nil || len(betaRules) != 0 {
			t.Fatalf("failed CreateAlertRule left partial rules=%+v err=%v", betaRules, err)
		}

		betaRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: beta.Slug,
			Name:        "BetaRule",
			Signal:      "metrics",
			Expression:  "up == 0",
			ChannelIDs:  []int{betaCh.ID, betaCh.ID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(betaRule.ChannelIDs) != 1 || betaRule.ChannelIDs[0] != betaCh.ID {
			t.Fatalf("betaRule channels=%+v want [%d]", betaRule.ChannelIDs, betaCh.ID)
		}
		crossIDs := []int{alphaCh.ID}
		if _, err := store.UpdateAlertRule(ctx, beta.Slug, betaRule.ID, AlertRuleUpdate{
			ChannelIDs: &crossIDs,
		}); !errors.Is(err, ErrInvalidProjectChannel) {
			t.Fatalf("UpdateAlertRule cross-project channel err=%v want ErrInvalidProjectChannel", err)
		}
		missingIDs := []int{alphaCh.ID + 999999}
		if _, err := store.UpdateAlertRule(ctx, beta.Slug, betaRule.ID, AlertRuleUpdate{
			ChannelIDs: &missingIDs,
		}); !errors.Is(err, ErrInvalidProjectChannel) {
			t.Fatalf("UpdateAlertRule missing channel err=%v want ErrInvalidProjectChannel", err)
		}
		reloadedRule, err := store.AlertRule(ctx, beta.Slug, betaRule.ID)
		if err != nil || len(reloadedRule.ChannelIDs) != 1 || reloadedRule.ChannelIDs[0] != betaCh.ID {
			t.Fatalf("reloaded betaRule after invalid update=%+v err=%v", reloadedRule, err)
		}

		if _, err := store.PutProjectAlertConfig(ctx, beta.ID, ProjectAlertConfigUpdate{
			NewIssue: true, Regression: true, ChannelIDs: []int{alphaCh.ID},
		}); !errors.Is(err, ErrInvalidProjectChannel) {
			t.Fatalf("PutProjectAlertConfig cross-project channel err=%v want ErrInvalidProjectChannel", err)
		}
		if _, err := store.PutProjectAlertConfig(ctx, beta.ID, ProjectAlertConfigUpdate{
			NewIssue: true, Regression: true, ChannelIDs: []int{alphaCh.ID + 999999},
		}); !errors.Is(err, ErrInvalidProjectChannel) {
			t.Fatalf("PutProjectAlertConfig missing channel err=%v want ErrInvalidProjectChannel", err)
		}

		stormBeta, stormProj, err := store.StormNotificationChannels(ctx, beta.Slug)
		if err != nil {
			t.Fatal(err)
		}
		if stormProj.ID != beta.ID || len(stormBeta) != 1 || stormBeta[0].ID != betaCh.ID {
			t.Fatalf("StormNotificationChannels(beta)=%+v proj=%+v want only [%d]", stormBeta, stormProj, betaCh.ID)
		}
		stormAlpha, _, err := store.StormNotificationChannels(ctx, alpha.Slug)
		if err != nil || len(stormAlpha) != 0 {
			t.Fatalf("StormNotificationChannels(alpha)=%+v err=%v want empty", stormAlpha, err)
		}
	})
}

func TestListAlertEventsPaginationAndTieBreaking(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "Paged", "paged")
		if err != nil {
			t.Fatal(err)
		}
		ruleA, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: project.Slug, Name: "RuleA", Expression: "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}
		ruleB, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: project.Slug, Name: "RuleB", Expression: "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Seed rows with shared starts_at values (including fractional microseconds,
		// non-UTC timezone, and nanosecond input truncated to microseconds) to exercise
		// (starts_at DESC, id DESC) tie-breaking across page boundaries, plus mixed
		// statuses, inhibited flags, fingerprints, and rules.
		plus8 := time.FixedZone("UTC+8", 8*3600)
		t1 := time.Date(2026, 7, 17, 10, 0, 0, 0, time.UTC)
		t2 := time.Date(2026, 7, 17, 11, 0, 0, 123456789, time.UTC) // truncated to .123456
		t2Local := t2.In(plus8)                                     // same instant in non-UTC zone
		t3 := time.Date(2026, 7, 17, 12, 0, 0, 500000000, time.UTC)

		type seedSpec struct {
			ruleID    int
			fp        string
			status    string
			inhibited bool
			startsAt  time.Time
		}
		seeds := []seedSpec{
			{ruleA.ID, "fp-t1-a", "resolved", false, t1},
			{ruleA.ID, "fp-t1-b", "firing", true, t1},
			{ruleB.ID, "fp-t2-a", "firing", false, t2},
			{ruleB.ID, "fp-t2-b", "firing", false, t2Local},
			{ruleA.ID, "fp-shared", "resolved", false, t2},
			{ruleA.ID, "fp-t3-a", "firing", true, t3},
			{ruleB.ID, "fp-shared", "firing", false, t3},
		}
		created := make([]AlertEventView, 0, len(seeds))
		for _, spec := range seeds {
			ev, createErr := store.CreateAlertEvent(ctx, AlertEventCreate{
				RuleID:      spec.ruleID,
				Fingerprint: spec.fp,
				Status:      spec.status,
				Labels:      map[string]string{"fp": spec.fp},
				Annotations: map[string]string{},
				StartsAt:    spec.startsAt,
				Inhibited:   spec.inhibited,
			})
			if createErr != nil {
				t.Fatalf("seed %s: %v", spec.fp, createErr)
			}
			created = append(created, ev)
		}

		// Verify t2 nanosecond input and non-UTC input stored the exact same UTC microsecond instant.
		wantT2 := t2.UTC().Truncate(time.Microsecond)
		if !created[2].StartsAt.Equal(wantT2) || !created[3].StartsAt.Equal(wantT2) {
			t.Fatalf(
				"normalized starts_at mismatch: got %v and %v, want %v",
				created[2].StartsAt,
				created[3].StartsAt,
				wantT2,
			)
		}

		// Expected strict order: starts_at DESC, id DESC.
		// Within t3: created[6] (RuleB/fp-shared), created[5] (RuleA/fp-t3-a)
		// Within t2: created[4] (RuleA/fp-shared), created[3] (RuleB/fp-t2-b), created[2] (RuleB/fp-t2-a)
		// Within t1: created[1] (RuleA/fp-t1-b), created[0] (RuleA/fp-t1-a)
		wantIDs := []int{
			created[6].ID,
			created[5].ID,
			created[4].ID,
			created[3].ID,
			created[2].ID,
			created[1].ID,
			created[0].ID,
		}

		// Walk with page sizes 1, 2, 3 so page boundaries split the shared-timestamp groups.
		for _, pageSize := range []int{1, 2, 3} {
			var gotIDs []int
			seen := make(map[int]bool)
			var cursor *AlertEventCursor
			for page := 0; page < 20; page++ {
				batch, listErr := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
					Before: cursor,
					Limit:  pageSize,
				})
				if listErr != nil {
					t.Fatalf("pageSize=%d page=%d err=%v", pageSize, page, listErr)
				}
				if len(batch) > pageSize {
					t.Fatalf("pageSize=%d returned %d rows", pageSize, len(batch))
				}
				if len(batch) == 0 {
					break
				}
				for _, ev := range batch {
					if seen[ev.ID] {
						t.Fatalf("pageSize=%d duplicate event ID %d", pageSize, ev.ID)
					}
					seen[ev.ID] = true
					gotIDs = append(gotIDs, ev.ID)
				}
				last := batch[len(batch)-1]
				cursor = &AlertEventCursor{StartsAt: last.StartsAt, ID: last.ID}
			}
			if !reflect.DeepEqual(gotIDs, wantIDs) {
				t.Fatalf("pageSize=%d gotIDs=%v want=%v", pageSize, gotIDs, wantIDs)
			}
		}

		// Filter composition (status=firing, inhibited=false) with keyset pagination.
		inhibitedFalse := false
		page1, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Status: "firing", Inhibited: &inhibitedFalse, Limit: 2,
		})
		if err != nil || len(page1) != 2 || page1[0].ID != created[6].ID || page1[1].ID != created[3].ID {
			t.Fatalf("filtered page1=%#v err=%v", page1, err)
		}
		page2, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Status:    "firing",
			Inhibited: &inhibitedFalse,
			Before:    &AlertEventCursor{StartsAt: page1[1].StartsAt, ID: page1[1].ID},
			Limit:     2,
		})
		if err != nil || len(page2) != 1 || page2[0].ID != created[2].ID {
			t.Fatalf("filtered page2=%#v err=%v", page2, err)
		}

		// Exact-match fingerprint and rule filters (individually and combined).
		fpShared := "fp-shared"
		byFP, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Fingerprint: &fpShared,
		})
		if err != nil || len(byFP) != 2 || byFP[0].ID != created[6].ID || byFP[1].ID != created[4].ID {
			t.Fatalf("fingerprint filter=%#v err=%v", byFP, err)
		}
		ruleAName := "RuleA"
		byRule, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Rule: &ruleAName,
		})
		wantRuleAIDs := []int{created[5].ID, created[4].ID, created[1].ID, created[0].ID}
		if err != nil || len(byRule) != len(wantRuleAIDs) {
			t.Fatalf("rule filter len=%d want=%d err=%v", len(byRule), len(wantRuleAIDs), err)
		}
		for i, wantID := range wantRuleAIDs {
			if byRule[i].ID != wantID {
				t.Fatalf("rule filter[%d]=%d want=%d", i, byRule[i].ID, wantID)
			}
		}
		byBoth, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Fingerprint: &fpShared,
			Rule:        &ruleAName,
		})
		if err != nil || len(byBoth) != 1 || byBoth[0].ID != created[4].ID {
			t.Fatalf("fingerprint+rule filter=%#v err=%v", byBoth, err)
		}
		// Empty explicit optional filter values return an error.
		empty := "   "
		if _, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{Fingerprint: &empty}); err == nil {
			t.Fatal("expected error for blank Fingerprint filter")
		}
		if _, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{Rule: &empty}); err == nil {
			t.Fatal("expected error for blank Rule filter")
		}

		// Evaluation between two page fetches with >1 page of firing alerts must not
		// drop or duplicate rows when updated_at changes on every firing row.
		evalProject, err := store.CreateProject(ctx, "EvalPaged", "eval-paged")
		if err != nil {
			t.Fatal(err)
		}
		evalRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: evalProject.Slug, Name: "EvalRule", Expression: "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.HeartbeatAlertEngine(ctx, "paged-eval", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, evalRule.ID, "paged-eval", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		const firingTotal = 120
		evalBase := time.Date(2026, 7, 18, 8, 0, 0, 250123000, time.UTC)
		states := make([]AlertRuleState, 0, firingTotal)
		for i := range firingTotal {
			// Group into 4-way ties on starts_at (some in non-UTC) so ties cross page boundaries.
			ts := evalBase.Add(time.Duration(i/4) * time.Second)
			if i%2 == 1 {
				ts = ts.In(plus8)
			}
			firingSince := ts
			states = append(states, AlertRuleState{
				RuleID:          evalRule.ID,
				Fingerprint:     fmt.Sprintf("eval-fp-%03d", i),
				Status:          "firing",
				FiringSince:     &firingSince,
				LastEvaluatedAt: evalBase.Add(time.Minute),
				Labels:          map[string]string{"alertname": "EvalRule", "idx": fmt.Sprintf("%d", i)},
				Annotations:     map[string]string{},
			})
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID: evalRule.ID, MemberID: "paged-eval", LeaseEpoch: lease.Epoch, States: states,
		}); err != nil {
			t.Fatal(err)
		}

		evalPage1, err := store.ListAlertEvents(ctx, evalProject.Slug, AlertEventListOptions{
			Status: "firing",
			Limit:  50,
		})
		if err != nil || len(evalPage1) != 50 {
			t.Fatalf("evalPage1 len=%d want=50 err=%v", len(evalPage1), err)
		}

		// Run a second evaluation touching every firing event (updating updated_at)
		// before fetching pages 2 and 3.
		secondEvalAt := evalBase.Add(5 * time.Minute)
		reEvalStates := make([]AlertRuleState, len(states))
		for i, st := range states {
			st.LastEvaluatedAt = secondEvalAt
			reEvalStates[i] = st
		}
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID: evalRule.ID, MemberID: "paged-eval", LeaseEpoch: lease.Epoch, States: reEvalStates,
		}); err != nil {
			t.Fatal(err)
		}

		seenFPs := make(map[string]bool, firingTotal)
		for _, ev := range evalPage1 {
			if seenFPs[ev.Fingerprint] {
				t.Fatalf("duplicate fingerprint %s on page 1", ev.Fingerprint)
			}
			seenFPs[ev.Fingerprint] = true
		}
		cursor := &AlertEventCursor{
			StartsAt: evalPage1[len(evalPage1)-1].StartsAt,
			ID:       evalPage1[len(evalPage1)-1].ID,
		}
		for pageNum := 2; pageNum <= 10; pageNum++ {
			batch, listErr := store.ListAlertEvents(ctx, evalProject.Slug, AlertEventListOptions{
				Status: "firing",
				Before: cursor,
				Limit:  50,
			})
			if listErr != nil {
				t.Fatalf("eval page %d err=%v", pageNum, listErr)
			}
			if len(batch) == 0 {
				break
			}
			for _, ev := range batch {
				if seenFPs[ev.Fingerprint] {
					t.Fatalf("duplicate fingerprint %s on page %d after re-evaluation", ev.Fingerprint, pageNum)
				}
				seenFPs[ev.Fingerprint] = true
			}
			last := batch[len(batch)-1]
			cursor = &AlertEventCursor{StartsAt: last.StartsAt, ID: last.ID}
		}
		if len(seenFPs) != firingTotal {
			t.Fatalf("walked %d unique firing events across re-evaluation, want %d", len(seenFPs), firingTotal)
		}

		// Invalid cursor returns an error instead of silently ignoring it.
		if _, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Before: &AlertEventCursor{ID: 1},
		}); err == nil {
			t.Fatal("expected error for zero StartsAt cursor")
		}
		if _, err := store.ListAlertEvents(ctx, project.Slug, AlertEventListOptions{
			Before: &AlertEventCursor{StartsAt: t3, ID: 0},
		}); err == nil {
			t.Fatal("expected error for non-positive ID cursor")
		}

		// Default bound (100) and max clamp (500) on a project with > MaxAlertEventListLimit rows.
		bulkProject, err := store.CreateProject(ctx, "BulkAlerts", "bulk-alerts")
		if err != nil {
			t.Fatal(err)
		}
		bulkRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: bulkProject.Slug, Name: "BulkRule", Expression: "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}
		const bulkCount = MaxAlertEventListLimit + 5
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range bulkCount {
			ts := normalizeAlertEventTimestamp(t1.Add(time.Duration(i) * time.Second))
			if _, err := tx.ExecContext(
				ctx,
				bind(
					store.dialect,
					`INSERT INTO alert_events(fingerprint, status, labels, annotations, starts_at, inhibited, updated_at, rule_id)
					 VALUES (?, 'firing', '{}', '{}', ?, FALSE, ?, ?)`,
				),
				fmt.Sprintf("bulk-fp-%03d", i),
				ts,
				ts,
				bulkRule.ID,
			); err != nil {
				_ = tx.Rollback()
				t.Fatalf("seed bulk %d: %v", i, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		defaultPage, err := store.ListAlertEvents(ctx, bulkProject.Slug, AlertEventListOptions{})
		if err != nil || len(defaultPage) != DefaultAlertEventListLimit {
			t.Fatalf("default page len=%d want=%d err=%v", len(defaultPage), DefaultAlertEventListLimit, err)
		}
		clampedPage, err := store.ListAlertEvents(ctx, bulkProject.Slug, AlertEventListOptions{
			Limit: MaxAlertEventListLimit + 100,
		})
		if err != nil || len(clampedPage) != MaxAlertEventListLimit {
			t.Fatalf("clamped page len=%d want=%d err=%v", len(clampedPage), MaxAlertEventListLimit, err)
		}
		// Deep-link filter still finds the oldest event past 500 newer rows.
		oldestFP := "bulk-fp-000"
		foundOldest, err := store.ListAlertEvents(ctx, bulkProject.Slug, AlertEventListOptions{
			Fingerprint: &oldestFP,
			Limit:       51,
		})
		if err != nil || len(foundOldest) != 1 || foundOldest[0].Fingerprint != oldestFP {
			t.Fatalf("deep-link fingerprint past 500 rows=%#v err=%v", foundOldest, err)
		}
	})
}

func TestListAlertEventsOrderIndependentOfIDAndUpdatedAt(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		proj, err := store.CreateProject(ctx, "OrderGuard", "order-guard")
		if err != nil {
			t.Fatal(err)
		}
		rule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: proj.Slug,
			Name:        "OrderRule",
			Expression:  "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Seed starts_at in an order that deliberately disagrees with both id order
		// and updated_at order, including tied starts_at timestamps.
		base := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
		t1 := base.Add(1 * time.Minute)
		t2 := base.Add(2 * time.Minute)
		t3 := base.Add(3 * time.Minute)
		t4 := base.Add(4 * time.Minute)

		type seed struct {
			fp        string
			startsAt  time.Time
			updatedAt time.Time
		}
		// Insertion order assigns monotonically increasing IDs 0..5, while updated_at
		// runs opposite to starts_at so starts_at DESC, updated_at DESC, and id DESC
		// all produce three distinct orders.
		seeds := []seed{
			{"fp-s3-lowid", t3, base.Add(10 * time.Minute)},
			{"fp-s1-lowid", t1, base.Add(60 * time.Minute)},
			{"fp-s2-lowid", t2, base.Add(40 * time.Minute)},
			{"fp-s2-highid", t2, base.Add(30 * time.Minute)},
			{"fp-s4-newest", t4, base.Add(20 * time.Minute)},
			{"fp-s1-highid", t1, base.Add(50 * time.Minute)},
		}
		created := make(map[string]AlertEventView, len(seeds))
		for _, s := range seeds {
			upd := s.updatedAt
			ev, createErr := store.CreateAlertEvent(ctx, AlertEventCreate{
				RuleID:      rule.ID,
				Fingerprint: s.fp,
				Status:      "firing",
				Labels:      map[string]string{"alertname": rule.Name, "fp": s.fp},
				Annotations: map[string]string{},
				StartsAt:    s.startsAt,
				UpdatedAt:   &upd,
			})
			if createErr != nil {
				t.Fatalf("seed %s: %v", s.fp, createErr)
			}
			created[s.fp] = ev
		}

		wantFPs := []string{
			"fp-s4-newest", // t4
			"fp-s3-lowid",  // t3
			"fp-s2-highid", // t2, higher id
			"fp-s2-lowid",  // t2, lower id
			"fp-s1-highid", // t1, higher id
			"fp-s1-lowid",  // t1, lower id
		}

		// Page 1 (limit 2): must be the two newest by starts_at, regardless of id/updated_at.
		page1, err := store.ListAlertEvents(ctx, proj.Slug, AlertEventListOptions{Limit: 2})
		if err != nil {
			t.Fatalf("page1: %v", err)
		}
		if len(page1) != 2 || page1[0].Fingerprint != wantFPs[0] || page1[1].Fingerprint != wantFPs[1] {
			t.Fatalf("page1=%v want=%v", []string{page1[0].Fingerprint, page1[1].Fingerprint}, wantFPs[:2])
		}

		// Re-evaluate ONLY a subset of rows between page 1 and page 2: advance
		// updated_at on the oldest-starts_at row and one middle row via the real
		// native evaluation commit path so updated_at ordering shifts across pages.
		if _, err := store.HeartbeatAlertEngine(ctx, "order-engine", time.Minute); err != nil {
			t.Fatal(err)
		}
		lease, err := store.AcquireAlertRuleLease(ctx, rule.ID, "order-engine", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		reEvalAt := base.Add(2 * time.Hour)
		s1LowStart := created["fp-s1-lowid"].StartsAt
		s2LowStart := created["fp-s2-lowid"].StartsAt
		if err := store.CommitNativeAlertEvaluation(ctx, NativeAlertEvaluation{
			RuleID:     rule.ID,
			MemberID:   "order-engine",
			LeaseEpoch: lease.Epoch,
			States: []AlertRuleState{
				{
					RuleID:          rule.ID,
					Fingerprint:     "fp-s1-lowid",
					Status:          "firing",
					FiringSince:     &s1LowStart,
					LastEvaluatedAt: reEvalAt,
					Labels:          map[string]string{"alertname": rule.Name, "fp": "fp-s1-lowid"},
					Annotations:     map[string]string{},
				},
				{
					RuleID:          rule.ID,
					Fingerprint:     "fp-s2-lowid",
					Status:          "firing",
					FiringSince:     &s2LowStart,
					LastEvaluatedAt: reEvalAt,
					Labels:          map[string]string{"alertname": rule.Name, "fp": "fp-s2-lowid"},
					Annotations:     map[string]string{},
				},
			},
		}); err != nil {
			t.Fatalf("partial re-evaluation: %v", err)
		}

		// Walk remaining pages with page size 2; exact starts_at DESC, id DESC order
		// must be preserved with no duplicates or skips.
		gotFPs := []string{page1[0].Fingerprint, page1[1].Fingerprint}
		cursor := &AlertEventCursor{StartsAt: page1[1].StartsAt, ID: page1[1].ID}
		for pageNum := 2; pageNum <= 5; pageNum++ {
			batch, listErr := store.ListAlertEvents(ctx, proj.Slug, AlertEventListOptions{
				Before: cursor,
				Limit:  2,
			})
			if listErr != nil {
				t.Fatalf("page %d: %v", pageNum, listErr)
			}
			if len(batch) == 0 {
				break
			}
			for _, ev := range batch {
				gotFPs = append(gotFPs, ev.Fingerprint)
			}
			last := batch[len(batch)-1]
			cursor = &AlertEventCursor{StartsAt: last.StartsAt, ID: last.ID}
		}
		if !reflect.DeepEqual(gotFPs, wantFPs) {
			t.Fatalf("walked order after partial re-eval = %v, want %v", gotFPs, wantFPs)
		}
	})
}

func TestListAlertEventsCrossProjectIsolationWithIdenticalRuleAndFingerprint(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		alpha, err := store.CreateProject(ctx, "ScopeAlpha", "scope-alpha")
		if err != nil {
			t.Fatal(err)
		}
		beta, err := store.CreateProject(ctx, "ScopeBeta", "scope-beta")
		if err != nil {
			t.Fatal(err)
		}
		alphaSharedRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: alpha.Slug,
			Name:        "SharedRule",
			Expression:  "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}
		alphaOnlyRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: alpha.Slug,
			Name:        "AlphaOnly",
			Expression:  "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}
		betaSharedRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: beta.Slug,
			Name:        "SharedRule",
			Expression:  "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}
		betaOnlyRule, err := store.CreateAlertRule(ctx, AlertRuleCreate{
			ProjectSlug: beta.Slug,
			Name:        "BetaOnly",
			Expression:  "up == 0",
		})
		if err != nil {
			t.Fatal(err)
		}

		t0 := time.Date(2026, 7, 21, 10, 0, 0, 0, time.UTC)
		alphaSharedEv, err := store.CreateAlertEvent(ctx, AlertEventCreate{
			RuleID: alphaSharedRule.ID, Fingerprint: "shared-fp", Status: "firing",
			Labels: map[string]string{"proj": "alpha"}, Annotations: map[string]string{}, StartsAt: t0,
		})
		if err != nil {
			t.Fatal(err)
		}
		alphaOnlyEv, err := store.CreateAlertEvent(ctx, AlertEventCreate{
			RuleID: alphaOnlyRule.ID, Fingerprint: "shared-fp", Status: "firing",
			Labels: map[string]string{"proj": "alpha"}, Annotations: map[string]string{}, StartsAt: t0.Add(time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		betaSharedEv, err := store.CreateAlertEvent(ctx, AlertEventCreate{
			RuleID:      betaSharedRule.ID,
			Fingerprint: "shared-fp",
			Status:      "firing",
			Labels: map[string]string{
				"proj": "beta",
			},
			Annotations: map[string]string{},
			StartsAt:    t0.Add(2 * time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		betaOnlyEv, err := store.CreateAlertEvent(ctx, AlertEventCreate{
			RuleID:      betaOnlyRule.ID,
			Fingerprint: "shared-fp",
			Status:      "firing",
			Labels: map[string]string{
				"proj": "beta",
			},
			Annotations: map[string]string{},
			StartsAt:    t0.Add(3 * time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}

		idsOf := func(events []AlertEventView) []int {
			out := make([]int, len(events))
			for i, ev := range events {
				out[i] = ev.ID
			}
			return out
		}
		sharedRule := "SharedRule"
		sharedFP := "shared-fp"
		betaOnlyName := "BetaOnly"

		// Unfiltered stays strictly scoped to each project.
		gotAlpha, err := store.ListAlertEvents(ctx, alpha.Slug, AlertEventListOptions{})
		if err != nil || !reflect.DeepEqual(idsOf(gotAlpha), []int{alphaOnlyEv.ID, alphaSharedEv.ID}) {
			t.Fatalf("alpha unfiltered=%v err=%v want=[%d %d]", idsOf(gotAlpha), err, alphaOnlyEv.ID, alphaSharedEv.ID)
		}
		gotBeta, err := store.ListAlertEvents(ctx, beta.Slug, AlertEventListOptions{})
		if err != nil || !reflect.DeepEqual(idsOf(gotBeta), []int{betaOnlyEv.ID, betaSharedEv.ID}) {
			t.Fatalf("beta unfiltered=%v err=%v want=[%d %d]", idsOf(gotBeta), err, betaOnlyEv.ID, betaSharedEv.ID)
		}

		// Rule filter must narrow within the project, never leak another project's rule of the same name.
		gotAlphaRule, err := store.ListAlertEvents(ctx, alpha.Slug, AlertEventListOptions{Rule: &sharedRule})
		if err != nil || !reflect.DeepEqual(idsOf(gotAlphaRule), []int{alphaSharedEv.ID}) {
			t.Fatalf("alpha rule=SharedRule got=%v err=%v want=[%d]", idsOf(gotAlphaRule), err, alphaSharedEv.ID)
		}
		gotBetaRule, err := store.ListAlertEvents(ctx, beta.Slug, AlertEventListOptions{Rule: &sharedRule})
		if err != nil || !reflect.DeepEqual(idsOf(gotBetaRule), []int{betaSharedEv.ID}) {
			t.Fatalf("beta rule=SharedRule got=%v err=%v want=[%d]", idsOf(gotBetaRule), err, betaSharedEv.ID)
		}
		gotAlphaForeignRule, err := store.ListAlertEvents(ctx, alpha.Slug, AlertEventListOptions{Rule: &betaOnlyName})
		if err != nil || len(gotAlphaForeignRule) != 0 {
			t.Fatalf("alpha rule=BetaOnly got=%v err=%v want=[]", idsOf(gotAlphaForeignRule), err)
		}

		// Fingerprint filter must never leak another project's identical fingerprint.
		gotAlphaFP, err := store.ListAlertEvents(ctx, alpha.Slug, AlertEventListOptions{Fingerprint: &sharedFP})
		if err != nil || !reflect.DeepEqual(idsOf(gotAlphaFP), []int{alphaOnlyEv.ID, alphaSharedEv.ID}) {
			t.Fatalf(
				"alpha fp=shared-fp got=%v err=%v want=[%d %d]",
				idsOf(gotAlphaFP),
				err,
				alphaOnlyEv.ID,
				alphaSharedEv.ID,
			)
		}
		gotBetaFP, err := store.ListAlertEvents(ctx, beta.Slug, AlertEventListOptions{Fingerprint: &sharedFP})
		if err != nil || !reflect.DeepEqual(idsOf(gotBetaFP), []int{betaOnlyEv.ID, betaSharedEv.ID}) {
			t.Fatalf(
				"beta fp=shared-fp got=%v err=%v want=[%d %d]",
				idsOf(gotBetaFP),
				err,
				betaOnlyEv.ID,
				betaSharedEv.ID,
			)
		}

		// Combined rule + fingerprint filter stays project-scoped.
		gotAlphaBoth, err := store.ListAlertEvents(ctx, alpha.Slug, AlertEventListOptions{
			Rule:        &sharedRule,
			Fingerprint: &sharedFP,
		})
		if err != nil || !reflect.DeepEqual(idsOf(gotAlphaBoth), []int{alphaSharedEv.ID}) {
			t.Fatalf("alpha rule+fp got=%v err=%v want=[%d]", idsOf(gotAlphaBoth), err, alphaSharedEv.ID)
		}
	})
}
