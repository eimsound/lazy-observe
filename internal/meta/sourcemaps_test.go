package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/eimsound/lazy-observe/internal/errortrack"
)

func TestReferencedSourceMapDigestsIncludesArtifactsAndPendingSnapshots(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "Maps", "maps")
		if err != nil {
			t.Fatal(err)
		}
		other, err := store.CreateProject(ctx, "Other", "other")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		live, pinned, foreign := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
		for _, artifact := range []struct {
			projectID       int
			release, digest string
		}{{project.ID, "live", live}, {project.ID, "pinned", pinned}, {other.ID, "live", foreign}} {
			if err := store.UpsertSourceMapArtifact(ctx, artifact.projectID, artifact.release, "app.js", 1,
				artifact.digest, now); err != nil {
				t.Fatal(err)
			}
		}
		payload := []byte(`{"event_id":"pinned"}`)
		if err := store.AcceptErrorEvents(ctx, []errortrack.InboxEntry{{
			ProjectID: project.ID, EventID: "pinned", Release: "pinned", CanonicalDigest: "pinned",
			Payload: payload, PayloadBytes: int64(len(payload)), OccurredAt: now, AcceptedAt: now,
		}}, errortrack.InboxCapacity{MaxItems: 10, MaxBytes: 1 << 20}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteSourceMapArtifacts(ctx, project.ID, "pinned"); err != nil {
			t.Fatal(err)
		}
		referenced, err := store.ReferencedSourceMapDigests(ctx, project.ID, []string{live, pinned, foreign})
		if err != nil {
			t.Fatal(err)
		}
		if !referenced[live] || !referenced[pinned] || referenced[foreign] || len(referenced) != 2 {
			t.Fatalf("referenced=%v", referenced)
		}
	})
}

func TestUpsertSourceMapArtifactsAtomicQuotaAndConcurrentUpsert(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "ConcurrentMaps", "concurrent-maps")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		// Concurrent upserts of the same filename must not fail with unique violation.
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				digest := strings.Repeat(fmt.Sprintf("%x", i), 64)
				errs <- store.UpsertSourceMapArtifacts(ctx, project.ID, "r-same", []SourceMapArtifactInput{{
					Filename: "app.min.js", Size: 100 + int64(i), SHA256: digest,
				}}, 10, 10000, now)
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent same-filename upsert failed: %v", err)
			}
		}

		// Concurrent quota race: 6 goroutines each uploading 1 file against maxFiles=3.
		quotaErrs := make(chan error, 6)
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				quotaErrs <- store.UpsertSourceMapArtifacts(ctx, project.ID, "r-quota", []SourceMapArtifactInput{{
					Filename: fmt.Sprintf("chunk-%d.js", i), Size: 50, SHA256: strings.Repeat("a", 64),
				}}, 3, 10000, now)
			}(i)
		}
		wg.Wait()
		close(quotaErrs)
		okCount, exceededCount := 0, 0
		for err := range quotaErrs {
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, ErrSourceMapQuotaExceeded):
				exceededCount++
			default:
				t.Fatalf("unexpected quota error: %v", err)
			}
		}
		if okCount != 3 || exceededCount != 3 {
			t.Fatalf("concurrent quota ok=%d exceeded=%d want 3 and 3", okCount, exceededCount)
		}
	})
}

func TestListSourceMapReleasesSQLPushdownAggregationAndLimit(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		p1, err := store.CreateProject(ctx, "ReleasesOne", "releases-one")
		if err != nil {
			t.Fatal(err)
		}
		p2, err := store.CreateProject(ctx, "ReleasesTwo", "releases-two")
		if err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
		// Release v1: 2 files, newest at base+1m, total size 300.
		if err := store.UpsertSourceMapArtifact(
			ctx, p1.ID, "v1", "a.js", 100, strings.Repeat("1", 64), base,
		); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertSourceMapArtifact(
			ctx, p1.ID, "v1", "b.js", 200, strings.Repeat("2", 64), base.Add(time.Minute),
		); err != nil {
			t.Fatal(err)
		}
		// Release v2: 1 file at base+3m, size 500.
		if err := store.UpsertSourceMapArtifact(
			ctx, p1.ID, "v2", "app.js", 500, strings.Repeat("3", 64), base.Add(3*time.Minute),
		); err != nil {
			t.Fatal(err)
		}
		// Release v3: 3 files, newest at base+2m, total size 60.
		for idx := range 3 {
			if err := store.UpsertSourceMapArtifact(
				ctx,
				p1.ID,
				"v3",
				fmt.Sprintf("chunk-%d.js", idx),
				20,
				strings.Repeat("4", 64),
				base.Add(2*time.Minute),
			); err != nil {
				t.Fatal(err)
			}
		}
		// Other project release must remain isolated.
		if err := store.UpsertSourceMapArtifact(
			ctx, p2.ID, "other-rel", "x.js", 999, strings.Repeat("5", 64), base.Add(10*time.Minute),
		); err != nil {
			t.Fatal(err)
		}

		all, err := store.ListSourceMapReleases(ctx, p1.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != 3 {
			t.Fatalf("len(all)=%d want 3: %#v", len(all), all)
		}
		if all[0].Release != "v2" || all[0].Files != 1 || all[0].Size != 500 ||
			!all[0].CreatedAt.Equal(base.Add(3*time.Minute)) {
			t.Fatalf("all[0]=%#v", all[0])
		}
		if all[1].Release != "v3" || all[1].Files != 3 || all[1].Size != 60 ||
			!all[1].CreatedAt.Equal(base.Add(2*time.Minute)) {
			t.Fatalf("all[1]=%#v", all[1])
		}
		if all[2].Release != "v1" || all[2].Files != 2 || all[2].Size != 300 ||
			!all[2].CreatedAt.Equal(base.Add(time.Minute)) {
			t.Fatalf("all[2]=%#v", all[2])
		}

		limited, err := store.ListSourceMapReleases(ctx, p1.ID, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(limited) != 2 || limited[0].Release != "v2" || limited[1].Release != "v3" {
			t.Fatalf("limited=%#v", limited)
		}
	})
}

func expireSourceMapPinsForTest(t *testing.T, store *Store, projectID int) {
	t.Helper()
	query := `UPDATE source_map_upload_pins SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute') WHERE project_id = ?`
	if store.dialect == dialect.Postgres {
		query = `UPDATE source_map_upload_pins SET expires_at = CURRENT_TIMESTAMP - INTERVAL '1 minute' WHERE project_id = $1`
	}
	if _, err := store.db.ExecContext(context.Background(), query, projectID); err != nil {
		t.Fatalf("expire source map upload pins: %v", err)
	}
}

