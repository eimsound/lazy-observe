package meta

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAISettingsSingleRowUpsert(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()

		if _, ok, err := store.GetAISettings(ctx); err != nil {
			t.Fatalf("GetAISettings on fresh store: %v", err)
		} else if ok {
			t.Fatal("fresh store reports AI settings present")
		}

		first := AISettings{
			Enabled:          true,
			Provider:         "deepseek",
			BaseURL:          "https://api.deepseek.com",
			Model:            "deepseek-chat",
			APIKeyCiphertext: "sealed-key-1",
			MaxTokens:        2048,
			UpdatedAt:        time.Now().UTC().Truncate(time.Microsecond),
			UpdatedBy:        "admin",
		}
		if err := store.UpsertAISettings(ctx, first); err != nil {
			t.Fatalf("first UpsertAISettings: %v", err)
		}
		got, ok, err := store.GetAISettings(ctx)
		if err != nil {
			t.Fatalf("GetAISettings after upsert: %v", err)
		}
		if !ok || !equalAISettings(got, first) {
			t.Fatalf("stored settings = %#v ok=%v want %#v", got, ok, first)
		}

		second := AISettings{
			Enabled:          false,
			Provider:         "openai",
			Model:            "gpt-4o-mini",
			APIKeyCiphertext: "sealed-key-2",
			MaxTokens:        1024,
			UpdatedAt:        first.UpdatedAt.Add(time.Minute),
			UpdatedBy:        "admin",
		}
		if err := store.UpsertAISettings(ctx, second); err != nil {
			t.Fatalf("second UpsertAISettings: %v", err)
		}
		got, ok, err = store.GetAISettings(ctx)
		if err != nil {
			t.Fatalf("GetAISettings after second upsert: %v", err)
		}
		if !ok || !equalAISettings(got, second) {
			t.Fatalf("settings after second upsert = %#v ok=%v want %#v", got, ok, second)
		}

		count, err := store.client.AISetting.Query().Count(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("ai_settings row count = %d, want 1", count)
		}
	})
}

func equalAISettings(got, want AISettings) bool {
	gotAt, wantAt := got.UpdatedAt, want.UpdatedAt
	got.UpdatedAt, want.UpdatedAt = time.Time{}, time.Time{}
	want.IssueAnalysisContextBudgetBytes = 24576
	want.IssueAnalysisConnectTimeoutSeconds = 3
	want.IssueAnalysisTotalTimeoutSeconds = 300
	want.ProviderSettings = map[string]any{}
	return reflect.DeepEqual(got, want) && gotAt.Equal(wantAt)
}

func TestAISettingsCompareAndSwapConcurrency(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		base := AISettings{
			Enabled:          true,
			Provider:         "openai",
			Model:            "gpt-4o",
			APIKeyCiphertext: "cipher-0",
			MaxTokens:        1024,
			UpdatedAt:        time.Now().UTC().Truncate(time.Microsecond),
			UpdatedBy:        "admin-0",
		}
		// Initial insert CAS with expected=nil succeeds once, then conflicts.
		ok, err := store.CompareAndSwapAISettings(ctx, nil, base)
		if err != nil || !ok {
			t.Fatalf("initial CAS ok=%v err=%v", ok, err)
		}
		ok, err = store.CompareAndSwapAISettings(ctx, nil, base)
		if err != nil || ok {
			t.Fatalf("duplicate initial CAS ok=%v err=%v, want false/nil", ok, err)
		}

		current, exists, err := store.GetAISettings(ctx)
		if err != nil || !exists {
			t.Fatalf("GetAISettings exists=%v err=%v", exists, err)
		}

		// Concurrent CAS against the same snapshot: exactly one writer wins.
		const workers = 8
		var wins atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				expected := current
				next := current
				next.MaxTokens = 2000 + idx
				next.UpdatedBy = "admin"
				swapped, casErr := store.CompareAndSwapAISettings(ctx, &expected, next)
				if casErr != nil {
					errs <- casErr
					return
				}
				if swapped {
					wins.Add(1)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for casErr := range errs {
			t.Fatalf("concurrent CAS error: %v", casErr)
		}
		if wins.Load() != 1 {
			t.Fatalf("concurrent CAS winners = %d, want 1", wins.Load())
		}
	})
}

