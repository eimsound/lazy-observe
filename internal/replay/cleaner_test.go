package replay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eimsound/lazy-observe/internal/blob"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func TestCleanerDeletesOnlyExpiredReplay(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	if err := store.UpsertReplaySession(
		ctx,
		project.ID,
		"expired",
		now.Add(-73*time.Hour),
		now.Add(-73*time.Hour),
		1,
		3,
		false,
		"",
		"",
	); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertReplaySession(
		ctx,
		project.ID,
		"active",
		now.Add(-71*time.Hour),
		now.Add(-71*time.Hour),
		1,
		3,
		false,
		"",
		"",
	); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.Put(ctx, "replay/default/expired/0.json.gz", strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	if err := blobs.Put(ctx, "replay/default/active/0.json.gz", strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}

	cleaner := &Cleaner{Metadata: store, Blobs: blobs}
	deleted, err := cleaner.Clean(ctx, now.Add(-72*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("deleted=%d, want 1", deleted)
	}
	if _, err := store.GetReplaySession(ctx, project.ID, "expired"); !meta.IsNotFound(err) {
		t.Fatalf("expired metadata error=%v", err)
	}
	if _, err := blobs.Get(ctx, "replay/default/expired/0.json.gz"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("expired blob error=%v", err)
	}
	if _, err := store.GetReplaySession(ctx, project.ID, "active"); err != nil {
		t.Fatalf("active metadata: %v", err)
	}
	r, err := blobs.Get(ctx, "replay/default/active/0.json.gz")
	if err != nil {
		t.Fatalf("active blob: %v", err)
	}
	r.Close()
}

type failingPrefixBlobStore struct {
	blob.Store
	failPrefix string
}

func (f *failingPrefixBlobStore) DeletePrefix(ctx context.Context, prefix string) error {
	if prefix == f.failPrefix {
		return errors.New("simulated s3 failure")
	}
	return f.Store.DeletePrefix(ctx, prefix)
}

func TestCleanerContinuesPastSingleRowError(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"bad-sess", "good-sess"} {
		if err := store.UpsertReplaySession(
			ctx, project.ID, id, now.Add(-73*time.Hour), now.Add(-73*time.Hour), 1, 3, false, "", "",
		); err != nil {
			t.Fatal(err)
		}
	}
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := localBlobs.Put(ctx, "replay/default/bad-sess/0.json.gz", strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	if err := localBlobs.Put(ctx, "replay/default/good-sess/0.json.gz", strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}

	cleaner := &Cleaner{
		Metadata: store,
		Blobs:    &failingPrefixBlobStore{Store: localBlobs, failPrefix: "replay/default/bad-sess/"},
	}
	deleted, err := cleaner.Clean(ctx, now.Add(-72*time.Hour))
	if err == nil {
		t.Fatal("expected aggregated error for failing row")
	}
	if deleted != 1 {
		t.Fatalf("deleted=%d want=1", deleted)
	}
	if _, err := store.GetReplaySession(ctx, project.ID, "good-sess"); !meta.IsNotFound(err) {
		t.Fatalf("good-sess should have been deleted despite earlier failure, err=%v", err)
	}
	if _, err := store.GetReplaySession(ctx, project.ID, "bad-sess"); err != nil {
		t.Fatalf("bad-sess metadata should remain for retry, err=%v", err)
	}
}

func TestCleanerSkipsSessionWithRecentSegmentAndPreservesRefreshedMetadata(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.UpsertReplaySession(
		ctx, project.ID, "recent-blob-sess", now.Add(-73*time.Hour), now.Add(-73*time.Hour), 1, 3, false, "", "",
	); err != nil {
		t.Fatal(err)
	}
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := blobs.Put(ctx, "replay/default/recent-blob-sess/1.json.gz", strings.NewReader("fresh")); err != nil {
		t.Fatal(err)
	}

	// Within grace period: newly arrived segment protects the session from cleanup.
	cleaner := &Cleaner{Metadata: store, Blobs: blobs, GracePeriod: DefaultGracePeriod}
	deleted, err := cleaner.Clean(ctx, now.Add(-72*time.Hour))
	if err != nil || deleted != 0 {
		t.Fatalf("grace-period cleanup deleted=%d err=%v want 0", deleted, err)
	}
	if _, err := blobs.Get(ctx, "replay/default/recent-blob-sess/1.json.gz"); err != nil {
		t.Fatalf("recent segment blob was unexpectedly deleted: %v", err)
	}
	if _, err := store.GetReplaySession(ctx, project.ID, "recent-blob-sess"); err != nil {
		t.Fatalf("recent session metadata was unexpectedly deleted: %v", err)
	}

	// Conditional metadata delete: if last_seen_at refreshed after candidate listing,
	// DeleteExpiredReplaySession refuses to delete the active session row.
	if err := store.UpsertReplaySession(
		ctx, project.ID, "recent-blob-sess", now.Add(-73*time.Hour), now, 2, 10, false, "", "",
	); err != nil {
		t.Fatal(err)
	}
	sess, err := store.GetReplaySession(ctx, project.ID, "recent-blob-sess")
	if err != nil {
		t.Fatal(err)
	}
	removed, err := store.DeleteExpiredReplaySession(ctx, sess.ID, now.Add(-72*time.Hour))
	if err != nil || removed {
		t.Fatalf("DeleteExpiredReplaySession removed=%v err=%v want false", removed, err)
	}
	if _, err := store.GetReplaySession(ctx, project.ID, "recent-blob-sess"); err != nil {
		t.Fatalf("refreshed session was deleted: %v", err)
	}
}

func TestCleanerSweepsOrphanReplayBlobsAndPreservesLegacySessions(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Now().UTC().Truncate(time.Second)

	// Committed session with replay_segments row for seq 0.
	if _, err := store.UpsertReplaySegment(ctx, meta.ReplaySegmentInput{
		ProjectID:     project.ID,
		SessionID:     "committed-sess",
		Seq:           0,
		StartedAt:     now.Add(-time.Hour),
		LastSeenAt:    now.Add(-time.Hour),
		EventCount:    1,
		SizeBytes:     4,
		PayloadSHA256: strings.Repeat("a", 64),
		MarkersJSON:   "[]",
	}); err != nil {
		t.Fatal(err)
	}
	// Legacy session without replay_segments rows.
	if err := store.UpsertReplaySession(
		ctx, project.ID, "legacy-sess", now.Add(-time.Hour), now.Add(-time.Hour), 1, 4, false, "", "",
	); err != nil {
		t.Fatal(err)
	}

	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	committedKey := "replay/default/committed-sess/0.json.gz"
	uncommittedSeqKey := "replay/default/committed-sess/99.json.gz"
	orphanSessionKey := "replay/default/ghost-sess/0.json.gz"
	legacyKey := "replay/default/legacy-sess/0.json.gz"
	for _, key := range []string{committedKey, uncommittedSeqKey, orphanSessionKey, legacyKey} {
		if err := blobs.Put(ctx, key, strings.NewReader("blob")); err != nil {
			t.Fatal(err)
		}
	}

	cutoff := now.Add(-72 * time.Hour)
	// Within grace period: nothing swept.
	if cleaned, err := (&Cleaner{Metadata: store, Blobs: blobs}).Clean(ctx, cutoff); err != nil || cleaned != 0 {
		t.Fatalf("within-grace cleaned=%d err=%v want 0", cleaned, err)
	}
	// Past grace period: orphan session blob and uncommitted seq blob are swept;
	// committed segment and legacy session blob remain intact.
	cleaned, err := (&Cleaner{
		Metadata: store,
		Blobs:    blobs,
		Now:      func() time.Time { return time.Now().UTC().Add(DefaultGracePeriod + time.Minute) },
	}).Clean(ctx, cutoff)
	if err != nil || cleaned != 2 {
		t.Fatalf("past-grace cleaned=%d err=%v want 2", cleaned, err)
	}
	for _, keep := range []string{committedKey, legacyKey} {
		if _, err := blobs.Get(ctx, keep); err != nil {
			t.Fatalf("expected blob %s to remain: %v", keep, err)
		}
	}
	for _, gone := range []string{uncommittedSeqKey, orphanSessionKey} {
		if _, err := blobs.Get(ctx, gone); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan blob %s still exists: err=%v", gone, err)
		}
	}
}

