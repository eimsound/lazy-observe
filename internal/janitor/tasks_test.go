package janitor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eimsound/lazy-observe/internal/blob"
	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func openTestStoreWithPath(t *testing.T) (*meta.Store, meta.ProjectInfo, string) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "meta.db")
	store, err := meta.OpenStore(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Bootstrap(
		ctx,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		meta.BootstrapAdmin{GeneratedPasswordFile: filepath.Join(t.TempDir(), meta.InitialAdminPasswordFileName)},
	); err != nil {
		t.Fatal(err)
	}
	project, err := store.ProjectBySlug(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	return store, project, dbPath
}

func openTestStore(t *testing.T) (*meta.Store, meta.ProjectInfo) {
	t.Helper()
	store, project, _ := openTestStoreWithPath(t)
	return store, project
}

func TestProfilesDeleteExpiredBlobAndMetadata(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		name string
		end  time.Time
	}{
		{"expired", now.Add(-8 * 24 * time.Hour)},
		{"active", now.Add(-6 * 24 * time.Hour)},
	} {
		key := "profiles/default/service/cpu/" + item.name + ".pb.gz"
		if err := blobs.Put(ctx, key, strings.NewReader(item.name)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateProfileMeta(
			ctx,
			project.ID,
			"service",
			meta.ProfileTypeCPU,
			item.end.Add(-10*time.Second),
			item.end,
			int64(len(item.name)),
			strings.Repeat(item.name[:1], 32),
			strings.Repeat("a", 64),
			key,
			map[string]string{},
		); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := (&Profiles{Metadata: store, Blobs: blobs}).Clean(ctx, now.Add(-7*24*time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	if _, err := blobs.Get(ctx, "profiles/default/service/cpu/expired.pb.gz"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expired blob error=%v", err)
	}
	if _, err := store.GetProfile(ctx, project.ID, 1); !meta.IsNotFound(err) {
		t.Fatalf("expired metadata error=%v", err)
	}
	if _, err := blobs.Get(ctx, "profiles/default/service/cpu/active.pb.gz"); err != nil {
		t.Fatalf("active blob error=%v", err)
	}
}

type failingKeyBlobStore struct {
	blob.Store
	failKey string
}

func (f *failingKeyBlobStore) Delete(ctx context.Context, key string) error {
	if key == f.failKey {
		return errors.New("simulated delete failure")
	}
	return f.Store.Delete(ctx, key)
}

func TestProfilesCleanHandlesMissingBlobAndSingleRowError(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	end := now.Add(-8 * 24 * time.Hour)
	for i, item := range []struct {
		key      string
		putBlob  bool
		uploadID string
	}{
		{"profiles/default/svc/cpu/fail.pb.gz", true, strings.Repeat("1", 32)},
		{"profiles/default/svc/cpu/missing.pb.gz", false, strings.Repeat("2", 32)},
		{"profiles/default/svc/cpu/good.pb.gz", true, strings.Repeat("3", 32)},
	} {
		if item.putBlob {
			if err := localBlobs.Put(ctx, item.key, strings.NewReader("data")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.CreateProfileMeta(
			ctx, project.ID, "svc", meta.ProfileTypeCPU,
			end.Add(-time.Duration(i+1)*time.Second), end, 4,
			item.uploadID, strings.Repeat("a", 64), item.key, map[string]string{},
		); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := (&Profiles{
		Metadata: store,
		Blobs:    &failingKeyBlobStore{Store: localBlobs, failKey: "profiles/default/svc/cpu/fail.pb.gz"},
	}).Clean(ctx, now.Add(-7*24*time.Hour))
	if err == nil {
		t.Fatal("expected error for failing blob")
	}
	if deleted != 2 {
		t.Fatalf("deleted=%d want=2 (missing + good)", deleted)
	}
}

func revisionKey(digest string) string { return "sourcemaps/default/revisions/" + digest + ".map" }

func digestOf(c byte) string { return strings.Repeat(string(c), 64) }

// Source map bodies are content-addressed under sourcemaps/<slug>/revisions/
// and may be shared by several releases. Retention removes a revision only when
// no remaining release and no pending Inbox snapshot (ADR 0006) references it.
func TestSourceMapsDeleteOnlyExpiredWholeReleases(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	old, recent := now.Add(-91*24*time.Hour), now.Add(-89*24*time.Hour)
	exclusive, shared, pinned, activeOnly, otherRelease := digestOf('a'), digestOf('b'), digestOf('c'), digestOf('d'),
		digestOf('e')
	for _, artifact := range []struct {
		release, filename, digest string
		created                   time.Time
	}{
		{"expired", "only.js", exclusive, old},
		{"expired", "shared.js", shared, old},
		{"active", "shared.js", shared, old},
		{"active", "new.js", activeOnly, recent},
		{"pinned", "pinned.js", pinned, old},
		// A release literally named "revisions" must not select the whole
		// revision namespace of the project.
		{"revisions", "x.js", otherRelease, old},
	} {
		if err := store.UpsertSourceMapArtifact(
			ctx, project.ID, artifact.release, artifact.filename, 3, artifact.digest, artifact.created,
		); err != nil {
			t.Fatal(err)
		}
	}
	payload := []byte(`{"event_id":"pending-1"}`)
	if err := store.AcceptErrorEvents(ctx, []errortrack.InboxEntry{{
		ProjectID: project.ID, EventID: "pending-1", Release: "pinned", CanonicalDigest: "pending-1",
		Payload: payload, PayloadBytes: int64(len(payload)), OccurredAt: now,
	}}, errortrack.InboxCapacity{MaxItems: 10, MaxBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// strayRevision is left behind by an earlier manual delete: no metadata at all.
	strayRevision := digestOf('f')
	for _, digest := range []string{exclusive, shared, pinned, activeOnly, otherRelease, strayRevision} {
		if err := blobs.Put(ctx, revisionKey(digest), strings.NewReader("map")); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := (&SourceMaps{
		Metadata: store,
		Blobs:    blobs,
		Now:      func() time.Time { return time.Now().UTC().Add(time.Hour) },
	}).Clean(ctx, now.Add(-90*24*time.Hour))
	if err != nil || deleted != 3 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	for digest, wantPresent := range map[string]bool{
		exclusive: false, otherRelease: false, strayRevision: false, shared: true, activeOnly: true, pinned: true,
	} {
		_, err := blobs.Get(ctx, revisionKey(digest))
		if present := err == nil; present != wantPresent {
			t.Errorf("revision %s present=%v want %v (err=%v)", digest[:1], present, wantPresent, err)
		}
	}
	for release, want := range map[string]int{"expired": 0, "revisions": 0, "pinned": 0, "active": 2} {
		if rows, err := store.SourceMapArtifacts(ctx, project.ID, release); err != nil || len(rows) != want {
			t.Errorf("%s metadata count=%d want %d err=%v", release, len(rows), want, err)
		}
	}
}

func TestSourceMapsSweepRespectsGracePeriod(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inFlight := digestOf('9')
	if err := blobs.Put(ctx, revisionKey(inFlight), strings.NewReader("map")); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().UTC().Add(-90 * 24 * time.Hour)
	// Within grace period: an in-flight upload whose DB upsert has not committed
	// yet must not be deleted by sweepRevisions.
	if _, err := (&SourceMaps{Metadata: store, Blobs: blobs}).Clean(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := blobs.Get(ctx, revisionKey(inFlight)); err != nil {
		t.Fatalf("recently uploaded blob was deleted during grace period: %v", err)
	}
	// Past grace period: unreferenced orphan blob is reclaimed.
	if _, err := (&SourceMaps{
		Metadata: store,
		Blobs:    blobs,
		Now:      func() time.Time { return time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Minute) },
	}).Clean(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	if _, err := blobs.Get(ctx, revisionKey(inFlight)); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("orphan blob past grace period was not deleted: err=%v", err)
	}
}

func TestSourceMapsSweepPreservesActivePinsAndReclaimsMultiBatchOrphans(t *testing.T) {
	ctx := context.Background()
	store, project, dbPath := openTestStoreWithPath(t)
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	pinnedDigest := digestOf('7')
	expiredPinDigest := digestOf('8')
	if err := blobs.Put(ctx, revisionKey(pinnedDigest), strings.NewReader("pinned")); err != nil {
		t.Fatal(err)
	}
	if err := blobs.Put(ctx, revisionKey(expiredPinDigest), strings.NewReader("expired-pin")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PinSourceMapUploads(ctx, project.ID, []string{pinnedDigest}, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PinSourceMapUploads(
		ctx,
		project.ID,
		[]string{expiredPinDigest},
		15*time.Minute,
	); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	if _, err := rawDB.ExecContext(
		ctx,
		`UPDATE source_map_upload_pins
		 SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute')
		 WHERE project_id = ? AND sha256 = ?`,
		project.ID,
		expiredPinDigest,
	); err != nil {
		t.Fatal(err)
	}
	// Seed more orphan blobs than one sweep lock batch to cover multi-batch reclamation.
	orphans := make([]string, 0, sourceMapSweepDeleteBatchSize+5)
	for i := range sourceMapSweepDeleteBatchSize + 5 {
		digest := fmt.Sprintf("%064x", i+1)
		orphans = append(orphans, digest)
		if err := blobs.Put(ctx, revisionKey(digest), strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := (&SourceMaps{
		Metadata: store,
		Blobs:    blobs,
		Now:      func() time.Time { return now },
	}).Clean(ctx, now.Add(-90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := blobs.Get(ctx, revisionKey(pinnedDigest)); err != nil {
		t.Fatalf("active pinned revision blob was deleted: %v", err)
	}
	if _, err := blobs.Get(ctx, revisionKey(expiredPinDigest)); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expired pinned blob was not deleted: err=%v", err)
	}
	for _, digest := range orphans {
		if _, err := blobs.Get(ctx, revisionKey(digest)); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan blob %s was not deleted: err=%v", digest, err)
		}
	}
}

func TestAlertEventsDeleteOnlyExpired(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	rule, err := store.CreateAlertRule(ctx, meta.AlertRuleCreate{
		ProjectSlug: project.Slug,
		Name:        "retention",
		Signal:      "metrics",
		Expression:  "up == 0",
		For:         "0s",
		Severity:    "warning",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []struct {
		fingerprint string
		updated     time.Time
	}{{"expired", now.Add(-31 * 24 * time.Hour)}, {"active", now.Add(-29 * 24 * time.Hour)}} {
		_, err := store.CreateAlertEvent(ctx, meta.AlertEventCreate{
			RuleID: rule.ID, Fingerprint: event.fingerprint, Status: "resolved", Labels: map[string]string{},
			Annotations: map[string]string{}, StartsAt: event.updated, UpdatedAt: &event.updated,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := (AlertEvents{Metadata: store}).Clean(ctx, now.Add(-30*24*time.Hour))
	if err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	events, err := store.ListAlertEvents(ctx, project.Slug, meta.AlertEventListOptions{})
	if err != nil || len(events) != 1 || events[0].Fingerprint != "active" {
		t.Fatalf("retained events=%+v err=%v", events, err)
	}
}

func TestClosedIssuesDeleteOnlyExpiredResolvedOrIgnored(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	retained := make(map[string]int)
	for _, item := range []struct {
		fingerprint string
		status      string
		seen        time.Time
	}{
		{"expired-resolved", "resolved", now.Add(-91 * 24 * time.Hour)},
		{"expired-ignored", "ignored", now.Add(-91 * 24 * time.Hour)},
		{"old-open", "open", now.Add(-91 * 24 * time.Hour)},
		{"active-resolved", "resolved", now.Add(-89 * 24 * time.Hour)},
	} {
		changes, err := store.ApplyIssueDeltas(ctx, []errortrack.IssueDelta{{
			ProjectID: project.ID, Fingerprint: item.fingerprint, Title: item.fingerprint, Level: "error",
			Count: 7, SessionBits: 42, FirstSeen: item.seen, LastSeen: item.seen, LastEventID: "event",
			AcceptedAt: item.seen,
		}})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 {
			t.Fatalf("issue changes=%+v", changes)
		}
		if _, err := store.SetIssueStatus(ctx, project.ID, changes[0].IssueID, item.status); err != nil {
			t.Fatal(err)
		}
		retained[item.fingerprint] = changes[0].IssueID
	}
	deleted, err := (ClosedIssues{Metadata: store}).Clean(ctx, now.Add(-90*24*time.Hour))
	if err != nil || deleted != 2 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	for _, fingerprint := range []string{"old-open", "active-resolved"} {
		row, err := store.GetIssue(ctx, project.ID, retained[fingerprint])
		if err != nil || row.Fingerprint != fingerprint {
			t.Fatalf("retained %s row=%+v err=%v", fingerprint, row, err)
		}
	}
}

func TestSourceMapsReclaimsOrphansForDeletedProject(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orphanKey := "sourcemaps/gone-project/revisions/" + digestOf('e') + ".map"
	if err := blobs.Put(ctx, orphanKey, strings.NewReader("map")); err != nil {
		t.Fatal(err)
	}
	if _, err := (&SourceMaps{
		Metadata: store,
		Blobs:    blobs,
		Now:      func() time.Time { return time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Minute) },
	}).Clean(ctx, time.Now().UTC().Add(-90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := blobs.Get(ctx, orphanKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("deleted project orphan source map still exists: err=%v", err)
	}
}

func TestDeletedProjectBlobsTaskCleansAllPrefixes(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	p, err := store.CreateProject(ctx, "Gone", "gone-blobs")
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{
		"profiles/gone-blobs/svc/cpu/1.pb.gz",
		"replay/gone-blobs/sess/0.json.gz",
		"sourcemaps/gone-blobs/revisions/" + digestOf('a') + ".map",
	}
	for _, key := range keys {
		if err := blobs.Put(ctx, key, strings.NewReader("data")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	cleaned, err := (&DeletedProjectBlobs{Metadata: store, Blobs: blobs}).Clean(ctx, time.Now().UTC())
	if err != nil || cleaned != 1 {
		t.Fatalf("DeletedProjectBlobs cleaned=%d err=%v want 1", cleaned, err)
	}
	for _, key := range keys {
		if _, err := blobs.Get(ctx, key); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("deleted project blob %s still exists: err=%v", key, err)
		}
	}
	pending, err := store.ListPendingDeletedProjectBlobs(ctx, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending deleted project blobs=%v err=%v", pending, err)
	}
}

func TestProfilesSweepOrphanBlobsRespectsGracePeriod(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	activeKey := "profiles/default/svc/cpu/active.pb.gz"
	orphanKey := "profiles/default/svc/cpu/orphan.pb.gz"
	goneProjectKey := "profiles/deleted-proj/svc/cpu/orphan.pb.gz"
	for _, key := range []string{activeKey, orphanKey, goneProjectKey} {
		if err := blobs.Put(ctx, key, strings.NewReader("data")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateProfileMeta(
		ctx, project.ID, "svc", meta.ProfileTypeCPU,
		now.Add(-time.Minute), now, 4,
		strings.Repeat("9", 32), strings.Repeat("a", 64), activeKey, map[string]string{},
	); err != nil {
		t.Fatal(err)
	}

	cutoff := now.Add(-7 * 24 * time.Hour)
	// Within grace period: orphan blobs must be preserved.
	if _, err := (&Profiles{Metadata: store, Blobs: blobs}).Clean(ctx, cutoff); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{activeKey, orphanKey, goneProjectKey} {
		if _, err := blobs.Get(ctx, key); err != nil {
			t.Fatalf("blob %s unexpectedly removed within grace period: %v", key, err)
		}
	}

	// Past grace period: unreferenced orphan blobs are reclaimed while active stays.
	swept, err := (&Profiles{
		Metadata: store,
		Blobs:    blobs,
		Now:      func() time.Time { return time.Now().UTC().Add(DefaultProfileGracePeriod + time.Minute) },
	}).Clean(ctx, cutoff)
	if err != nil || swept != 2 {
		t.Fatalf("past-grace profile sweep swept=%d err=%v want=2", swept, err)
	}
	if _, err := blobs.Get(ctx, activeKey); err != nil {
		t.Fatalf("active profile blob removed: %v", err)
	}
	for _, key := range []string{orphanKey, goneProjectKey} {
		if _, err := blobs.Get(ctx, key); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan profile blob %s still exists: err=%v", key, err)
		}
	}
}

type pagedObservingBlobStore struct {
	blob.Store

	mu             sync.Mutex
	maxPageSize    int
	pagesDelivered int
	events         []string
	onPage         func(pageNum int, page []blob.Object)
	onDelete       func(ctx context.Context, key string)
}

func (s *pagedObservingBlobStore) ListPages(
	ctx context.Context,
	prefix string,
	pageSize int,
	fn func([]blob.Object) (bool, error),
) error {
	return s.Store.ListPages(ctx, prefix, pageSize, func(page []blob.Object) (bool, error) {
		s.mu.Lock()
		s.pagesDelivered++
		pageNum := s.pagesDelivered
		if len(page) > s.maxPageSize {
			s.maxPageSize = len(page)
		}
		s.events = append(s.events, fmt.Sprintf("page:%d", pageNum))
		onPage := s.onPage
		s.mu.Unlock()
		if onPage != nil {
			onPage(pageNum, page)
		}
		if fn == nil {
			return false, nil
		}
		return fn(page)
	})
}

func (s *pagedObservingBlobStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.events = append(s.events, "delete")
	onDelete := s.onDelete
	s.mu.Unlock()
	if onDelete != nil {
		onDelete(ctx, key)
	}
	return s.Store.Delete(ctx, key)
}

func (s *pagedObservingBlobStore) snapshot() (pages, maxPage int, events []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pagesDelivered, s.maxPageSize, slices.Clone(s.events)
}

func assertInterleavedDeletesBeforeNextPage(t *testing.T, events []string) {
	t.Helper()
	page1Idx := slices.Index(events, "page:1")
	page2Idx := slices.Index(events, "page:2")
	if page1Idx < 0 || page2Idx < 0 {
		t.Fatalf("expected at least 2 pages in events=%v", events)
	}
	if !slices.Contains(events[page1Idx+1:page2Idx], "delete") {
		t.Fatalf("expected deletes from page 1 before page 2 was listed (no full materialization), events=%v", events)
	}
}

func TestSourceMapsSweepProcessesMultiPagePrefixWithoutMaterializingAllKeys(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	pinnedDigest := digestOf('p')
	liveDigest := digestOf('a')
	if err := localBlobs.Put(ctx, revisionKey(pinnedDigest), strings.NewReader("pinned")); err != nil {
		t.Fatal(err)
	}
	if err := localBlobs.Put(ctx, revisionKey(liveDigest), strings.NewReader("live")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PinSourceMapUploads(ctx, project.ID, []string{pinnedDigest}, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertSourceMapArtifact(
		ctx,
		project.ID,
		"v-live",
		"app.js",
		4,
		liveDigest,
		now,
	); err != nil {
		t.Fatal(err)
	}

	const pageSize = 5
	const orphanCount = 23
	orphans := make([]string, 0, orphanCount)
	for i := range orphanCount {
		digest := fmt.Sprintf("%064x", i+100)
		orphans = append(orphans, digest)
		if err := localBlobs.Put(ctx, revisionKey(digest), strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	obs := &pagedObservingBlobStore{Store: localBlobs}
	cleaner := &SourceMaps{
		Metadata:     store,
		Blobs:        obs,
		ListPageSize: pageSize,
		Now:          func() time.Time { return now },
	}
	if _, err := cleaner.Clean(ctx, now.Add(-90*24*time.Hour)); err != nil {
		t.Fatalf("Clean failed: %v", err)
	}
	pages, maxPage, events := obs.snapshot()
	if pages < 5 {
		t.Fatalf("pages=%d want >= 5", pages)
	}
	if maxPage > pageSize {
		t.Fatalf("maxPage=%d exceeded pageSize=%d", maxPage, pageSize)
	}
	assertInterleavedDeletesBeforeNextPage(t, events)
	for _, digest := range orphans {
		if _, err := localBlobs.Get(ctx, revisionKey(digest)); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan revision %s was not deleted: err=%v", digest, err)
		}
	}
	for _, keep := range []string{pinnedDigest, liveDigest} {
		if _, err := localBlobs.Get(ctx, revisionKey(keep)); err != nil {
			t.Fatalf("protected revision %s was deleted: %v", keep, err)
		}
	}
}

func TestSourceMapsSweepIsResumableAcrossContextCancellationBetweenPages(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	const pageSize = 4
	const total = 15
	orphans := make([]string, 0, total)
	for i := range total {
		digest := fmt.Sprintf("%064x", i+500)
		orphans = append(orphans, digest)
		if err := localBlobs.Put(ctx, revisionKey(digest), strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	var deletesAfterCancel int
	obs := &pagedObservingBlobStore{
		Store: localBlobs,
		onDelete: func(_ context.Context, _ string) {
			deletesAfterCancel++
			if deletesAfterCancel == pageSize {
				cancel()
			}
		},
	}
	cleaner := &SourceMaps{
		Metadata:     store,
		Blobs:        obs,
		ListPageSize: pageSize,
		Now:          func() time.Time { return now },
	}
	_, err = cleaner.Clean(cancelCtx, now.Add(-90*24*time.Hour))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	pages, _, _ := obs.snapshot()
	if pages != 1 {
		t.Fatalf("expected sweep to stop after 1 page on cancellation, got %d pages", pages)
	}

	remaining := 0
	for _, digest := range orphans {
		if _, err := localBlobs.Get(ctx, revisionKey(digest)); err == nil {
			remaining++
		}
	}
	if remaining != total-pageSize {
		t.Fatalf("remaining after cancel=%d want %d (page 1 work preserved)", remaining, total-pageSize)
	}

	// Resuming on the next tick cleans all remaining orphans cleanly and idempotently.
	if _, err := (&SourceMaps{
		Metadata:     store,
		Blobs:        localBlobs,
		ListPageSize: pageSize,
		Now:          func() time.Time { return now },
	}).Clean(ctx, now.Add(-90*24*time.Hour)); err != nil {
		t.Fatalf("resumed Clean failed: %v", err)
	}
	for _, digest := range orphans {
		if _, err := localBlobs.Get(ctx, revisionKey(digest)); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan %s survived resumed Clean: err=%v", digest, err)
		}
	}
}

func TestSourceMapsSweepDoesNotHoldLockDuringObjectDeletes(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	orphanDigest := digestOf('1')
	unrelatedDigest := digestOf('2')
	if err := localBlobs.Put(ctx, revisionKey(orphanDigest), strings.NewReader("orphan")); err != nil {
		t.Fatal(err)
	}

	deleteEntered := make(chan struct{})
	allowDelete := make(chan struct{})
	var mu sync.Mutex
	var order []string
	record := func(e string) {
		mu.Lock()
		order = append(order, e)
		mu.Unlock()
	}

	obs := &pagedObservingBlobStore{
		Store: localBlobs,
		onDelete: func(_ context.Context, key string) {
			if key == revisionKey(orphanDigest) {
				record("delete_start")
				close(deleteEntered)
				<-allowDelete
				record("delete_resume")
			}
		},
	}

	cleanErr := make(chan error, 1)
	go func() {
		_, err := (&SourceMaps{
			Metadata: store,
			Blobs:    obs,
			Now:      func() time.Time { return now },
		}).Clean(ctx, now.Add(-90*24*time.Hour))
		cleanErr <- err
	}()

	select {
	case <-deleteEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Blobs.Delete")
	}

	// Unrelated digest pin must succeed immediately while Blobs.Delete is paused,
	// proving no project lock is held across object-store I/O.
	pinCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tok, err := store.PinSourceMapUploads(pinCtx, project.ID, []string{unrelatedDigest}, 15*time.Minute)
	if err != nil {
		close(allowDelete)
		t.Fatalf("unrelated PinSourceMapUploads blocked during Blobs.Delete: %v", err)
	}
	record("unrelated_pin_ok")
	if err := store.ReleaseSourceMapUploadPins(pinCtx, project.ID, tok); err != nil {
		close(allowDelete)
		t.Fatal(err)
	}

	// Meanwhile, pinning the exact digest currently being deleted must be fenced.
	if _, err := store.PinSourceMapUploads(pinCtx, project.ID, []string{orphanDigest}, 15*time.Minute); !errors.Is(
		err,
		meta.ErrSourceMapSweepInProgress,
	) {
		close(allowDelete)
		t.Fatalf("colliding PinSourceMapUploads err=%v want ErrSourceMapSweepInProgress", err)
	}
	record("colliding_pin_fenced")

	close(allowDelete)
	if err := <-cleanErr; err != nil {
		t.Fatalf("Clean failed: %v", err)
	}

	mu.Lock()
	gotOrder := slices.Clone(order)
	mu.Unlock()
	wantOrder := []string{"delete_start", "unrelated_pin_ok", "colliding_pin_fenced", "delete_resume"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("observable order=%v want %v", gotOrder, wantOrder)
	}
}

func TestProfilesSweepOrphansMultiPageBoundedAndResumable(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	activeKey := "profiles/default/svc/cpu/active.pb.gz"
	if err := localBlobs.Put(ctx, activeKey, strings.NewReader("active")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProfileMeta(
		ctx, project.ID, "svc", meta.ProfileTypeCPU,
		now.Add(-time.Minute), now, 6,
		strings.Repeat("5", 32), strings.Repeat("b", 64), activeKey, map[string]string{},
	); err != nil {
		t.Fatal(err)
	}

	const pageSize = 5
	const orphanCount = 22
	orphans := make([]string, 0, orphanCount)
	for i := range orphanCount {
		key := fmt.Sprintf("profiles/default/svc/cpu/orphan-%03d.pb.gz", i)
		orphans = append(orphans, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	futureNow := time.Now().UTC().Add(DefaultProfileGracePeriod + time.Hour)
	cutoff := now.Add(-7 * 24 * time.Hour)

	// 1. Cancel after first page -> stops promptly, preserves page 1 deletions.
	cancelCtx, cancel := context.WithCancel(ctx)
	obsCancel := &pagedObservingBlobStore{
		Store: localBlobs,
		onPage: func(pageNum int, _ []blob.Object) {
			if pageNum == 2 {
				cancel()
			}
		},
	}
	sweptBeforeCancel, err := (&Profiles{
		Metadata:     store,
		Blobs:        obsCancel,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(cancelCtx, cutoff)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if sweptBeforeCancel == 0 || sweptBeforeCancel >= orphanCount {
		t.Fatalf("sweptBeforeCancel=%d want partial progress in (0, %d)", sweptBeforeCancel, orphanCount)
	}

	// 2. Resumed run cleans all remaining orphans page by page with interleaved deletes.
	obsResume := &pagedObservingBlobStore{Store: localBlobs}
	sweptResumed, err := (&Profiles{
		Metadata:     store,
		Blobs:        obsResume,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(ctx, cutoff)
	if err != nil {
		t.Fatalf("resumed Profiles.Clean failed: %v", err)
	}
	if sweptBeforeCancel+sweptResumed != orphanCount {
		t.Fatalf("total swept=%d+%d want %d", sweptBeforeCancel, sweptResumed, orphanCount)
	}
	pages, maxPage, events := obsResume.snapshot()
	if pages < 3 || maxPage > pageSize {
		t.Fatalf("pages=%d maxPage=%d want pages>=3 and maxPage<=%d", pages, maxPage, pageSize)
	}
	assertInterleavedDeletesBeforeNextPage(t, events)
	if _, err := localBlobs.Get(ctx, activeKey); err != nil {
		t.Fatalf("active profile blob deleted: %v", err)
	}
	for _, key := range orphans {
		if _, err := localBlobs.Get(ctx, key); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan profile blob %s still exists: err=%v", key, err)
		}
	}
}

type countingProfileOrphanStore struct {
	*meta.Store

	mu              sync.Mutex
	calls           int
	maxCandidatesIn int
	maxRowsOut      int
}

func (s *countingProfileOrphanStore) ReferencedProfileBlobKeys(
	ctx context.Context,
	projectID int,
	blobKeys []string,
) (map[string]bool, error) {
	res, err := s.Store.ReferencedProfileBlobKeys(ctx, projectID, blobKeys)
	if err == nil {
		s.mu.Lock()
		s.calls++
		if len(blobKeys) > s.maxCandidatesIn {
			s.maxCandidatesIn = len(blobKeys)
		}
		if len(res) > s.maxRowsOut {
			s.maxRowsOut = len(res)
		}
		s.mu.Unlock()
	}
	return res, err
}

func TestProfilesSweepOrphansReadsBoundedRowsPerPage(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	const totalProfiles = 120
	for i := range totalProfiles {
		key := fmt.Sprintf("profiles/default/svc/cpu/active-%03d.pb.gz", i)
		if _, err := store.CreateProfileMeta(
			ctx, project.ID, "svc", meta.ProfileTypeCPU,
			now.Add(-time.Minute), now, 6,
			fmt.Sprintf("%032x", i+1), strings.Repeat("b", 64), key, map[string]string{},
		); err != nil {
			t.Fatal(err)
		}
	}

	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		key := fmt.Sprintf("profiles/default/svc/cpu/active-%03d.pb.gz", i)
		if err := localBlobs.Put(ctx, key, strings.NewReader("active")); err != nil {
			t.Fatal(err)
		}
	}
	orphans := make([]string, 0, 8)
	for i := range 8 {
		key := fmt.Sprintf("profiles/default/svc/cpu/orphan-%03d.pb.gz", i)
		orphans = append(orphans, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	const pageSize = 5
	counting := &countingProfileOrphanStore{Store: store}
	futureNow := time.Now().UTC().Add(DefaultProfileGracePeriod + time.Hour)
	swept, err := (&Profiles{
		Metadata:     counting,
		Blobs:        localBlobs,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(ctx, now.Add(-7*24*time.Hour))
	if err != nil || swept != len(orphans) {
		t.Fatalf("swept=%d err=%v want %d", swept, err, len(orphans))
	}
	if counting.calls < 4 {
		t.Fatalf("expected >=4 paged profile lookups, got %d", counting.calls)
	}
	if counting.maxCandidatesIn > pageSize || counting.maxRowsOut > pageSize {
		t.Fatalf(
			"per-page profile lookup grew past pageSize=%d: maxCandidatesIn=%d maxRowsOut=%d (totalProfiles=%d)",
			pageSize,
			counting.maxCandidatesIn,
			counting.maxRowsOut,
			totalProfiles,
		)
	}
}

type countingSourceMapStore struct {
	*meta.Store

	mu              sync.Mutex
	calls           int
	maxCandidatesIn int
	maxRowsOut      int
	lastClaimToken  string
}

func (s *countingSourceMapStore) ReferencedSourceMapDigests(
	ctx context.Context,
	projectID int,
	candidates []string,
) (map[string]bool, error) {
	res, err := s.Store.ReferencedSourceMapDigests(ctx, projectID, candidates)
	if err == nil {
		s.mu.Lock()
		s.calls++
		if len(candidates) > s.maxCandidatesIn {
			s.maxCandidatesIn = len(candidates)
		}
		if len(res) > s.maxRowsOut {
			s.maxRowsOut = len(res)
		}
		s.mu.Unlock()
	}
	return res, err
}

func (s *countingSourceMapStore) ClaimSourceMapOrphans(
	ctx context.Context,
	projectID int,
	digests []string,
	ttl time.Duration,
) (string, []string, error) {
	tok, claimed, err := s.Store.ClaimSourceMapOrphans(ctx, projectID, digests, ttl)
	if err == nil && tok != "" {
		s.mu.Lock()
		s.lastClaimToken = tok
		s.mu.Unlock()
	}
	return tok, claimed, err
}

func TestSourceMapsSweepReadsBoundedRowsPerPage(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)

	const totalArtifacts = 120
	for i := range totalArtifacts {
		digest := fmt.Sprintf("%064x", i+1)
		if err := store.UpsertSourceMapArtifact(
			ctx,
			project.ID,
			fmt.Sprintf("v-%03d", i/10),
			fmt.Sprintf("chunk-%03d.js", i),
			10,
			digest,
			now,
		); err != nil {
			t.Fatal(err)
		}
	}

	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		digest := fmt.Sprintf("%064x", i+1)
		if err := localBlobs.Put(ctx, revisionKey(digest), strings.NewReader("live")); err != nil {
			t.Fatal(err)
		}
	}
	orphans := make([]string, 0, 8)
	for i := range 8 {
		digest := fmt.Sprintf("%064x", 1000+i)
		orphans = append(orphans, digest)
		if err := localBlobs.Put(ctx, revisionKey(digest), strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	const pageSize = 5
	counting := &countingSourceMapStore{Store: store}
	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	if _, err := (&SourceMaps{
		Metadata:     counting,
		Blobs:        localBlobs,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(ctx, now.Add(-90*24*time.Hour)); err != nil {
		t.Fatalf("Clean failed: %v", err)
	}
	if counting.calls < 4 {
		t.Fatalf("expected >=4 paged source map lookups, got %d", counting.calls)
	}
	if counting.maxCandidatesIn > pageSize || counting.maxRowsOut > pageSize {
		t.Fatalf(
			"per-page source map lookup grew past pageSize=%d: maxCandidatesIn=%d maxRowsOut=%d (totalArtifacts=%d)",
			pageSize,
			counting.maxCandidatesIn,
			counting.maxRowsOut,
			totalArtifacts,
		)
	}
	for _, digest := range orphans {
		if _, err := localBlobs.Get(ctx, revisionKey(digest)); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan source map %s still exists: err=%v", digest, err)
		}
	}
}

type orderedListBlobStore struct {
	blob.Store
	order []string
}

func (s *orderedListBlobStore) ListPages(
	ctx context.Context,
	prefix string,
	pageSize int,
	fn func([]blob.Object) (bool, error),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pageSize <= 0 {
		pageSize = blob.DefaultListPageSize
	}
	byKey := make(map[string]blob.Object)
	if err := s.Store.ListPages(ctx, prefix, blob.DefaultListPageSize, func(page []blob.Object) (bool, error) {
		for _, obj := range page {
			byKey[obj.Key] = obj
		}
		return true, nil
	}); err != nil {
		return err
	}
	ordered := make([]blob.Object, 0, len(byKey))
	for _, key := range s.order {
		if obj, ok := byKey[key]; ok {
			ordered = append(ordered, obj)
			delete(byKey, key)
		}
	}
	if len(byKey) > 0 {
		rest := make([]string, 0, len(byKey))
		for key := range byKey {
			rest = append(rest, key)
		}
		slices.Sort(rest)
		for _, key := range rest {
			ordered = append(ordered, byKey[key])
		}
	}
	if fn == nil {
		return nil
	}
	for start := 0; start < len(ordered); start += pageSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		cont, err := fn(ordered[start:min(start+pageSize, len(ordered))])
		if err != nil || !cont {
			return err
		}
	}
	return nil
}

func TestSourceMapsSweepContinuesPastFailingDeleteAndStillPrunes(t *testing.T) {
	ctx := context.Background()
	store, defaultProj, dbPath := openTestStoreWithPath(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Create 6 projects, each with 1 past-grace orphan blob; project 0's key is permanently undeletable.
	slugs := make([]string, 0, 6)
	keys := make([]string, 0, 6)
	for i := range 6 {
		slug := fmt.Sprintf("proj-%02d", i)
		if _, err := store.CreateProject(ctx, slug, slug); err != nil {
			t.Fatal(err)
		}
		slugs = append(slugs, slug)
		key := fmt.Sprintf("sourcemaps/%s/revisions/%064x.map", slug, i+1)
		keys = append(keys, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	// Seed an expired upload pin and an expired sweep claim to verify both pruners still run.
	if _, err := store.PinSourceMapUploads(ctx, defaultProj.ID, []string{digestOf('a')}, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ClaimSourceMapOrphans(
		ctx,
		defaultProj.ID,
		[]string{digestOf('b')},
		5*time.Minute,
	); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	for _, q := range []string{
		`UPDATE source_map_upload_pins SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute')`,
		`UPDATE source_map_sweep_claims SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute')`,
	} {
		if _, err := rawDB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	orderedBlobs := &orderedListBlobStore{Store: localBlobs, order: keys}
	_, err = (&SourceMaps{
		Metadata:     store,
		Blobs:        &failingKeyBlobStore{Store: orderedBlobs, failKey: keys[0]},
		ListPageSize: 1,
		Now:          func() time.Time { return futureNow },
	}).Clean(ctx, futureNow.Add(-90*24*time.Hour))
	if err == nil {
		t.Fatal("expected joined error for permanently failing key")
	}

	// Project 0's undeletable orphan remains; all 5 other projects' orphans must be swept.
	if _, err := localBlobs.Get(ctx, keys[0]); err != nil {
		t.Fatalf("expected undeletable key %s to remain, got err=%v", keys[0], err)
	}
	for i := 1; i < len(keys); i++ {
		if _, err := localBlobs.Get(ctx, keys[i]); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("later project %s orphan %s was starved by earlier failure: err=%v", slugs[i], keys[i], err)
		}
	}

	// Both pruners must have executed despite the delete error.
	var pinCount, claimCount int
	if err := rawDB.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM source_map_upload_pins WHERE project_id = ?`,
		defaultProj.ID,
	).Scan(&pinCount); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM source_map_sweep_claims WHERE project_id = ?`,
		defaultProj.ID,
	).Scan(&claimCount); err != nil {
		t.Fatal(err)
	}
	if pinCount != 0 || claimCount != 0 {
		t.Fatalf("pruners skipped after delete error: pinCount=%d claimCount=%d want 0, 0", pinCount, claimCount)
	}
}

type capturedLogRecord struct {
	level   slog.Level
	message string
	attrs   map[string]string
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *capturingLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{level: r.Level, message: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}
func (h *capturingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(string) slog.Handler      { return h }

func TestSourceMapsSweepLogsWarningOnLostClaimWithoutLeakingFullToken(t *testing.T) {
	ctx := context.Background()
	store, project, dbPath := openTestStoreWithPath(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	orphanDigest := digestOf('7')
	if err := localBlobs.Put(ctx, revisionKey(orphanDigest), strings.NewReader("orphan")); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()

	// Simulate the claim expiring and getting pruned while Blobs.Delete is running.
	obsBlobs := &pagedObservingBlobStore{
		Store: localBlobs,
		onDelete: func(ctx context.Context, _ string) {
			if _, err := rawDB.ExecContext(
				ctx,
				`DELETE FROM source_map_sweep_claims WHERE project_id = ? AND sha256 = ?`,
				project.ID,
				orphanDigest,
			); err != nil {
				t.Errorf("delete claim during test: %v", err)
			}
		},
	}

	counting := &countingSourceMapStore{Store: store}
	logCapture := &capturingLogHandler{}
	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	if _, err := (&SourceMaps{
		Metadata: counting,
		Blobs:    obsBlobs,
		Logger:   slog.New(logCapture),
		Now:      func() time.Time { return futureNow },
	}).Clean(ctx, futureNow.Add(-90*24*time.Hour)); err != nil {
		t.Fatalf("Clean err=%v", err)
	}

	fullToken := counting.lastClaimToken
	if len(fullToken) < 16 {
		t.Fatalf("expected non-empty full claim token, got %q", fullToken)
	}
	wantPrefix := claimTokenPrefix(fullToken)

	var found bool
	for _, rec := range logCapture.records {
		if rec.level != slog.LevelWarn || !strings.Contains(rec.message, "claim lost") {
			continue
		}
		found = true
		if rec.attrs["project"] != project.Slug {
			t.Fatalf("warn log project=%q want %q", rec.attrs["project"], project.Slug)
		}
		if !strings.Contains(rec.attrs["digests"], orphanDigest) {
			t.Fatalf("warn log digests=%q missing %s", rec.attrs["digests"], orphanDigest)
		}
		if rec.attrs["claim_token_prefix"] != wantPrefix {
			t.Fatalf("warn log claim_token_prefix=%q want %q", rec.attrs["claim_token_prefix"], wantPrefix)
		}
		for k, v := range rec.attrs {
			if strings.Contains(v, fullToken) {
				t.Fatalf("warn log leaked full claim token in attr %q: %q", k, v)
			}
		}
	}
	if !found {
		t.Fatalf("expected slog.Warn on lost claim, got records=%+v", logCapture.records)
	}
}

type scriptedDeleteBlobStore struct {
	blob.Store
	onDelete func(ctx context.Context, key string) error
}

func (s *scriptedDeleteBlobStore) Delete(ctx context.Context, key string) error {
	if s.onDelete != nil {
		return s.onDelete(ctx, key)
	}
	return s.Store.Delete(ctx, key)
}

func TestSourceMapsSweepFailedDeleteKeepsFailedDigestFencedAndReleasesOthers(t *testing.T) {
	ctx := context.Background()
	store, project, dbPath := openTestStoreWithPath(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	digests := []string{digestOf('1'), digestOf('2'), digestOf('3')}
	orderedKeys := make([]string, 0, len(digests))
	for _, d := range digests {
		key := revisionKey(d)
		orderedKeys = append(orderedKeys, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	failedDigest := digests[1]
	var attempted []string
	blobs := &scriptedDeleteBlobStore{
		Store: &orderedListBlobStore{Store: localBlobs, order: orderedKeys},
		onDelete: func(ctx context.Context, key string) error {
			digest := strings.TrimSuffix(strings.TrimPrefix(key, "sourcemaps/default/revisions/"), ".map")
			attempted = append(attempted, digest)
			if digest == failedDigest {
				return errors.New("simulated mid-batch delete error")
			}
			return localBlobs.Delete(ctx, key)
		},
	}

	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	_, err = (&SourceMaps{
		Metadata:      store,
		Blobs:         blobs,
		SweepClaimTTL: 5 * time.Minute,
		Now:           func() time.Time { return futureNow },
	}).Clean(ctx, futureNow.Add(-90*24*time.Hour))
	if err == nil {
		t.Fatal("expected error from mid-batch delete failure")
	}
	if !slices.Equal(attempted, digests) {
		t.Fatalf("attempted deletes=%v want all batch digests %v", attempted, digests)
	}

	// 1. Every healthy digest (both before and after the failure) is deleted and released.
	for _, d := range []string{digests[0], digests[2]} {
		if _, err := localBlobs.Get(ctx, revisionKey(d)); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("healthy digest %s blob still exists: err=%v", d, err)
		}
		if tok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d}, time.Minute); err != nil {
			t.Fatalf("healthy digest %s stayed fenced: err=%v", d, err)
		} else {
			_ = store.ReleaseSourceMapUploadPins(ctx, project.ID, tok)
		}
	}

	// 2. Failed delete digest: blob remains AND stays fenced until TTL expiry.
	if _, err := localBlobs.Get(ctx, revisionKey(failedDigest)); err != nil {
		t.Fatalf("failed digest blob missing: err=%v", err)
	}
	if _, err := store.PinSourceMapUploads(
		ctx,
		project.ID,
		[]string{failedDigest},
		time.Minute,
	); !errors.Is(err, meta.ErrSourceMapSweepInProgress) {
		t.Fatalf("failed delete digest was NOT kept fenced: err=%v want ErrSourceMapSweepInProgress", err)
	}

	// 3. Once the failed digest's claim TTL expires, pins succeed again.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	if _, err := rawDB.ExecContext(
		ctx,
		`UPDATE source_map_sweep_claims SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute')
		 WHERE project_id = ? AND sha256 = ?`,
		project.ID,
		failedDigest,
	); err != nil {
		t.Fatal(err)
	}
	if tok, err := store.PinSourceMapUploads(ctx, project.ID, []string{failedDigest}, time.Minute); err != nil {
		t.Fatalf("pin after failed digest claim TTL expiry failed: err=%v", err)
	} else {
		_ = store.ReleaseSourceMapUploadPins(ctx, project.ID, tok)
	}
}

func TestSourceMapsSweepFirstKeyDeleteErrorDoesNotStarveRestOfBatch(t *testing.T) {
	ctx := context.Background()
	store, project, dbPath := openTestStoreWithPath(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	digests := make([]string, 0, sourceMapSweepDeleteBatchSize)
	orderedKeys := make([]string, 0, sourceMapSweepDeleteBatchSize)
	for i := range sourceMapSweepDeleteBatchSize {
		d := fmt.Sprintf("%064x", i+1)
		key := revisionKey(d)
		digests = append(digests, d)
		orderedKeys = append(orderedKeys, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	failingKey := orderedKeys[0]
	failingDigest := digests[0]
	attempts := make(map[string]int, len(digests))
	blobs := &scriptedDeleteBlobStore{
		Store: &orderedListBlobStore{Store: localBlobs, order: orderedKeys},
		onDelete: func(ctx context.Context, key string) error {
			digest := strings.TrimSuffix(strings.TrimPrefix(key, "sourcemaps/default/revisions/"), ".map")
			attempts[digest]++
			if key == failingKey {
				return errors.New("permanent delete error on first key")
			}
			return localBlobs.Delete(ctx, key)
		},
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()

	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	cleaner := &SourceMaps{
		Metadata:      store,
		Blobs:         blobs,
		SweepClaimTTL: 5 * time.Minute,
		Now:           func() time.Time { return futureNow },
	}

	const ticks = 3
	for tick := 1; tick <= ticks; tick++ {
		if _, err := cleaner.Clean(ctx, futureNow.Add(-90*24*time.Hour)); err == nil {
			t.Fatalf("tick %d: expected error for permanently failing first key", tick)
		}
		// After tick 1 (and every subsequent tick), only the failing first key remains.
		if _, err := localBlobs.Get(ctx, failingKey); err != nil {
			t.Fatalf("tick %d: failing key missing: %v", tick, err)
		}
		if _, err := store.PinSourceMapUploads(
			ctx,
			project.ID,
			[]string{failingDigest},
			time.Minute,
		); !errors.Is(err, meta.ErrSourceMapSweepInProgress) {
			t.Fatalf("tick %d: failing key not fenced: err=%v", tick, err)
		}
		for _, d := range digests[1:] {
			if _, err := localBlobs.Get(ctx, revisionKey(d)); !errors.Is(err, blob.ErrNotFound) {
				t.Fatalf("tick %d: healthy orphan %s was starved by first failing key: err=%v", tick, d, err)
			}
			if attempts[d] != 1 {
				t.Fatalf("tick %d: healthy orphan %s delete attempts=%d want 1", tick, d, attempts[d])
			}
		}
		if attempts[failingDigest] != tick {
			t.Fatalf("tick %d: failing digest attempts=%d want %d", tick, attempts[failingDigest], tick)
		}
		// Expire claims between hourly ticks so the failing key is re-claimed on the next tick.
		if _, err := rawDB.ExecContext(
			ctx,
			`UPDATE source_map_sweep_claims SET expires_at = strftime('%Y-%m-%d %H:%M:%f', 'now', '-1 minute')
			 WHERE project_id = ?`,
			project.ID,
		); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSourceMapsSweepBoundsReturnedErrorsWhenAllDeletesFail(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const totalOrphans = sourceMapSweepDeleteBatchSize + 9 // 25 orphans across 2 batches
	orderedKeys := make([]string, 0, totalOrphans)
	keyIdx := make(map[string]int, totalOrphans)
	for i := range totalOrphans {
		d := fmt.Sprintf("%064x", i+1)
		key := revisionKey(d)
		orderedKeys = append(orderedKeys, key)
		keyIdx[key] = i
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	deleteAttempts := 0
	blobs := &scriptedDeleteBlobStore{
		Store: &orderedListBlobStore{Store: localBlobs, order: orderedKeys},
		onDelete: func(_ context.Context, key string) error {
			deleteAttempts++
			return fmt.Errorf("denied-%02d", keyIdx[key])
		},
	}

	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	_, err = (&SourceMaps{
		Metadata:      store,
		Blobs:         blobs,
		SweepClaimTTL: 5 * time.Minute,
		Now:           func() time.Time { return futureNow },
	}).Clean(ctx, futureNow.Add(-90*24*time.Hour))
	if err == nil {
		t.Fatal("expected error when every delete fails")
	}
	if deleteAttempts != totalOrphans {
		t.Fatalf(
			"deleteAttempts=%d want %d (must continue past per-digest delete failures)",
			deleteAttempts,
			totalOrphans,
		)
	}
	const wantMaxErrors = 8
	msg := err.Error()
	if !strings.Contains(msg, "denied-00") {
		t.Fatalf("returned error missing literal first error %q: %s", "denied-00", msg)
	}
	for i := range wantMaxErrors {
		want := fmt.Sprintf("denied-%02d", i)
		if !strings.Contains(msg, want) {
			t.Fatalf("returned error missing kept error %q: %s", want, msg)
		}
	}
	for i := wantMaxErrors; i < totalOrphans; i++ {
		unwanted := fmt.Sprintf("denied-%02d", i)
		if strings.Contains(msg, unwanted) {
			t.Fatalf("returned error was not bounded; unexpectedly contained %q: %s", unwanted, msg)
		}
	}
	wantOmitted := fmt.Sprintf("%d more source map sweep errors omitted", totalOrphans-wantMaxErrors)
	if !strings.Contains(msg, wantOmitted) {
		t.Fatalf("returned error missing omitted count %q: %s", wantOmitted, msg)
	}
}

func TestSourceMapsSweepDeleteBudgetStopsStartingNewDeletes(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	digests := []string{digestOf('a'), digestOf('b'), digestOf('c'), digestOf('d')}
	for _, d := range digests {
		if err := localBlobs.Put(ctx, revisionKey(d), strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	const claimTTL = 200 * time.Millisecond
	startedAt := time.Now()
	deleteCalls := 0
	var observedDeadline time.Time
	blobs := &scriptedDeleteBlobStore{
		Store: localBlobs,
		onDelete: func(delCtx context.Context, key string) error {
			deleteCalls++
			if dl, ok := delCtx.Deadline(); ok {
				observedDeadline = dl
			}
			// Wait until the claimTTL - margin delete budget expires before returning
			// success for the first delete, so the loop must not start delete #2.
			<-delCtx.Done()
			return localBlobs.Delete(context.Background(), key)
		},
	}

	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	_, err = (&SourceMaps{
		Metadata:      store,
		Blobs:         blobs,
		SweepClaimTTL: claimTTL,
		Now:           func() time.Time { return futureNow },
	}).Clean(ctx, futureNow.Add(-90*24*time.Hour))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded when delete budget exhausted, got %v", err)
	}
	if deleteCalls != 1 {
		t.Fatalf("deleteCalls=%d want 1 (loop must stop starting new deletes once budget exhausted)", deleteCalls)
	}
	// Budget must leave a margin strictly before claimTTL expires.
	if observedDeadline.IsZero() || !observedDeadline.Before(startedAt.Add(claimTTL)) {
		t.Fatalf(
			"deleteCtx deadline=%v was not strictly before startedAt+claimTTL=%v",
			observedDeadline,
			startedAt.Add(claimTTL),
		)
	}
	// Both the completed first delete and all unstarted tail digests must be released.
	for _, d := range digests {
		if tok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d}, time.Minute); err != nil {
			t.Fatalf("digest %s remained fenced after budget stop: err=%v", d, err)
		} else {
			_ = store.ReleaseSourceMapUploadPins(ctx, project.ID, tok)
		}
	}
}

func TestSourceMapsSweepKeepsTimedOutOrCancelledDeleteFenced(t *testing.T) {
	for _, tc := range []struct {
		name            string
		parentCancelled bool
		wantDeleteErr   error
	}{
		{name: "deadline_exceeded", parentCancelled: false, wantDeleteErr: context.DeadlineExceeded},
		{name: "parent_canceled", parentCancelled: true, wantDeleteErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store, project := openTestStore(t)
			// Control the database lease separately from the Go delete deadline.
			const claimTTL = 4 * time.Second
			dbNow := time.Now().UTC().Truncate(time.Millisecond)
			store.SetDatabaseClockForTest(func() time.Time { return dbNow })
			defer store.SetDatabaseClockForTest(nil)
			localBlobs, err := blob.NewLocal(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			digest := digestOf('1')
			key := revisionKey(digest)
			if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
				t.Fatal(err)
			}

			now := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
			// Only the delete budget uses Go timers. Keep filesystem timestamps in real time.
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				var observedDeleteErr error
				blobs := &scriptedDeleteBlobStore{
					Store: localBlobs,
					onDelete: func(delCtx context.Context, _ string) error {
						if tc.parentCancelled {
							cancel()
						}
						<-delCtx.Done()
						observedDeleteErr = delCtx.Err()
						return observedDeleteErr // the RPC may still be applied by the object store
					},
				}
				start := time.Now()
				_, cleanErr := (&SourceMaps{
					Metadata:      store,
					Blobs:         blobs,
					SweepClaimTTL: claimTTL,
					Now:           func() time.Time { return now },
				}).Clean(ctx, now.Add(-90*24*time.Hour))

				if elapsed := time.Since(start); !tc.parentCancelled && (elapsed <= 0 || elapsed >= claimTTL) {
					t.Fatalf("delete timeout after %v must fall inside claim TTL %v", elapsed, claimTTL)
				}
				if !errors.Is(observedDeleteErr, tc.wantDeleteErr) {
					t.Fatalf("observedDeleteErr=%v want %v", observedDeleteErr, tc.wantDeleteErr)
				}
				if !tc.parentCancelled && !errors.Is(cleanErr, context.DeadlineExceeded) {
					t.Fatalf("Clean err=%v want %v", cleanErr, context.DeadlineExceeded)
				}
			})

			dbNow = dbNow.Add(claimTTL - time.Millisecond)
			// The digest must remain fenced so a concurrent upload cannot pin, write,
			// and commit it while the timed-out or cancelled delete may still land.
			if _, err := store.PinSourceMapUploads(
				context.Background(),
				project.ID,
				[]string{digest},
				time.Minute,
			); !errors.Is(err, meta.ErrSourceMapSweepInProgress) {
				t.Fatalf(
					"parentCancelled=%v: in-flight delete lost its fence: err=%v",
					tc.parentCancelled,
					err,
				)
			}

			// Simulate the object store applying the late delete while fenced.
			if err := localBlobs.Delete(context.Background(), key); err != nil {
				t.Fatal(err)
			}

			// Once the sweep claim TTL expires, a retried upload pins, writes, and
			// commits the same digest cleanly, and the committed blob is preserved.
			dbNow = dbNow.Add(time.Millisecond)
			pinToken, err := store.PinSourceMapUploads(context.Background(), project.ID, []string{digest}, time.Minute)
			if err != nil {
				t.Fatalf("pin after claim TTL expiry failed: %v", err)
			}
			defer func() { _ = store.ReleaseSourceMapUploadPins(context.Background(), project.ID, pinToken) }()

			const committedBody = "re-uploaded-source-map"
			if err := localBlobs.Put(context.Background(), key, strings.NewReader(committedBody)); err != nil {
				t.Fatal(err)
			}
			if err := store.CommitPinnedSourceMapArtifacts(
				context.Background(),
				project.ID,
				"v2.0.0",
				pinToken,
				[]meta.SourceMapArtifactInput{{Filename: "app.js", Size: int64(len(committedBody)), SHA256: digest}},
				100,
				1<<20,
				now,
			); err != nil {
				t.Fatalf("CommitPinnedSourceMapArtifacts failed: %v", err)
			}
			rc, err := localBlobs.Get(context.Background(), key)
			if err != nil {
				t.Fatalf("committed blob missing after retry upload: %v", err)
			}
			got, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != committedBody {
				t.Fatalf("committed blob content=%q want %q", string(got), committedBody)
			}
		})
	}
}

type delayedClaimSourceMapStore struct {
	*meta.Store
	delay time.Duration
}

func (s *delayedClaimSourceMapStore) ClaimSourceMapOrphans(
	ctx context.Context,
	projectID int,
	digests []string,
	ttl time.Duration,
) (string, []string, error) {
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-timer.C:
		}
	}
	return s.Store.ClaimSourceMapOrphans(ctx, projectID, digests, ttl)
}

func TestSourceMapsSweepDeleteBudgetStartsBeforeClaim(t *testing.T) {
	ctx := context.Background()
	store, project := openTestStore(t)
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	digests := []string{digestOf('1'), digestOf('2')}
	for _, d := range digests {
		if err := localBlobs.Put(ctx, revisionKey(d), strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	const claimTTL = 300 * time.Millisecond // deleteBudget = 150ms
	deleteCalls := 0
	blobs := &scriptedDeleteBlobStore{
		Store: localBlobs,
		onDelete: func(delCtx context.Context, key string) error {
			deleteCalls++
			return localBlobs.Delete(delCtx, key)
		},
	}

	futureNow := time.Now().UTC().Add(DefaultSourceMapGracePeriod + time.Hour)
	_, err = (&SourceMaps{
		Metadata:      &delayedClaimSourceMapStore{Store: store, delay: 180 * time.Millisecond},
		Blobs:         blobs,
		SweepClaimTTL: claimTTL,
		Now:           func() time.Time { return futureNow },
	}).Clean(ctx, futureNow.Add(-90*24*time.Hour))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded when claim exhausts delete budget, got %v", err)
	}
	if deleteCalls != 0 {
		t.Fatalf("deleteCalls=%d want 0 (delete budget must start before ClaimSourceMapOrphans)", deleteCalls)
	}
	for _, d := range digests {
		if _, err := localBlobs.Get(ctx, revisionKey(d)); err != nil {
			t.Fatalf("orphan %s should remain untouched when zero deletes started: %v", d, err)
		}
		if tok, err := store.PinSourceMapUploads(ctx, project.ID, []string{d}, time.Minute); err != nil {
			t.Fatalf("unstarted digest %s remained fenced after budget stop: err=%v", d, err)
		} else {
			_ = store.ReleaseSourceMapUploadPins(ctx, project.ID, tok)
		}
	}
}
