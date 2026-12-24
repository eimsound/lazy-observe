package meta

import (
	"errors"
	"testing"
	"time"
)

func TestProjectAIConfig(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		for _, id := range []int{0, -1, 123456} {
			_, readErr := s.GetProjectAIConfig(ctx, id)
			_, writeErr := s.UpsertProjectAIConfig(ctx, DefaultProjectAIConfig(id))
			for _, err := range []error{readErr, writeErr} {
				var missing *NotFoundError
				if err == nil || (id > 0 && (!errors.As(err, &missing) || missing.Label != "project")) ||
					(id <= 0 && IsNotFound(err)) {
					t.Fatalf("id=%d err=%v", id, err)
				}
			}
		}
		p, err := s.CreateProject(ctx, "AI project", "ai-project")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := s.GetProjectAIConfig(ctx, p.ID)
		if err != nil || cfg != (ProjectAIConfig{ProjectID: p.ID, AutomaticDailyLimit: 20}) {
			t.Fatal(cfg, err)
		}
		for _, limit := range []int64{-1, 0, 10001} {
			cfg.AutomaticDailyLimit = limit
			if _, err := s.UpsertProjectAIConfig(ctx, cfg); err == nil {
				t.Fatalf("accepted %d", limit)
			}
		}
		for _, limit := range []int64{1, 10000} {
			cfg.AutomaticDailyLimit = limit
			cfg.AutomaticIssueAnalysisEnabled = limit == 1
			cfg.NotifyOnAutomaticAnalysis = limit == 10000
			cfg.UpdatedBy = "admin"
			if limit == 10000 {
				cfg.UpdatedAt = time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.FixedZone("east", 8*3600))
				cfg.UpdatedBy = "admin2"
			}
			saved, err := s.UpsertProjectAIConfig(ctx, cfg)
			if err != nil || saved.UpdatedAt.IsZero() || saved.UpdatedAt.Location() != time.UTC ||
				saved.UpdatedAt.Nanosecond()%1000 != 0 {
				t.Fatal(saved, err)
			}
			if cfg.UpdatedAt.IsZero() {
				cfg.UpdatedAt = saved.UpdatedAt
			}
			cfg.UpdatedAt = cfg.UpdatedAt.UTC().Truncate(time.Microsecond)
			got, err := s.GetProjectAIConfig(ctx, p.ID)
			if err != nil || got != cfg || saved != cfg {
				t.Fatalf("got=%+v saved=%+v want=%+v err=%v", got, saved, cfg, err)
			}
		}
		if err := s.DeleteProject(ctx, p.ID); err != nil {
			t.Fatal(err)
		}
		if n, err := s.client.ProjectAIConfig.Query().Count(ctx); err != nil || n != 0 {
			t.Fatalf("after delete rows=%d err=%v", n, err)
		}
	})
}