func expireSourceMapSweepClaimsForTest(t *testing.T, store *Store, projectID int) {
	t.Helper()
	query := `UPDATE source_map_sweep_claims SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute') WHERE project_id = ?`
	if store.dialect == dialect.Postgres {
		query = `UPDATE source_map_sweep_claims SET expires_at = CURRENT_TIMESTAMP - INTERVAL '1 minute' WHERE project_id = $1`
	}
	if _, err := store.db.ExecContext(context.Background(), query, projectID); err != nil {
		t.Fatalf("expire source map sweep claims: %v", err)
	}
}

func TestSourceMapUploadPinsLifecycleAndSweepSerialization(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "PinnedMaps", "pinned-maps")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
		d1, d2, d3 := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)

		// 1. Active pin appears in ReferencedSourceMapDigests and hands off
		// atomically to source_map_artifacts on commit.
		token, err := store.PinSourceMapUploads(ctx, project.ID, []string{d1, d1}, 15*time.Minute)
		if err != nil || token == "" {
			t.Fatalf("PinSourceMapUploads token=%q err=%v", token, err)
		}
		refs, err := store.ReferencedSourceMapDigests(ctx, project.ID, []string{d1, d2})
		if err != nil || !refs[d1] || refs[d2] {
			t.Fatalf("active pin missing from references: refs=%v err=%v", refs, err)
		}
		if err := store.CommitPinnedSourceMapArtifacts(
			ctx,
			project.ID,
			"r1",
			token,
			[]SourceMapArtifactInput{{Filename: "a.js", Size: 10, SHA256: d1}},
			10,
			1000,
			now,
		); err != nil {
			t.Fatalf("CommitPinnedSourceMapArtifacts: %v", err)
		}
		// Reusing an already consumed pin must fail cleanly.
		if err := store.CommitPinnedSourceMapArtifacts(
			ctx,
			project.ID,
			"r1",
			token,
			[]SourceMapArtifactInput{{Filename: "a.js", Size: 10, SHA256: d1}},
			10,
			1000,
			now,
		); !errors.Is(err, ErrSourceMapUploadPinExpired) {
			t.Fatalf("reused pin err=%v want ErrSourceMapUploadPinExpired", err)
		}

		// 2. Expired pin must be rejected by CommitPinnedSourceMapArtifacts on
		// its own even before any janitor prune or sweep runs.
		unprunedExpiredToken, err := store.PinSourceMapUploads(ctx, project.ID, []string{d3}, 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		expireSourceMapPinsForTest(t, store, project.ID)
		if err := store.CommitPinnedSourceMapArtifacts(
			ctx,
			project.ID,
			"r-unpruned",
			unprunedExpiredToken,
			[]SourceMapArtifactInput{{Filename: "c.js", Size: 10, SHA256: d3}},
			10,
			1000,
			now,
		); !errors.Is(err, ErrSourceMapUploadPinExpired) {
			t.Fatalf("unpruned expired pin commit err=%v want ErrSourceMapUploadPinExpired", err)
		}
		if rows, err := store.SourceMapArtifacts(ctx, project.ID, "r-unpruned"); err != nil || len(rows) != 0 {
			t.Fatalf("unpruned expired pin persisted metadata: rows=%d err=%v", len(rows), err)
		}

		// 3. ClaimSourceMapOrphans ignores expired pins without pruning the
		// project under lock. A late commit must still fail.
		expiredToken, err := store.PinSourceMapUploads(ctx, project.ID, []string{d2}, 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		expireSourceMapPinsForTest(t, store, project.ID)
		claimTok, claimed, err := store.ClaimSourceMapOrphans(ctx, project.ID, []string{d1, d2}, 5*time.Minute)
		if err != nil {
			t.Fatalf("ClaimSourceMapOrphans: %v", err)
		}
		// d1 is referenced by release r1; d2's pin expired so only d2 is claimed.
		if claimTok == "" || len(claimed) != 1 || claimed[0] != d2 {
			t.Fatalf("ClaimSourceMapOrphans token=%q claimed=%v want [%s]", claimTok, claimed, d2)
		}
		if err := store.CommitPinnedSourceMapArtifacts(
			ctx,
			project.ID,
			"r2",
			expiredToken,
			[]SourceMapArtifactInput{{Filename: "b.js", Size: 10, SHA256: d2}},
			10,
			1000,
			now,
		); !errors.Is(err, ErrSourceMapSweepInProgress) && !errors.Is(err, ErrSourceMapUploadPinExpired) {
			t.Fatalf("late commit after expiry err=%v want sweep/expired error", err)
		}

		// 4. Active sweep claim does NOT hold the project lock (unrelated digest
		// pins succeed immediately), while fencing the claimed digest until released.
		unrelatedTok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d3}, 15*time.Minute)
		if err != nil {
			t.Fatalf("PinSourceMapUploads for unrelated digest while claim active failed: %v", err)
		}
		if err := store.ReleaseSourceMapUploadPins(ctx, project.ID, unrelatedTok); err != nil {
			t.Fatalf("ReleaseSourceMapUploadPins: %v", err)
		}
		if _, err := store.PinSourceMapUploads(ctx, project.ID, []string{d2}, 15*time.Minute); !errors.Is(
			err,
			ErrSourceMapSweepInProgress,
		) {
			t.Fatalf("PinSourceMapUploads for claimed digest err=%v want ErrSourceMapSweepInProgress", err)
		}
		if err := store.UpsertSourceMapArtifacts(
			ctx,
			project.ID,
			"r-unpinned",
			[]SourceMapArtifactInput{{Filename: "b.js", Size: 10, SHA256: d2}},
			10,
			1000,
			now,
		); !errors.Is(err, ErrSourceMapSweepInProgress) {
			t.Fatalf("UpsertSourceMapArtifacts for claimed digest err=%v want ErrSourceMapSweepInProgress", err)
		}
		// Duplicate sweep claim on the same digest is skipped while active.
		if dupTok, dupClaimed, err := store.ClaimSourceMapOrphans(
			ctx,
			project.ID,
			[]string{d2},
			5*time.Minute,
		); err != nil || dupTok != "" || len(dupClaimed) != 0 {
			t.Fatalf("duplicate ClaimSourceMapOrphans tok=%q claimed=%v err=%v", dupTok, dupClaimed, err)
		}
		if missing, err := store.ReleaseSourceMapSweepClaims(
			ctx,
			project.ID,
			claimTok,
			claimed,
		); err != nil || len(missing) != 0 {
			t.Fatalf("ReleaseSourceMapSweepClaims missing=%v err=%v", missing, err)
		}
		// Late commit of expiredToken still fails with ErrSourceMapUploadPinExpired after claim release.
		if err := store.CommitPinnedSourceMapArtifacts(
			ctx,
			project.ID,
			"r2",
			expiredToken,
			[]SourceMapArtifactInput{{Filename: "b.js", Size: 10, SHA256: d2}},
			10,
			1000,
			now,
		); !errors.Is(err, ErrSourceMapUploadPinExpired) {
			t.Fatalf("late commit after release err=%v want ErrSourceMapUploadPinExpired", err)
		}
		// Fresh upload pin for d2 now succeeds cleanly.
		if pinTok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d2}, 15*time.Minute); err != nil {
			t.Fatalf("PinSourceMapUploads after claim release failed: %v", err)
		} else if err := store.ReleaseSourceMapUploadPins(ctx, project.ID, pinTok); err != nil {
			t.Fatal(err)
		}

		// 5. PruneExpiredSourceMapUploadPins removes leftover expired pins in batches.
		if _, err := store.PinSourceMapUploads(ctx, project.ID, []string{d2}, 15*time.Minute); err != nil {
			t.Fatal(err)
		}
		expireSourceMapPinsForTest(t, store, project.ID)
		pruned, err := store.PruneExpiredSourceMapUploadPins(ctx)
		// Both expired pins from steps 2 and 3 are left for this bounded prune.
		if err != nil || pruned != 3 {
			t.Fatalf("PruneExpiredSourceMapUploadPins pruned=%d err=%v want 3", pruned, err)
		}
	})
}

