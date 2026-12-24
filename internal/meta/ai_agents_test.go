package meta

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAIAgentTokenLifecycle(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		if list, err := s.ListAIAgentTokens(ctx); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty list: %v %v", list, err)
		}
		for _, bad := range []string{" ", "\x00", "a\tb", "\nabc", "abc\x7f", "\xff"} {
			for _, pair := range [][2]string{{bad, "admin"}, {"name", bad}} {
				if _, _, err := s.CreateAIAgentToken(ctx, pair[0], pair[1]); !errors.Is(err, ErrIssueAIInvalidInput) {
					t.Fatalf("invalid %q: %v", pair, err)
				}
			}
		}
		for _, pair := range [][2]string{{strings.Repeat("名", 129), "admin"}, {"name", strings.Repeat("é", 128)}} {
			if _, _, err := s.CreateAIAgentToken(ctx, pair[0], pair[1]); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("oversize input: %v", err)
			}
		}
		rev, err := s.AuthRevision(ctx)
		if err != nil {
			t.Fatal(err)
		}
		name := strings.Repeat("名", 128)
		info, value, err := s.CreateAIAgentToken(ctx, " "+name+" ", " admin ")
		if err != nil || !strings.HasPrefix(value, "loa_") || len(value) < 12 || info.Prefix != value[:12] ||
			info.Name != name ||
			info.CreatedBy != "admin" ||
			info.Revoked ||
			info.LastUsedAt != nil {
			t.Fatalf("create: %+v %v", info, err)
		}
		row, err := s.client.AIAgentToken.Get(ctx, info.ID)
		if err != nil || row.TokenHash != fmt.Sprintf("%x", sha256.Sum256([]byte(value))) {
			t.Fatalf("digest mismatch: %v", err)
		}
		if got, err := s.AuthRevision(ctx); err != nil || got != rev+1 {
			t.Fatalf("create revision %d: %v", got, err)
		}
		authenticate := func() time.Time {
			t.Helper()
			got, err := s.AuthenticateAIAgentToken(ctx, value)
			if err != nil || got.ID != info.ID {
				t.Fatalf("authenticate: %+v %v", got, err)
			}
			list, err := s.ListAIAgentTokens(ctx)
			if err != nil || len(list) != 1 || list[0].LastUsedAt == nil {
				t.Fatalf("usage: %+v %v", list, err)
			}
			return *list[0].LastUsedAt
		}
		first := authenticate()
		if !authenticate().Equal(first) {
			t.Fatal("usage not throttled")
		}
		if err := s.client.AIAgentToken.UpdateOneID(info.ID).
			SetLastUsedAt(first.Add(-2 * apiTokenLastUsedInterval)).
			Exec(ctx); err != nil {
			t.Fatal(err)
		}
		if authenticate().Before(first) {
			t.Fatal("stale usage not refreshed")
		}
		for _, id := range []int{0, info.ID + 1} {
			if err := s.RevokeAIAgentTokenByID(ctx, id); !IsNotFound(err) {
				t.Fatalf("unknown ID %d: %v", id, err)
			}
		}
		var revoked time.Time
		for i := range 2 {
			if err := s.RevokeAIAgentTokenByID(ctx, info.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AuthenticateAIAgentToken(ctx, value); !errors.Is(err, ErrInvalidAIAgentToken) {
				t.Fatalf("revoked: %v", err)
			}
			list, err := s.ListAIAgentTokens(ctx)
			if err != nil || len(list) != 1 || !list[0].Revoked || list[0].RevokedAt == nil ||
				(i > 0 && !list[0].RevokedAt.Equal(revoked)) {
				t.Fatalf("revocation: %+v %v", list, err)
			}
			revoked = *list[0].RevokedAt
		}
		if got, err := s.AuthRevision(ctx); err != nil || got != rev+3 {
			t.Fatalf("revoke revision %d: %v", got, err)
		}
		if _, err := new(Store).AuthenticateAIAgentToken(ctx, "lou_other"); !errors.Is(err, ErrInvalidAIAgentToken) {
			t.Fatalf("wrong prefix: %v", err)
		}
	})
}