func TestAISettingsPolicyCAS(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		cfg := DefaultAISettings()
		if cfg.IssueAnalysisRetryCount != 1 || cfg.IssueAnalysisContextBudgetBytes != 24576 ||
			cfg.IssueAnalysisConnectTimeoutSeconds != 3 || cfg.IssueAnalysisTotalTimeoutSeconds != 300 ||
			cfg.IssueAnalysisMaxOutputTokens != nil || cfg.IssueAnalysisHistoryRetentionDays != nil || cfg.ProviderSettings == nil || len(cfg.ProviderSettings) != 0 {
			t.Fatal(cfg)
		}
		cfg.Provider = "deepseek"
		cfg.IssueAnalysisRetryCount = 5
		cfg.IssueAnalysisContextBudgetBytes = 1048576
		cfg.IssueAnalysisHistoryRetentionDays = new(365)
		cfg.IssueAnalysisMaxOutputTokens = new(int64(1000000))
		cfg.IssueAnalysisConnectTimeoutSeconds = 60
		cfg.IssueAnalysisTotalTimeoutSeconds = 3600
		cfg.ProviderSettings = map[string]any{"thinking.type": "disabled", "reasoning_effort": "low"}
		cfg.UpdatedAt = time.Now().UTC().Truncate(time.Microsecond)
		if err := s.UpsertAISettings(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.GetAISettings(ctx)
		if err != nil || !ok || !reflect.DeepEqual(cfg, got) {
			t.Fatalf("get %+v %v", got, err)
		}
		for _, change := range []func(*AISettings){
			func(c *AISettings) { c.IssueAnalysisRetryCount-- },
			func(c *AISettings) { c.IssueAnalysisContextBudgetBytes-- },
			func(c *AISettings) { *c.IssueAnalysisHistoryRetentionDays-- },
			func(c *AISettings) { c.IssueAnalysisMaxOutputTokens = nil },
			func(c *AISettings) { c.IssueAnalysisConnectTimeoutSeconds-- },
			func(c *AISettings) { c.IssueAnalysisTotalTimeoutSeconds-- },
			func(c *AISettings) { c.ProviderSettings["reasoning_effort"] = "max" },
		} {
			stale, _, err := s.GetAISettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			change(&stale)
			if swapped, err := s.CompareAndSwapAISettings(ctx, &stale, cfg); err != nil || swapped {
				t.Fatalf("stale %+v: %v %v", stale, swapped, err)
			}
		}
		if !reflect.DeepEqual(got, cfg) {
			t.Fatal("aliased settings")
		}
		next := AISettings{Provider: "openai"}
		if swapped, err := s.CompareAndSwapAISettings(ctx, &cfg, next); err != nil || !swapped {
			t.Fatal(swapped, err)
		}
		if next.ProviderSettings != nil || next.IssueAnalysisContextBudgetBytes != 0 {
			t.Fatal("mutated input")
		}
		updated, _, err := s.GetAISettings(ctx)
		if err != nil || !updated.UpdatedAt.After(cfg.UpdatedAt) {
			t.Fatal(updated, err)
		}
		next.UpdatedAt = updated.UpdatedAt
		if !equalAISettings(updated, next) {
			t.Fatal(updated)
		}
	})
}

func TestAISettingsPolicyValidation(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		min := AISettings{
			Provider:                          "deepseek",
			IssueAnalysisContextBudgetBytes:   4096,
			IssueAnalysisHistoryRetentionDays: new(1),
			IssueAnalysisMaxOutputTokens: new(
				int64(1024),
			),
			IssueAnalysisConnectTimeoutSeconds: 1,
			IssueAnalysisTotalTimeoutSeconds:   30,
		}
		if ok, err := s.CompareAndSwapAISettings(ctx, nil, min); err != nil || !ok {
			t.Fatal(ok, err)
		}
		current, _, err := s.GetAISettings(ctx)
		if err != nil || current.IssueAnalysisRetryCount != 0 || *current.IssueAnalysisMaxOutputTokens != 1024 ||
			*current.IssueAnalysisHistoryRetentionDays != 1 || current.IssueAnalysisContextBudgetBytes != 4096 ||
			current.IssueAnalysisConnectTimeoutSeconds != 1 || current.IssueAnalysisTotalTimeoutSeconds != 30 {
			t.Fatal(current, err)
		}
		for _, invalid := range []AISettings{
			{IssueAnalysisRetryCount: -1}, {IssueAnalysisRetryCount: 6},
			{IssueAnalysisContextBudgetBytes: -1}, {IssueAnalysisContextBudgetBytes: 4095}, {IssueAnalysisContextBudgetBytes: 1048577},
			{IssueAnalysisHistoryRetentionDays: new(0)}, {IssueAnalysisHistoryRetentionDays: new(366)},
			{IssueAnalysisMaxOutputTokens: new(int64(1023))}, {IssueAnalysisMaxOutputTokens: new(int64(1000001))},
			{IssueAnalysisConnectTimeoutSeconds: -1}, {IssueAnalysisConnectTimeoutSeconds: 61},
			{IssueAnalysisTotalTimeoutSeconds: -1}, {IssueAnalysisTotalTimeoutSeconds: 29}, {IssueAnalysisTotalTimeoutSeconds: 3601},
			{Provider: "deepseek", ProviderSettings: map[string]any{"stream": true}},
		} {
			if err := s.UpsertAISettings(ctx, invalid); err == nil {
				t.Errorf("upsert accepted %+v", invalid)
			}
			if ok, err := s.CompareAndSwapAISettings(ctx, &current, invalid); err == nil || ok {
				t.Errorf("CAS accepted %+v", invalid)
			}
		}
	})
}