func TestSourceMapSweepClaimCrashRecoveryAndPrune(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "CrashSweep", "crash-sweep")
		if err != nil {
			t.Fatal(err)
		}
		dOrphan := strings.Repeat("e", 64)
		dOther := strings.Repeat("f", 64)

		// Simulate a janitor crash right after claiming dOrphan (never calling Release).
		claimTok, claimed, err := store.ClaimSourceMapOrphans(ctx, project.ID, []string{dOrphan}, 5*time.Minute)
		if err != nil || claimTok == "" || len(claimed) != 1 || claimed[0] != dOrphan {
			t.Fatalf("ClaimSourceMapOrphans tok=%q claimed=%v err=%v", claimTok, claimed, err)
		}
		// No project lock is held after ClaimSourceMapOrphans returns.
		lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		tok, err := store.PinSourceMapUploads(lockCtx, project.ID, []string{dOther}, 15*time.Minute)
		if err != nil {
			t.Fatalf("PinSourceMapUploads for other digest after claim failed: %v", err)
		}
		if err := store.ReleaseSourceMapUploadPins(lockCtx, project.ID, tok); err != nil {
			t.Fatalf("ReleaseSourceMapUploadPins failed: %v", err)
		}

		// Once the abandoned claim expires (DB clock), the next sweep can re-claim
		// the orphan so it remains eventually collectable.
		expireSourceMapSweepClaimsForTest(t, store, project.ID)
		claimTok2, claimed2, err := store.ClaimSourceMapOrphans(lockCtx, project.ID, []string{dOrphan}, 5*time.Minute)
		if err != nil || claimTok2 == "" || len(claimed2) != 1 || claimed2[0] != dOrphan {
			t.Fatalf("re-claim after expiry tok=%q claimed=%v err=%v", claimTok2, claimed2, err)
		}

		// And after expiry, PruneExpiredSourceMapSweepClaims removes leftover rows.
		expireSourceMapSweepClaimsForTest(t, store, project.ID)
		pruned, err := store.PruneExpiredSourceMapSweepClaims(lockCtx)
		if err != nil || pruned != 1 {
			t.Fatalf("PruneExpiredSourceMapSweepClaims pruned=%d err=%v want 1", pruned, err)
		}
		// After expiry/prune, uploads for dOrphan succeed again.
		tok2, err := store.PinSourceMapUploads(lockCtx, project.ID, []string{dOrphan}, 15*time.Minute)
		if err != nil {
			t.Fatalf("PinSourceMapUploads after expired claim failed: %v", err)
		}
		if err := store.ReleaseSourceMapUploadPins(lockCtx, project.ID, tok2); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDeleteExpiredSourceMapReleaseRespectsConcurrentRefresh(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "ExpireMaps", "expire-maps")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
		cutoff := now.Add(-90 * 24 * time.Hour)
		old := cutoff.Add(-time.Hour)
		d1, d2 := strings.Repeat("a", 64), strings.Repeat("b", 64)
		if err := store.UpsertSourceMapArtifact(ctx, project.ID, "r-old", "a.js", 10, d1, old); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertSourceMapArtifact(ctx, project.ID, "r-refreshed", "a.js", 10, d1, old); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertSourceMapArtifact(ctx, project.ID, "r-refreshed", "b.js", 10, d1, now); err != nil {
			t.Fatal(err)
		}
		// Overwrite only the existing filename with a newer timestamp.
		if err := store.UpsertSourceMapArtifact(ctx, project.ID, "r-overwrite", "a.js", 10, d1, old); err != nil {
			t.Fatal(err)
		}
		if err := store.UpsertSourceMapArtifact(ctx, project.ID, "r-overwrite", "a.js", 20, d2, now); err != nil {
			t.Fatal(err)
		}

		removed, err := store.DeleteExpiredSourceMapRelease(ctx, project.ID, "r-refreshed", cutoff)
		if err != nil || removed {
			t.Fatalf("DeleteExpiredSourceMapRelease(r-refreshed) removed=%v err=%v want false", removed, err)
		}
		if rows, err := store.SourceMapArtifacts(ctx, project.ID, "r-refreshed"); err != nil || len(rows) != 2 {
			t.Fatalf("r-refreshed rows=%d err=%v want 2", len(rows), err)
		}
		removed, err = store.DeleteExpiredSourceMapRelease(ctx, project.ID, "r-overwrite", cutoff)
		if err != nil || removed {
			t.Fatalf("DeleteExpiredSourceMapRelease(r-overwrite) removed=%v err=%v want false", removed, err)
		}
		if rows, err := store.SourceMapArtifacts(ctx, project.ID, "r-overwrite"); err != nil || len(rows) != 1 ||
			rows[0].Sha256 != d2 || !rows[0].CreatedAt.Equal(now) {
			t.Fatalf("r-overwrite rows=%+v err=%v want 1 refreshed row", rows, err)
		}
		releases, err := store.ListSourceMapReleases(ctx, project.ID, 10)
		if err != nil {
			t.Fatal(err)
		}
		var foundOverwrite bool
		for _, rel := range releases {
			if rel.Release == "r-overwrite" {
				foundOverwrite = true
				if rel.Files != 1 || rel.Size != 20 || !rel.CreatedAt.Equal(now) {
					t.Fatalf("r-overwrite release summary=%+v want created_at=%v", rel, now)
				}
			}
		}
		if !foundOverwrite {
			t.Fatalf("r-overwrite missing from ListSourceMapReleases: %+v", releases)
		}
		removed, err = store.DeleteExpiredSourceMapRelease(ctx, project.ID, "r-old", cutoff)
		if err != nil || !removed {
			t.Fatalf("DeleteExpiredSourceMapRelease(r-old) removed=%v err=%v want true", removed, err)
		}
		if rows, err := store.SourceMapArtifacts(ctx, project.ID, "r-old"); err != nil || len(rows) != 0 {
			t.Fatalf("r-old rows=%d err=%v want 0", len(rows), err)
		}
	})
}