type pagedObservingBlobStore struct {
	blob.Store

	mu             sync.Mutex
	pagesDelivered int
	maxPageSize    int
	events         []string
	onPage         func(pageNum int)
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
			onPage(pageNum)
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
	s.mu.Unlock()
	return s.Store.Delete(ctx, key)
}

func (s *pagedObservingBlobStore) snapshot() (pages, maxPage int, events []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pagesDelivered, s.maxPageSize, slices.Clone(s.events)
}

func TestCleanerSweepOrphansMultiPageBoundedAndResumable(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := store.UpsertReplaySegment(ctx, meta.ReplaySegmentInput{
		ProjectID:     project.ID,
		SessionID:     "live-sess",
		Seq:           0,
		StartedAt:     now.Add(-time.Hour),
		LastSeenAt:    now.Add(-time.Hour),
		EventCount:    1,
		SizeBytes:     4,
		PayloadSHA256: strings.Repeat("a", 64),
		MarkersJSON:   "[]",
	}); err != nil {
		t.Fatal(err)
	}

	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveKey := "replay/default/live-sess/0.json.gz"
	if err := localBlobs.Put(ctx, liveKey, strings.NewReader("live")); err != nil {
		t.Fatal(err)
	}

	const pageSize = 5
	const orphanCount = 23
	orphans := make([]string, 0, orphanCount)
	for i := range orphanCount {
		key := fmt.Sprintf("replay/default/orphan-sess-%02d/0.json.gz", i)
		orphans = append(orphans, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	futureNow := time.Now().UTC().Add(DefaultGracePeriod + time.Hour)
	cutoff := now.Add(-72 * time.Hour)

	// 1. Context cancellation between pages stops promptly and preserves page 1 work.
	cancelCtx, cancel := context.WithCancel(ctx)
	obsCancel := &pagedObservingBlobStore{
		Store: localBlobs,
		onPage: func(pageNum int) {
			if pageNum == 2 {
				cancel()
			}
		},
	}
	cleanedBeforeCancel, err := (&Cleaner{
		Metadata:     store,
		Blobs:        obsCancel,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(cancelCtx, cutoff)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if cleanedBeforeCancel == 0 || cleanedBeforeCancel >= orphanCount {
		t.Fatalf("cleanedBeforeCancel=%d want partial progress in (0, %d)", cleanedBeforeCancel, orphanCount)
	}

	// 2. Resumed run cleans remaining orphans page by page without materializing all keys.
	obsResume := &pagedObservingBlobStore{Store: localBlobs}
	cleanedResumed, err := (&Cleaner{
		Metadata:     store,
		Blobs:        obsResume,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(ctx, cutoff)
	if err != nil {
		t.Fatalf("resumed Clean failed: %v", err)
	}
	if cleanedBeforeCancel+cleanedResumed != orphanCount {
		t.Fatalf("total cleaned=%d+%d want %d", cleanedBeforeCancel, cleanedResumed, orphanCount)
	}
	pages, maxPage, events := obsResume.snapshot()
	if pages < 3 || maxPage > pageSize {
		t.Fatalf("pages=%d maxPage=%d want pages>=3 and maxPage<=%d", pages, maxPage, pageSize)
	}
	p1 := slices.Index(events, "page:1")
	p2 := slices.Index(events, "page:2")
	if p1 < 0 || p2 < 0 || !slices.Contains(events[p1+1:p2], "delete") {
		t.Fatalf("expected deletes from page 1 before page 2 was listed, events=%v", events)
	}
	if _, err := localBlobs.Get(ctx, liveKey); err != nil {
		t.Fatalf("live replay blob deleted: %v", err)
	}
	for _, key := range orphans {
		if _, err := localBlobs.Get(ctx, key); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan replay blob %s still exists: err=%v", key, err)
		}
	}
}

func TestCleanerGraceCheckStopsEarlyOnFirstRecentPage(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.UpsertReplaySession(
		ctx, project.ID, "multi-page-recent", now.Add(-73*time.Hour), now.Add(-73*time.Hour), 12, 48, false, "", "",
	); err != nil {
		t.Fatal(err)
	}
	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		key := fmt.Sprintf("replay/default/multi-page-recent/%d.json.gz", i)
		if err := localBlobs.Put(ctx, key, strings.NewReader("fresh")); err != nil {
			t.Fatal(err)
		}
	}

	obs := &pagedObservingBlobStore{Store: localBlobs}
	deleted, err := (&Cleaner{
		Metadata:     store,
		Blobs:        obs,
		GracePeriod:  DefaultGracePeriod,
		ListPageSize: 3,
		Now:          func() time.Time { return now },
	}).Clean(ctx, now.Add(-72*time.Hour))
	if err != nil || deleted != 0 {
		t.Fatalf("deleted=%d err=%v want 0", deleted, err)
	}
	// Note: Clean runs grace-check (stops on page 1) + sweepOrphans (lists replay/).
	// Assert grace-check stopped early by checking total pages for 12 blobs at pageSize=3:
	// grace check = 1 page + sweepOrphans = 4 pages = 5 pages total (vs 8 if unstopped).
	pages, maxPage, _ := obs.snapshot()
	if pages != 5 || maxPage > 3 {
		t.Fatalf("pages=%d maxPage=%d want 5 (1 grace-check + 4 sweep) with maxPage<=3", pages, maxPage)
	}
}

type countingReplayOrphanStore struct {
	*meta.Store

	mu              sync.Mutex
	calls           int
	maxCandidatesIn int
	maxRowsOut      int
}

func (s *countingReplayOrphanStore) ReferencedReplaySessionIDs(
	ctx context.Context,
	projectID int,
	sessionIDs []string,
) (map[string]bool, error) {
	res, err := s.Store.ReferencedReplaySessionIDs(ctx, projectID, sessionIDs)
	if err == nil {
		s.mu.Lock()
		s.calls++
		if len(sessionIDs) > s.maxCandidatesIn {
			s.maxCandidatesIn = len(sessionIDs)
		}
		if len(res) > s.maxRowsOut {
			s.maxRowsOut = len(res)
		}
		s.mu.Unlock()
	}
	return res, err
}

func TestCleanerSweepOrphansReadsBoundedRowsPerPage(t *testing.T) {
	ctx := context.Background()
	store, err := meta.OpenStore(ctx, filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	now := time.Now().UTC().Truncate(time.Second)

	// Seed far more active sessions in metadata than a single page size.
	const totalSessions = 120
	for i := range totalSessions {
		if _, err := store.UpsertReplaySegment(ctx, meta.ReplaySegmentInput{
			ProjectID:     project.ID,
			SessionID:     fmt.Sprintf("active-sess-%03d", i),
			Seq:           0,
			StartedAt:     now.Add(-time.Hour),
			LastSeenAt:    now.Add(-time.Hour),
			EventCount:    1,
			SizeBytes:     4,
			PayloadSHA256: strings.Repeat("a", 64),
			MarkersJSON:   "[]",
		}); err != nil {
			t.Fatal(err)
		}
	}

	localBlobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		key := fmt.Sprintf("replay/default/active-sess-%03d/0.json.gz", i)
		if err := localBlobs.Put(ctx, key, strings.NewReader("live")); err != nil {
			t.Fatal(err)
		}
	}
	orphans := make([]string, 0, 8)
	for i := range 8 {
		key := fmt.Sprintf("replay/default/orphan-sess-%03d/0.json.gz", i)
		orphans = append(orphans, key)
		if err := localBlobs.Put(ctx, key, strings.NewReader("orphan")); err != nil {
			t.Fatal(err)
		}
	}

	const pageSize = 5
	counting := &countingReplayOrphanStore{Store: store}
	futureNow := time.Now().UTC().Add(DefaultGracePeriod + time.Hour)
	cleaned, err := (&Cleaner{
		Metadata:     counting,
		Blobs:        localBlobs,
		ListPageSize: pageSize,
		Now:          func() time.Time { return futureNow },
	}).Clean(ctx, now.Add(-72*time.Hour))
	if err != nil || cleaned != len(orphans) {
		t.Fatalf("cleaned=%d err=%v want %d", cleaned, err, len(orphans))
	}
	if counting.calls < 4 {
		t.Fatalf("expected >=4 paged metadata lookups, got %d", counting.calls)
	}
	if counting.maxCandidatesIn > pageSize || counting.maxRowsOut > pageSize {
		t.Fatalf(
			"per-page replay lookup grew past pageSize=%d: maxCandidatesIn=%d maxRowsOut=%d (totalSessions=%d)",
			pageSize,
			counting.maxCandidatesIn,
			counting.maxRowsOut,
			totalSessions,
		)
	}
	for _, key := range orphans {
		if _, err := localBlobs.Get(ctx, key); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("orphan replay blob %s still exists: err=%v", key, err)
		}
	}
}