func TestAIAgentHeartbeat(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		if list, err := s.ListAIAgents(ctx); err != nil || list == nil || len(list) != 0 {
			t.Fatalf("empty registry: %v %v", list, err)
		}
		start := time.Date(2035, 1, 2, 3, 4, 5, 123000000, time.UTC)
		now := start
		s.SetDatabaseClockForTest(func() time.Time { return now })
		input := RegisterAIAgentInput{
			InstanceID:      "one",
			Name:            "first",
			Mode:            AIAgentModeEmbedded,
			Version:         "1",
			ProtocolVersion: "v1",
			Concurrency:     1,
		}
		first, err := s.RegisterOrHeartbeatAIAgent(ctx, input)
		if err != nil || !first.Alive || first.TokenID != nil || first.RegisteredAt != start ||
			first.LastHeartbeatAt != start {
			t.Fatalf("registration: %+v %v", first, err)
		}

		token, _, err := s.CreateAIAgentToken(ctx, "runner", "admin")
		if err != nil {
			t.Fatal(err)
		}
		input.TokenID = &token.ID
		if _, err := s.RegisterOrHeartbeatAIAgent(ctx, input); !errors.Is(err, ErrIssueAIInvalidInput) {
			t.Fatalf("embedded token: %v", err)
		}
		input.Mode = AIAgentModeExternal
		input.Name = "new"
		input.Concurrency = 3
		input.Version = "2"
		input.ProtocolVersion = "v2"
		for range 5 {
			now = now.Add(30 * time.Second)
			got, err := s.RegisterOrHeartbeatAIAgent(ctx, input)
			if err != nil || got.ID != first.ID || got.RegisteredAt != start || got.LastHeartbeatAt != now ||
				got.Name != "new" ||
				got.Concurrency != 3 ||
				got.Version != "2" ||
				got.ProtocolVersion != "v2" ||
				got.Mode != input.Mode ||
				got.TokenID == nil ||
				*got.TokenID != token.ID ||
				!got.Alive {
				t.Fatalf("heartbeat: %+v %v", got, err)
			}
		}
		input.InstanceID = "two"
		second, err := s.RegisterOrHeartbeatAIAgent(ctx, input)
		if err != nil || second.ID != first.ID+1 {
			t.Fatalf("heartbeats consumed IDs: %d -> %d %v", first.ID, second.ID, err)
		}
		if err := s.client.AIAgentToken.DeleteOneID(token.ID).Exec(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(90 * time.Second)
		for _, want := range []bool{true, false} {
			list, err := s.ListAIAgents(ctx)
			if err != nil || len(list) != 2 || list[0].ID != first.ID || list[1].ID != second.ID ||
				list[0].TokenID != nil ||
				list[0].Alive != want ||
				list[1].Alive != want {
				t.Fatalf("registry at %v: %+v %v", now, list, err)
			}
			if live, err := s.HasLiveAIAgent(ctx); err != nil || live != want {
				t.Fatalf("live at %v: %v %v", now, live, err)
			}
			now = now.Add(time.Millisecond)
		}
		input.TokenID = nil
		if _, err := s.RegisterOrHeartbeatAIAgent(ctx, input); err != nil {
			t.Fatal(err)
		}
		list, err := s.ListAIAgents(ctx)
		if err != nil || len(list) != 2 || list[0].ID != second.ID || !list[0].Alive || list[1].Alive {
			t.Fatalf("heartbeat order: %+v %v", list, err)
		}
	})
}

func TestAIAgentConcurrentRegistration(t *testing.T) {
	forEachDialect(t, func(t *testing.T, s *Store) {
		ctx := t.Context()
		input := RegisterAIAgentInput{
			InstanceID:      "shared",
			Name:            "test",
			Mode:            AIAgentModeExternal,
			Version:         "1",
			ProtocolVersion: "1",
			Concurrency:     1,
		}
		for _, change := range []func(*RegisterAIAgentInput){
			func(i *RegisterAIAgentInput) { i.TokenID = new(int) },
			func(i *RegisterAIAgentInput) { i.InstanceID = " " },
			func(i *RegisterAIAgentInput) { i.InstanceID = strings.Repeat("é", 128) },
			func(i *RegisterAIAgentInput) { i.Name = strings.Repeat("x", 256) },
			func(i *RegisterAIAgentInput) { i.Name = "\xff" },
			func(i *RegisterAIAgentInput) { i.Name = "a\x00" },
			func(i *RegisterAIAgentInput) { i.Mode = "other" },
			func(i *RegisterAIAgentInput) { i.Version = strings.Repeat("x", 129) },
			func(i *RegisterAIAgentInput) { i.ProtocolVersion = strings.Repeat("x", 65) },
			func(i *RegisterAIAgentInput) { i.ProtocolVersion = "a\n" },
			func(i *RegisterAIAgentInput) { i.Concurrency = 0 },
		} {
			bad := input
			change(&bad)
			if _, err := s.RegisterOrHeartbeatAIAgent(ctx, bad); !errors.Is(err, ErrIssueAIInvalidInput) {
				t.Fatalf("invalid %+v: %v", bad, err)
			}
		}
		start := make(chan struct{})
		results := make(chan error, 8)
		for range cap(results) {
			go func() {
				<-start
				_, err := s.RegisterOrHeartbeatAIAgent(ctx, input)
				results <- err
			}()
		}
		close(start)
		for range cap(results) {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
		if list, err := s.ListAIAgents(ctx); err != nil || len(list) != 1 || list[0].InstanceID != "shared" {
			t.Fatalf("registry: %+v %v", list, err)
		}
	})
}