func TestCandidateScopedReferenceLookupsChunkingAndIndexes(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "ChunkedRefs", "chunked-refs")
		if err != nil {
			t.Fatal(err)
		}
		other, err := store.CreateProject(ctx, "OtherChunked", "other-chunked")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

		// Exceed candidateLookupChunkSize (500) to exercise multi-chunk IN clauses on both dialects.
		const total = candidateLookupChunkSize + 120
		allSessions := make([]string, 0, total+10)
		allProfileKeys := make([]string, 0, total+10)
		allDigests := make([]string, 0, total+10)
		for i := range total {
			sessID := fmt.Sprintf("sess-%04d", i)
			allSessions = append(allSessions, sessID)
			if err := store.UpsertReplaySession(ctx, project.ID, sessID, now, now, 1, 10, false, "", ""); err != nil {
				t.Fatal(err)
			}
			key := fmt.Sprintf("profiles/chunked-refs/svc/cpu/%04d.pb.gz", i)
			allProfileKeys = append(allProfileKeys, key)
			if _, err := store.CreateProfileMeta(
				ctx,
				project.ID,
				"svc",
				ProfileTypeCPU,
				now.Add(-time.Second),
				now,
				10,
				fmt.Sprintf("%032x", i+1),
				fmt.Sprintf("%064x", i+1),
				key,
				map[string]string{},
			); err != nil {
				t.Fatal(err)
			}
			digest := fmt.Sprintf("%064x", i+1000)
			allDigests = append(allDigests, digest)
			if err := store.UpsertSourceMapArtifact(
				ctx,
				project.ID,
				fmt.Sprintf("r-%04d", i/10),
				fmt.Sprintf("f-%04d.js", i),
				10,
				digest,
				now,
			); err != nil {
				t.Fatal(err)
			}
		}
		// Seed rows in another project to assert project isolation.
		foreignSess := "foreign-sess"
		if err := store.UpsertReplaySession(ctx, other.ID, foreignSess, now, now, 1, 10, false, "", ""); err != nil {
			t.Fatal(err)
		}
		foreignProfileKey := "profiles/other-chunked/svc/cpu/0001.pb.gz"
		if _, err := store.CreateProfileMeta(
			ctx,
			other.ID,
			"svc",
			ProfileTypeCPU,
			now.Add(-time.Second),
			now,
			10,
			strings.Repeat("f", 32),
			strings.Repeat("f", 64),
			foreignProfileKey,
			map[string]string{},
		); err != nil {
			t.Fatal(err)
		}
		foreignDigest := strings.Repeat("e", 64)
		if err := store.UpsertSourceMapArtifact(ctx, other.ID, "r-other", "a.js", 10, foreignDigest, now); err != nil {
			t.Fatal(err)
		}
		// Seed a pending snapshot digest (after deleting its release) plus an active pin.
		snapshotDigest := strings.Repeat("b", 64)
		if err := store.UpsertSourceMapArtifact(
			ctx,
			project.ID,
			"r-snap",
			"snap.js",
			10,
			snapshotDigest,
			now,
		); err != nil {
			t.Fatal(err)
		}
		payload := []byte(`{"event_id":"snap-evt"}`)
		if err := store.AcceptErrorEvents(ctx, []errortrack.InboxEntry{{
			ProjectID: project.ID, EventID: "snap-evt", Release: "r-snap", CanonicalDigest: "snap-evt",
			Payload: payload, PayloadBytes: int64(len(payload)), OccurredAt: now, AcceptedAt: now,
		}}, errortrack.InboxCapacity{MaxItems: 100, MaxBytes: 1 << 20}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteSourceMapArtifacts(ctx, project.ID, "r-snap"); err != nil {
			t.Fatal(err)
		}
		pinnedDigest := strings.Repeat("c", 64)
		if _, err := store.PinSourceMapUploads(ctx, project.ID, []string{pinnedDigest}, 15*time.Minute); err != nil {
			t.Fatal(err)
		}

		// 1. Small page lookup returns ONLY matching candidates (never the whole project).
		sessPage, err := store.ReferencedReplaySessionIDs(
			ctx,
			project.ID,
			[]string{allSessions[0], allSessions[total-1], "missing-sess", foreignSess},
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(sessPage) != 2 || !sessPage[allSessions[0]] || !sessPage[allSessions[total-1]] {
			t.Fatalf("sessPage=%v want only 2 matching sessions", sessPage)
		}
		profPage, err := store.ReferencedProfileBlobKeys(
			ctx,
			project.ID,
			[]string{
				allProfileKeys[0],
				allProfileKeys[total-1],
				"profiles/chunked-refs/missing.pb.gz",
				foreignProfileKey,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(profPage) != 2 || !profPage[allProfileKeys[0]] || !profPage[allProfileKeys[total-1]] {
			t.Fatalf("profPage=%v want only 2 matching profile keys", profPage)
		}
		smPage, err := store.ReferencedSourceMapDigests(
			ctx,
			project.ID,
			[]string{allDigests[0], snapshotDigest, pinnedDigest, strings.Repeat("0", 64), foreignDigest},
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(smPage) != 3 || !smPage[allDigests[0]] || !smPage[snapshotDigest] || !smPage[pinnedDigest] {
			t.Fatalf("smPage=%v want 3 matching digests (artifact + snapshot + pin)", smPage)
		}

		// 2. Multi-chunk (>500) candidate lookups return exact matches across chunks.
		sessAll, err := store.ReferencedReplaySessionIDs(ctx, project.ID, append(allSessions, "missing-1", foreignSess))
		if err != nil || len(sessAll) != total {
			t.Fatalf("chunked ReferencedReplaySessionIDs len=%d err=%v want %d", len(sessAll), err, total)
		}
		profAll, err := store.ReferencedProfileBlobKeys(
			ctx,
			project.ID,
			append(allProfileKeys, "profiles/chunked-refs/missing.pb.gz", foreignProfileKey),
		)
		if err != nil || len(profAll) != total {
			t.Fatalf("chunked ReferencedProfileBlobKeys len=%d err=%v want %d", len(profAll), err, total)
		}
		smAll, err := store.ReferencedSourceMapDigests(
			ctx,
			project.ID,
			append(allDigests, snapshotDigest, pinnedDigest, strings.Repeat("0", 64), foreignDigest),
		)
		if err != nil || len(smAll) != total+2 {
			t.Fatalf("chunked ReferencedSourceMapDigests len=%d err=%v want %d", len(smAll), err, total+2)
		}

		// 3. On SQLite, verify EXPLAIN QUERY PLAN uses the intended composite indexes.
		if store.dialect != dialect.Postgres {
			ph := inPlaceholders(500)
			args500 := make([]any, 501)
			args500[0] = project.ID
			for i := 1; i <= 500; i++ {
				args500[i] = fmt.Sprintf("v-%d", i)
			}
			for _, check := range []struct {
				name      string
				query     string
				args      []any
				wantIndex string
			}{
				{
					name:      "replay_sessions",
					query:     `EXPLAIN QUERY PLAN SELECT session_id FROM replay_sessions WHERE project_id = ? AND session_id IN (` + ph + `)`,
					args:      args500,
					wantIndex: "replay_sessions_project_session",
				},
				{
					name:      "profile_metas",
					query:     `EXPLAIN QUERY PLAN SELECT blob_key FROM profile_metas WHERE project_id = ? AND blob_key IN (` + ph + `)`,
					args:      args500,
					wantIndex: "profile_metas_project_blob_key",
				},
				{
					name:      "source_map_artifacts",
					query:     `EXPLAIN QUERY PLAN SELECT DISTINCT sha256 FROM source_map_artifacts WHERE project_id = ? AND sha256 IN (` + ph + `)`,
					args:      args500,
					wantIndex: "source_map_artifacts_project_sha256",
				},
				{
					name:      "telemetry_inbox",
					query:     `EXPLAIN QUERY PLAN SELECT DISTINCT source_map_snapshot FROM telemetry_inbox WHERE project_id = ? AND status IN ('pending', 'processing')`,
					args:      []any{project.ID},
					wantIndex: "telemetry_inbox_project_status",
				},
				{
					name:      "source_map_sweep_claims_release",
					query:     `EXPLAIN QUERY PLAN DELETE FROM source_map_sweep_claims WHERE project_id = ? AND token = ? AND sha256 = ?`,
					args:      []any{project.ID, "tok", strings.Repeat("a", 64)},
					wantIndex: "sqlite_autoindex_source_map_sweep_claims_1",
				},
			} {
				var plan strings.Builder
				func() {
					rows, err := store.db.QueryContext(ctx, check.query, check.args...)
					if err != nil {
						t.Fatalf("explain %s: %v", check.name, err)
					}
					defer rows.Close()
					for rows.Next() {
						var id, parent, notUsed int
						var detail string
						if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
							t.Fatal(err)
						}
						plan.WriteString(detail)
						plan.WriteByte('\n')
					}
					if err := rows.Err(); err != nil {
						t.Fatalf("explain %s rows err: %v", check.name, err)
					}
				}()
				if !strings.Contains(plan.String(), check.wantIndex) {
					t.Fatalf("%s query plan did not use %s:\n%s", check.name, check.wantIndex, plan.String())
				}
			}
		}
	})
}

func TestReleaseSourceMapSweepClaimsReportsMissingDigests(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "LostClaim", "lost-claim")
		if err != nil {
			t.Fatal(err)
		}
		d1, d2 := strings.Repeat("1", 64), strings.Repeat("2", 64)
		tok, claimed, err := store.ClaimSourceMapOrphans(ctx, project.ID, []string{d1, d2}, 5*time.Minute)
		if err != nil || len(claimed) != 2 {
			t.Fatalf("ClaimSourceMapOrphans claimed=%v err=%v", claimed, err)
		}

		// Wrong token reports both digests missing and does not remove rows.
		missing, err := store.ReleaseSourceMapSweepClaims(ctx, project.ID, "wrong-token", []string{d1, d2})
		if err != nil || len(missing) != 2 {
			t.Fatalf("wrong token release missing=%v err=%v want 2", missing, err)
		}

		// Delete d1's claim row out-of-band (simulating TTL expiry + prune/reclaim).
		if _, err := store.db.ExecContext(
			ctx,
			bind(store.dialect, `DELETE FROM source_map_sweep_claims WHERE project_id = ? AND sha256 = ?`),
			project.ID,
			d1,
		); err != nil {
			t.Fatal(err)
		}

		missing, err = store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, []string{d1, d2})
		if err != nil {
			t.Fatalf("ReleaseSourceMapSweepClaims err=%v", err)
		}
		if len(missing) != 1 || missing[0] != d1 {
			t.Fatalf("missing=%v want [%s]", missing, d1)
		}

		// Re-releasing d2 now reports d2 as missing too.
		missing, err = store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, []string{d2})
		if err != nil || len(missing) != 1 || missing[0] != d2 {
			t.Fatalf("repeat release missing=%v err=%v want [%s]", missing, err, d2)
		}
	})
}

func TestClaimAndPinSerializeAgainstOpenTransactions(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "OpenTxLock", "open-tx-lock")
		if err != nil {
			t.Fatal(err)
		}
		d1, d2 := strings.Repeat("a", 64), strings.Repeat("b", 64)

		openLockedTx := func() (*sql.Tx, func()) {
			if store.dialect != dialect.Postgres {
				store.sourceMapMu.Lock()
			}
			tx, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				if store.dialect != dialect.Postgres {
					store.sourceMapMu.Unlock()
				}
				t.Fatal(err)
			}
			if err := store.lockSourceMapProjectTx(ctx, tx, project.ID); err != nil {
				_ = tx.Rollback()
				if store.dialect != dialect.Postgres {
					store.sourceMapMu.Unlock()
				}
				t.Fatal(err)
			}
			var once sync.Once
			unlock := func() {
				once.Do(func() {
					if store.dialect != dialect.Postgres {
						store.sourceMapMu.Unlock()
					}
				})
			}
			return tx, unlock
		}

		// Case 1: ClaimSourceMapOrphans against an OPEN, uncommitted pin transaction
		// must wait for the project lock and then observe the committed pin and skip d1.
		t.Run("claim_waits_for_open_pin_tx", func(t *testing.T) {
			tx, unlock := openLockedTx()
			defer func() {
				_ = tx.Rollback()
				unlock()
			}()
			expiry, expiryArg := store.alertLeaseExpiry(15 * time.Minute)
			if _, err := tx.ExecContext(
				ctx,
				store.alertClockSQL(`INSERT INTO source_map_upload_pins(
					token, project_id, sha256, expires_at
				) VALUES (?, ?, ?, `+expiry+`)`),
				"open-pin-tok",
				project.ID,
				d1,
				expiryArg,
			); err != nil {
				t.Fatal(err)
			}

			type claimRes struct {
				tok     string
				claimed []string
				err     error
			}
			resCh := make(chan claimRes, 1)
			go func() {
				tok, claimed, err := store.ClaimSourceMapOrphans(ctx, project.ID, []string{d1}, 5*time.Minute)
				resCh <- claimRes{tok: tok, claimed: claimed, err: err}
			}()

			select {
			case res := <-resCh:
				t.Fatalf(
					"ClaimSourceMapOrphans returned while pin tx was still open (lock missing): tok=%q claimed=%v err=%v",
					res.tok,
					res.claimed,
					res.err,
				)
			case <-time.After(150 * time.Millisecond):
			}

			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			unlock()

			select {
			case res := <-resCh:
				if res.err != nil {
					t.Fatalf("ClaimSourceMapOrphans err=%v", res.err)
				}
				if len(res.claimed) != 0 {
					t.Fatalf("ClaimSourceMapOrphans claimed pinned digest: %v", res.claimed)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for ClaimSourceMapOrphans after pin commit")
			}
		})

		// Case 2 (symmetric): PinSourceMapUploads against an OPEN, uncommitted claim
		// transaction must wait for the project lock and then observe ErrSourceMapSweepInProgress.
		t.Run("pin_waits_for_open_claim_tx", func(t *testing.T) {
			tx, unlock := openLockedTx()
			defer func() {
				_ = tx.Rollback()
				unlock()
			}()
			expiry, expiryArg := store.alertLeaseExpiry(5 * time.Minute)
			if _, err := tx.ExecContext(
				ctx,
				store.alertClockSQL(`INSERT INTO source_map_sweep_claims(
					token, project_id, sha256, expires_at
				) VALUES (?, ?, ?, `+expiry+`)`),
				"open-claim-tok",
				project.ID,
				d2,
				expiryArg,
			); err != nil {
				t.Fatal(err)
			}

			type pinRes struct {
				tok string
				err error
			}
			resCh := make(chan pinRes, 1)
			go func() {
				tok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d2}, 15*time.Minute)
				resCh <- pinRes{tok: tok, err: err}
			}()

			select {
			case res := <-resCh:
				t.Fatalf(
					"PinSourceMapUploads returned while claim tx was still open (lock missing): tok=%q err=%v",
					res.tok,
					res.err,
				)
			case <-time.After(150 * time.Millisecond):
			}

			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			unlock()

			select {
			case res := <-resCh:
				if !errors.Is(res.err, ErrSourceMapSweepInProgress) {
					t.Fatalf("PinSourceMapUploads tok=%q err=%v want ErrSourceMapSweepInProgress", res.tok, res.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for PinSourceMapUploads after claim commit")
			}
		})
	})
}

func TestSourceMapPinCommitVsClaimDeleteConcurrentStress(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		project, err := store.CreateProject(ctx, "StressMaps", "stress-maps")
		if err != nil {
			t.Fatal(err)
		}
		digests := []string{
			strings.Repeat("1", 64),
			strings.Repeat("2", 64),
			strings.Repeat("3", 64),
			strings.Repeat("4", 64),
		}

		var blobMu sync.Mutex
		blobs := make(map[string]bool)
		now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

		const (
			numUploaders = 4
			numSweepers  = 2
			itersPerUp   = 40
		)
		var (
			wg       sync.WaitGroup
			doneCh   = make(chan struct{})
			errMu    sync.Mutex
			firstErr error
			commits  int
		)
		recordErr := func(err error) {
			errMu.Lock()
			if firstErr == nil {
				firstErr = err
				cancel()
			}
			errMu.Unlock()
		}

		for s := range numSweepers {
			wg.Add(1)
			go func(sweeperID int) {
				defer wg.Done()
				for {
					select {
					case <-doneCh:
						return
					case <-ctx.Done():
						return
					default:
					}
					tok, claimed, err := store.ClaimSourceMapOrphans(ctx, project.ID, digests, 5*time.Minute)
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						recordErr(fmt.Errorf("sweeper %d claim: %w", sweeperID, err))
						return
					}
					if len(claimed) == 0 {
						time.Sleep(time.Millisecond)
						continue
					}
					for _, d := range claimed {
						blobMu.Lock()
						delete(blobs, d)
						blobMu.Unlock()
					}
					if _, err := store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, claimed); err != nil {
						if ctx.Err() != nil {
							return
						}
						recordErr(fmt.Errorf("sweeper %d release: %w", sweeperID, err))
						return
					}
				}
			}(s)
		}

		var upWG sync.WaitGroup
		for u := range numUploaders {
			upWG.Add(1)
			go func(workerID int) {
				defer upWG.Done()
				for i := range itersPerUp {
					if ctx.Err() != nil {
						return
					}
					d := digests[(workerID+i)%len(digests)]
					rel := fmt.Sprintf("u%d-r%d", workerID, i)
					tok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d}, 15*time.Minute)
					if errors.Is(err, ErrSourceMapSweepInProgress) {
						time.Sleep(time.Millisecond)
						continue
					}
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						recordErr(fmt.Errorf("uploader %d pin: %w", workerID, err))
						return
					}
					blobMu.Lock()
					blobs[d] = true
					blobMu.Unlock()
					// Brief yield to widen interleaving window with concurrent sweepers.
					time.Sleep(time.Millisecond)
					err = store.CommitPinnedSourceMapArtifacts(
						ctx,
						project.ID,
						rel,
						tok,
						[]SourceMapArtifactInput{{Filename: "app.js", Size: 10, SHA256: d}},
						100,
						100000,
						now,
					)
					if errors.Is(err, ErrSourceMapSweepInProgress) || errors.Is(err, ErrSourceMapUploadPinExpired) {
						_ = store.ReleaseSourceMapUploadPins(ctx, project.ID, tok)
						continue
					}
					if err != nil {
						if ctx.Err() != nil {
							return
						}
						recordErr(fmt.Errorf("uploader %d commit: %w", workerID, err))
						return
					}
					// Invariant: while rel references d, the blob MUST still exist.
					blobMu.Lock()
					present := blobs[d]
					commits++
					blobMu.Unlock()
					if !present {
						recordErr(fmt.Errorf("committed blob lost for release=%s digest=%s", rel, d))
						return
					}
					if err := store.DeleteSourceMapArtifacts(ctx, project.ID, rel); err != nil {
						if ctx.Err() != nil {
							return
						}
						recordErr(fmt.Errorf("uploader %d delete release: %w", workerID, err))
						return
					}
				}
			}(u)
		}

		upWG.Wait()
		close(doneCh)
		wg.Wait()

		if firstErr != nil {
			t.Fatal(firstErr)
		}
		if commits == 0 {
			t.Fatal("stress test recorded 0 successful commits")
		}
	})
}

func TestClaimSourceMapOrphansRespectsAllInboxStates(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "InboxStatesMaps", "inbox-states-maps")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
		dPending := strings.Repeat("1", 64)
		dProcessing := strings.Repeat("2", 64)
		dCompleted := strings.Repeat("3", 64)
		dTerminal := strings.Repeat("4", 64)

		for _, item := range []struct {
			release string
			digest  string
		}{
			{"rel-pending", dPending},
			{"rel-processing", dProcessing},
			{"rel-completed", dCompleted},
			{"rel-terminal", dTerminal},
		} {
			if err := store.UpsertSourceMapArtifact(
				ctx, project.ID, item.release, "app.js", 10, item.digest, now,
			); err != nil {
				t.Fatal(err)
			}
		}

		capacity := errortrack.InboxCapacity{MaxItems: 20, MaxBytes: 1 << 20}
		acceptOne := func(eventID, release string) {
			t.Helper()
			payload := []byte(`{"event_id":"` + eventID + `"}`)
			if err := store.AcceptErrorEvents(ctx, []errortrack.InboxEntry{{
				ProjectID:       project.ID,
				EventID:         eventID,
				Release:         release,
				CanonicalDigest: eventID,
				Payload:         payload,
				PayloadBytes:    int64(len(payload)),
				OccurredAt:      now,
				AcceptedAt:      now,
			}}, capacity); err != nil {
				t.Fatalf("AcceptErrorEvents %s: %v", eventID, err)
			}
		}

		// 1. completed: accept, claim, complete.
		acceptOne("evt-completed", "rel-completed")
		claimedCompleted, err := store.ClaimErrorEvents(ctx, "worker-1", 10, 5*time.Minute)
		if err != nil || len(claimedCompleted) != 1 {
			t.Fatalf("ClaimErrorEvents completed: items=%d err=%v", len(claimedCompleted), err)
		}
		if _, err := store.CompleteErrorEvent(
			ctx,
			claimedCompleted[0].ID,
			"worker-1",
			claimedCompleted[0].ClaimEpoch,
			errortrack.IssueDelta{
				ProjectID:   project.ID,
				Fingerprint: "fp-completed",
				Title:       "completed err",
				Level:       "error",
				Count:       1,
				FirstSeen:   now,
				LastSeen:    now,
				LastEventID: "evt-completed",
				AcceptedAt:  now,
				AppliedAt:   now,
			},
			now,
		); err != nil {
			t.Fatalf("CompleteErrorEvent: %v", err)
		}

		// 2. terminal: accept, claim, mark terminal.
		acceptOne("evt-terminal", "rel-terminal")
		claimedTerminal, err := store.ClaimErrorEvents(ctx, "worker-1", 10, 5*time.Minute)
		if err != nil || len(claimedTerminal) != 1 {
			t.Fatalf("ClaimErrorEvents terminal: items=%d err=%v", len(claimedTerminal), err)
		}
		if err := store.TerminalErrorEvent(
			ctx,
			claimedTerminal[0].ID,
			"worker-1",
			claimedTerminal[0].ClaimEpoch,
			now,
			claimedTerminal[0].Attempts,
			"permanent decode error",
		); err != nil {
			t.Fatalf("TerminalErrorEvent: %v", err)
		}

		// 3. processing: accept, claim, leave in-flight.
		acceptOne("evt-processing", "rel-processing")
		claimedProcessing, err := store.ClaimErrorEvents(ctx, "worker-1", 10, 5*time.Minute)
		if err != nil || len(claimedProcessing) != 1 {
			t.Fatalf("ClaimErrorEvents processing: items=%d err=%v", len(claimedProcessing), err)
		}

		// 4. pending: accept and leave unclaimed.
		acceptOne("evt-pending", "rel-pending")

		// Remove all release artifacts so each digest is referenced ONLY by its inbox row.
		for _, release := range []string{"rel-pending", "rel-processing", "rel-completed", "rel-terminal"} {
			if err := store.DeleteSourceMapArtifacts(ctx, project.ID, release); err != nil {
				t.Fatalf("DeleteSourceMapArtifacts %s: %v", release, err)
			}
		}

		// Call ClaimSourceMapOrphans directly (bypassing any prefilter).
		tok, claimed, err := store.ClaimSourceMapOrphans(
			ctx,
			project.ID,
			[]string{dPending, dProcessing, dCompleted, dTerminal},
			5*time.Minute,
		)
		if err != nil {
			t.Fatalf("ClaimSourceMapOrphans: %v", err)
		}
		if tok == "" {
			t.Fatal("expected non-empty claim token for completed and terminal digests")
		}
		got := make(map[string]bool, len(claimed))
		for _, d := range claimed {
			got[d] = true
		}
		if got[dPending] {
			t.Fatalf("pending inbox digest was erroneously claimed: %v", claimed)
		}
		if got[dProcessing] {
			t.Fatalf("processing inbox digest was erroneously claimed: %v", claimed)
		}
		if !got[dCompleted] {
			t.Fatalf("completed inbox digest was not claimed: %v", claimed)
		}
		if !got[dTerminal] {
			t.Fatalf("terminal inbox digest was not claimed: %v", claimed)
		}
		if len(claimed) != 2 {
			t.Fatalf("claimed=%v want exactly 2 digests (completed + terminal)", claimed)
		}
	})
}

func TestSourceMapCandidateLookupChunkingProtectsBeyondFirstChunk(t *testing.T) {
	forEachDialect(t, func(t *testing.T, store *Store) {
		ctx := context.Background()
		project, err := store.CreateProject(ctx, "ChunkedMaps", "chunked-maps")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)

		for _, total := range []int{candidateLookupChunkSize + 1, 2*candidateLookupChunkSize + 1} {
			t.Run(fmt.Sprintf("candidates_%d", total), func(t *testing.T) {
				digests := make([]string, total)
				for i := range total {
					digests[i] = fmt.Sprintf("%032x%032x", total, i+1)
				}
				tail := digests[total-1]

				// 1. Artifact sitting beyond the first chunk (index 500 or 1000).
				rel := fmt.Sprintf("chunk-rel-%d", total)
				if err := store.UpsertSourceMapArtifact(ctx, project.ID, rel, "app.js", 10, tail, now); err != nil {
					t.Fatal(err)
				}
				refs, err := store.ReferencedSourceMapDigests(ctx, project.ID, digests)
				if err != nil {
					t.Fatalf("ReferencedSourceMapDigests (artifact): %v", err)
				}
				if !refs[tail] || len(refs) != 1 {
					t.Fatalf(
						"tail artifact digest not protected beyond chunk 1: refs[%s]=%v len=%d",
						tail,
						refs[tail],
						len(refs),
					)
				}
				tok, claimed, err := store.ClaimSourceMapOrphans(ctx, project.ID, digests, 5*time.Minute)
				if err != nil {
					t.Fatalf("ClaimSourceMapOrphans (artifact): %v", err)
				}
				if len(claimed) != total-1 {
					t.Fatalf("claimed=%d want %d (tail artifact must be excluded)", len(claimed), total-1)
				}
				for _, d := range claimed {
					if d == tail {
						t.Fatalf("tail artifact digest %s was claimed across chunk boundary", tail)
					}
				}
				if _, err := store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, claimed); err != nil {
					t.Fatal(err)
				}
				if err := store.DeleteSourceMapArtifacts(ctx, project.ID, rel); err != nil {
					t.Fatal(err)
				}

				// 2. Active upload pin sitting beyond the first chunk.
				pinTok, err := store.PinSourceMapUploads(ctx, project.ID, []string{tail}, 15*time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				refs, err = store.ReferencedSourceMapDigests(ctx, project.ID, digests)
				if err != nil {
					t.Fatalf("ReferencedSourceMapDigests (pin): %v", err)
				}
				if !refs[tail] || len(refs) != 1 {
					t.Fatalf(
						"tail pinned digest not protected beyond chunk 1: refs[%s]=%v len=%d",
						tail,
						refs[tail],
						len(refs),
					)
				}
				tok, claimed, err = store.ClaimSourceMapOrphans(ctx, project.ID, digests, 5*time.Minute)
				if err != nil {
					t.Fatalf("ClaimSourceMapOrphans (pin): %v", err)
				}
				if len(claimed) != total-1 {
					t.Fatalf("claimed=%d want %d (tail pin must be excluded)", len(claimed), total-1)
				}
				for _, d := range claimed {
					if d == tail {
						t.Fatalf("tail pinned digest %s was claimed across chunk boundary", tail)
					}
				}
				if _, err := store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, claimed); err != nil {
					t.Fatal(err)
				}
				if err := store.ReleaseSourceMapUploadPins(ctx, project.ID, pinTok); err != nil {
					t.Fatal(err)
				}

				// 3. Active sweep claim sitting beyond the first chunk must fence PinSourceMapUploads
				// and be skipped by a concurrent ClaimSourceMapOrphans.
				tailClaimTok, tailClaimed, err := store.ClaimSourceMapOrphans(
					ctx,
					project.ID,
					[]string{tail},
					5*time.Minute,
				)
				if err != nil || len(tailClaimed) != 1 {
					t.Fatalf("ClaimSourceMapOrphans(tail): claimed=%v err=%v", tailClaimed, err)
				}
				if _, err := store.PinSourceMapUploads(ctx, project.ID, digests, 15*time.Minute); !errors.Is(
					err,
					ErrSourceMapSweepInProgress,
				) {
					t.Fatalf("PinSourceMapUploads with tail active claim err=%v want ErrSourceMapSweepInProgress", err)
				}
				tok, claimed, err = store.ClaimSourceMapOrphans(ctx, project.ID, digests, 5*time.Minute)
				if err != nil {
					t.Fatalf("ClaimSourceMapOrphans (active tail claim): %v", err)
				}
				if len(claimed) != total-1 {
					t.Fatalf("claimed=%d want %d (actively claimed tail must be skipped)", len(claimed), total-1)
				}
				if _, err := store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, claimed); err != nil {
					t.Fatal(err)
				}

				// 4. Expired sweep claim sitting beyond the first chunk must be pruned so tail can be re-claimed.
				expireSourceMapSweepClaimsForTest(t, store, project.ID)
				tok, claimed, err = store.ClaimSourceMapOrphans(ctx, project.ID, digests, 5*time.Minute)
				if err != nil {
					t.Fatalf("ClaimSourceMapOrphans (expired tail claim): %v", err)
				}
				if len(claimed) != total {
					t.Fatalf(
						"claimed=%d want %d (expired tail claim must be pruned and re-claimed)",
						len(claimed),
						total,
					)
				}
				if _, err := store.ReleaseSourceMapSweepClaims(ctx, project.ID, tok, claimed); err != nil {
					t.Fatal(err)
				}
				_ = tailClaimTok
			})
		}
	})
}
