package janitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/eimsound/lazy-observe/internal/blob"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/symbolicate"
)

type SourceMapStore interface {
	ListExpiredSourceMapReleases(context.Context, time.Time, int) ([]meta.ExpiredSourceMapRelease, error)
	DeleteSourceMapArtifacts(context.Context, int, string) error
	ProjectBySlug(context.Context, string) (meta.ProjectInfo, error)
	ReferencedSourceMapDigests(context.Context, int, []string) (map[string]bool, error)
}

type conditionalSourceMapReleaseDeleter interface {
	DeleteExpiredSourceMapRelease(context.Context, int, string, time.Time) (bool, error)
}

type sourceMapSweepClaimStore interface {
	ClaimSourceMapOrphans(context.Context, int, []string, time.Duration) (string, []string, error)
	ReleaseSourceMapSweepClaims(context.Context, int, string, []string) ([]string, error)
}

type sourceMapPinPruner interface {
	PruneExpiredSourceMapUploadPins(context.Context) (int, error)
}

type sourceMapSweepClaimPruner interface {
	PruneExpiredSourceMapSweepClaims(context.Context) (int, error)
}

const (
	DefaultSourceMapGracePeriod   = 15 * time.Minute
	DefaultSourceMapSweepClaimTTL = 5 * time.Minute
	sourceMapSweepDeleteBatchSize = 16
	sourceMapSweepReleaseTimeout  = 5 * time.Second
	// sourceMapSweepMaxErrors caps the number of individual errors retained in
	// the joined error returned by a source-map sweep so a store failing every
	// delete cannot produce an unbounded error string or log line.
	sourceMapSweepMaxErrors = 8
)

type boundedErrors struct {
	limit   int
	errs    []error
	omitted int
	ctxErr  error
}

func (b *boundedErrors) add(err error) {
	if err == nil {
		return
	}
	if len(b.errs) < b.limit {
		b.errs = append(b.errs, err)
		return
	}
	if b.ctxErr == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		b.ctxErr = err
		return
	}
	b.omitted++
}

func (b *boundedErrors) err() error {
	if len(b.errs) == 0 && b.ctxErr == nil && b.omitted == 0 {
		return nil
	}
	all := make([]error, 0, len(b.errs)+2)
	all = append(all, b.errs...)
	if b.ctxErr != nil {
		all = append(all, b.ctxErr)
	}
	if b.omitted > 0 {
		all = append(all, fmt.Errorf("... (%d more source map sweep errors omitted)", b.omitted))
	}
	return errors.Join(all...)
}

type SourceMaps struct {
	Metadata      SourceMapStore
	Blobs         blob.Store
	Logger        *slog.Logger
	GracePeriod   time.Duration
	ListPageSize  int
	SweepClaimTTL time.Duration
	Now           func() time.Time
}

func (c *SourceMaps) logger() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.Default()
}

func claimTokenPrefix(token string) string {
	if len(token) <= 8 {
		return token
	}
	return token[:8]
}

// Clean deletes expired releases' metadata, then reclaims revision blobs that
// nothing references any more. Revisions are content-addressed and shared by
// releases, so blobs are never deleted per release; a reconciling sweep also
// collects revisions left behind by manual deletes or by releases that were
// still pinned by pending Inbox work on an earlier run.
func (c *SourceMaps) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil || c.Blobs == nil {
		return 0, nil
	}
	cutoff = cutoff.UTC().Round(0)
	deleted := 0
	skipped := make(map[meta.ExpiredSourceMapRelease]struct{})
	conditionalDeleter, hasConditionalDelete := c.Metadata.(conditionalSourceMapReleaseDeleter)
	for {
		releases, err := c.Metadata.ListExpiredSourceMapReleases(ctx, cutoff, 100)
		if err != nil {
			return deleted, fmt.Errorf("list expired source map releases: %w", err)
		}
		if len(releases) == 0 {
			break
		}
		progressed := false
		for _, release := range releases {
			if _, skip := skipped[release]; skip {
				continue
			}
			if hasConditionalDelete {
				removed, err := conditionalDeleter.DeleteExpiredSourceMapRelease(
					ctx,
					release.ProjectID,
					release.Release,
					cutoff,
				)
				if err != nil {
					return deleted, fmt.Errorf("delete source map metadata for %s: %w", release.Release, err)
				}
				if !removed {
					skipped[release] = struct{}{}
					continue
				}
			} else if err := c.Metadata.DeleteSourceMapArtifacts(ctx, release.ProjectID, release.Release); err != nil {
				return deleted, fmt.Errorf("delete source map metadata for %s: %w", release.Release, err)
			}
			deleted++
			progressed = true
		}
		if !progressed || len(releases) < 100 {
			break
		}
	}
	return deleted, c.sweepRevisions(ctx)
}

func (c *SourceMaps) sweepRevisions(ctx context.Context) error {
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC().Round(0)
	grace := c.GracePeriod
	if grace == 0 {
		grace = DefaultSourceMapGracePeriod
	}
	pageSize := c.ListPageSize
	if pageSize <= 0 {
		pageSize = blob.DefaultListPageSize
	}
	claimTTL := c.SweepClaimTTL
	if claimTTL <= 0 {
		claimTTL = DefaultSourceMapSweepClaimTTL
	}
	claimStore, hasSweepClaim := c.Metadata.(sourceMapSweepClaimStore)
	sweepErrs := boundedErrors{limit: sourceMapSweepMaxErrors}

	listErr := c.Blobs.ListPages(ctx, "sourcemaps/", pageSize, func(page []blob.Object) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		byProject := make(map[string][]string)
		for _, object := range page {
			parts := strings.Split(object.Key, "/")
			if len(parts) != 4 || parts[2] != "revisions" || !strings.HasSuffix(parts[3], ".map") {
				continue
			}
			// Skip recently written blobs so an unpinned upload between blob Put
			// and metadata Upsert commit is never reclaimed as an orphan.
			if grace > 0 && !object.ModTime.IsZero() && now.Sub(object.ModTime.UTC()) < grace {
				continue
			}
			byProject[parts[1]] = append(byProject[parts[1]], strings.TrimSuffix(parts[3], ".map"))
		}
		for slug, digests := range byProject {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			project, err := c.Metadata.ProjectBySlug(ctx, slug)
			if err != nil {
				if !meta.IsNotFound(err) {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					sweepErrs.add(fmt.Errorf("resolve source map project %s: %w", slug, err))
					continue
				}
				// Project no longer exists; every past-grace revision under this
				// slug is orphaned and must be reclaimed.
				for _, digest := range digests {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					key := symbolicate.RevisionKey(slug, digest)
					if err := c.Blobs.Delete(ctx, key); err != nil && !errors.Is(err, blob.ErrNotFound) {
						if ctx.Err() != nil {
							return false, ctx.Err()
						}
						sweepErrs.add(fmt.Errorf("delete source map revision %s: %w", key, err))
						continue
					}
				}
				continue
			}
			referenced, err := c.Metadata.ReferencedSourceMapDigests(ctx, project.ID, digests)
			if err != nil {
				if ctx.Err() != nil {
					return false, ctx.Err()
				}
				sweepErrs.add(fmt.Errorf("list referenced source map revisions for %s: %w", slug, err))
				continue
			}
			candidates := make([]string, 0, len(digests))
			for _, digest := range digests {
				if !referenced[digest] {
					candidates = append(candidates, digest)
				}
			}
			if !hasSweepClaim {
				for _, digest := range candidates {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					key := symbolicate.RevisionKey(slug, digest)
					if err := c.Blobs.Delete(ctx, key); err != nil && !errors.Is(err, blob.ErrNotFound) {
						if ctx.Err() != nil {
							return false, ctx.Err()
						}
						sweepErrs.add(fmt.Errorf("delete source map revision %s: %w", key, err))
						continue
					}
				}
				continue
			}
			for start := 0; start < len(candidates); start += sourceMapSweepDeleteBatchSize {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				batch := candidates[start:min(start+sourceMapSweepDeleteBatchSize, len(candidates))]
				c.reclaimSourceMapBatch(ctx, claimStore, project.ID, slug, batch, claimTTL, &sweepErrs)
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
		}
		return true, nil
	})
	if listErr != nil {
		sweepErrs.add(fmt.Errorf("list source map revisions: %w", listErr))
	}
	if ctx.Err() == nil {
		if pruner, ok := c.Metadata.(sourceMapPinPruner); ok {
			if _, err := pruner.PruneExpiredSourceMapUploadPins(ctx); err != nil {
				sweepErrs.add(fmt.Errorf("prune expired source map upload pins: %w", err))
			}
		}
		if pruner, ok := c.Metadata.(sourceMapSweepClaimPruner); ok {
			if _, err := pruner.PruneExpiredSourceMapSweepClaims(ctx); err != nil {
				sweepErrs.add(fmt.Errorf("prune expired source map sweep claims: %w", err))
			}
		}
	}
	return sweepErrs.err()
}

func (c *SourceMaps) reclaimSourceMapBatch(
	ctx context.Context,
	claimStore sourceMapSweepClaimStore,
	projectID int,
	slug string,
	batch []string,
	claimTTL time.Duration,
	errs *boundedErrors,
) {
	claimStarted := time.Now()
	claimToken, claimed, err := claimStore.ClaimSourceMapOrphans(ctx, projectID, batch, claimTTL)
	if err != nil {
		if ctx.Err() == nil {
			errs.add(fmt.Errorf("sweep source map revisions for %s: %w", slug, err))
		}
		return
	}
	if len(claimed) == 0 {
		return
	}
	// Stop starting new deletes strictly before claimTTL expires so no object
	// deletion can outlive its DB-clocked sweep fence.
	margin := min(time.Minute, claimTTL/2)
	deleteBudget := claimTTL - margin
	if deleteBudget <= 0 {
		deleteBudget = max(claimTTL/2, time.Millisecond)
	}
	deleteCtx, cancel := context.WithDeadline(ctx, claimStarted.Add(deleteBudget))
	defer cancel()

	releasable := make([]string, 0, len(claimed))
	for i, digest := range claimed {
		if err := deleteCtx.Err(); err != nil {
			releasable = append(releasable, claimed[i:]...)
			if ctx.Err() == nil {
				errs.add(fmt.Errorf("sweep source map revisions for %s: %w", slug, err))
			}
			break
		}
		key := symbolicate.RevisionKey(slug, digest)
		if err := c.Blobs.Delete(deleteCtx, key); err != nil && !errors.Is(err, blob.ErrNotFound) {
			// Keep claimed[i] fenced until claimTTL expires in case its delete
			// RPC is still in flight; continue with the remaining digests in
			// the batch so one failing key cannot starve healthy orphans.
			if ctx.Err() == nil {
				errs.add(
					fmt.Errorf("sweep source map revisions for %s: delete source map revision %s: %w", slug, key, err),
				)
			}
			continue
		}
		releasable = append(releasable, digest)
	}
	if len(releasable) > 0 {
		releaseCtx, releaseCancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			sourceMapSweepReleaseTimeout,
		)
		missing, releaseErr := claimStore.ReleaseSourceMapSweepClaims(releaseCtx, projectID, claimToken, releasable)
		releaseCancel()
		if releaseErr != nil {
			errs.add(
				fmt.Errorf("sweep source map revisions for %s: release source map sweep claims: %w", slug, releaseErr),
			)
			return
		}
		if len(missing) > 0 {
			c.logger().Warn(
				"source map sweep claim lost before release",
				"project", slug,
				"project_id", projectID,
				"digests", missing,
				"missing_count", len(missing),
				"requested_count", len(releasable),
				"claim_token_prefix", claimTokenPrefix(claimToken),
			)
		}
	}
}

type AlertEventStore interface {
	DeleteExpiredAlertEvents(context.Context, time.Time) (int, error)
}

type ErrorReceiptStore interface {
	DeleteCompletedErrorReceipts(context.Context, time.Time) (int, error)
}

type ErrorReceipts struct{ Metadata ErrorReceiptStore }

func (c ErrorReceipts) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteCompletedErrorReceipts(ctx, cutoff)
}

type AlertEvents struct{ Metadata AlertEventStore }

func (c AlertEvents) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteExpiredAlertEvents(ctx, cutoff)
}

type ClosedIssueStore interface {
	DeleteExpiredClosedIssues(context.Context, time.Time) (int, error)
}

type ClosedIssues struct{ Metadata ClosedIssueStore }

func (c ClosedIssues) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteExpiredClosedIssues(ctx, cutoff)
}

type ProfileStore interface {
	ListExpiredProfiles(context.Context, time.Time, int) ([]meta.ExpiredProfile, error)
	DeleteProfile(context.Context, int) error
}

type profileOrphanStore interface {
	ProjectBySlug(context.Context, string) (meta.ProjectInfo, error)
	ReferencedProfileBlobKeys(context.Context, int, []string) (map[string]bool, error)
}

const DefaultProfileGracePeriod = 15 * time.Minute

type AuditStore interface {
	DeleteAuditBefore(context.Context, time.Time) (int, error)
}

type AuditEvents struct{ Metadata AuditStore }

func (c AuditEvents) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteAuditBefore(ctx, cutoff)
}

type Profiles struct {
	Metadata     ProfileStore
	Blobs        blob.Store
	GracePeriod  time.Duration
	ListPageSize int
	Now          func() time.Time
}

func (c *Profiles) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil || c.Blobs == nil {
		return 0, nil
	}
	cutoff = cutoff.UTC().Round(0)
	deleted := 0
	failed := make(map[int]struct{})
	var errs []error
	for {
		rows, err := c.Metadata.ListExpiredProfiles(ctx, cutoff, 100)
		if err != nil {
			errs = append(errs, fmt.Errorf("list expired profiles: %w", err))
			return deleted, errors.Join(errs...)
		}
		if len(rows) == 0 {
			break
		}
		progressed := false
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				return deleted, errors.Join(errs...)
			}
			if _, skip := failed[row.ID]; skip {
				continue
			}
			if err := c.Blobs.Delete(ctx, row.BlobKey); err != nil && !errors.Is(err, blob.ErrNotFound) {
				failed[row.ID] = struct{}{}
				errs = append(errs, fmt.Errorf("delete profile blob %d: %w", row.ID, err))
				continue
			}
			if err := c.Metadata.DeleteProfile(ctx, row.ID); err != nil && !meta.IsNotFound(err) {
				failed[row.ID] = struct{}{}
				errs = append(errs, fmt.Errorf("delete profile metadata %d: %w", row.ID, err))
				continue
			}
			deleted++
			progressed = true
		}
		if !progressed || len(rows) < 100 {
			break
		}
	}
	if orphanStore, ok := c.Metadata.(profileOrphanStore); ok {
		swept, sweepErr := c.sweepOrphans(ctx, orphanStore)
		deleted += swept
		if sweepErr != nil {
			errs = append(errs, sweepErr)
		}
	}
	return deleted, errors.Join(errs...)
}

func (c *Profiles) sweepOrphans(ctx context.Context, store profileOrphanStore) (int, error) {
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	grace := c.GracePeriod
	if grace == 0 {
		grace = DefaultProfileGracePeriod
	}
	pageSize := c.ListPageSize
	if pageSize <= 0 {
		pageSize = blob.DefaultListPageSize
	}
	swept := 0
	var errs []error
	listErr := c.Blobs.ListPages(ctx, "profiles/", pageSize, func(page []blob.Object) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		bySlug := make(map[string][]string)
		for _, object := range page {
			parts := strings.Split(object.Key, "/")
			if len(parts) < 3 {
				continue
			}
			if grace > 0 && !object.ModTime.IsZero() && now.Sub(object.ModTime.UTC()) < grace {
				continue
			}
			bySlug[parts[1]] = append(bySlug[parts[1]], object.Key)
		}
		for slug, keys := range bySlug {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			var referenced map[string]bool
			project, err := store.ProjectBySlug(ctx, slug)
			if err != nil {
				if !meta.IsNotFound(err) {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					errs = append(errs, fmt.Errorf("resolve profile project %s: %w", slug, err))
					continue
				}
			} else {
				referenced, err = store.ReferencedProfileBlobKeys(ctx, project.ID, keys)
				if err != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					errs = append(errs, fmt.Errorf("list referenced profile blobs for %s: %w", slug, err))
					continue
				}
			}
			for _, key := range keys {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				if referenced[key] {
					continue
				}
				if err := c.Blobs.Delete(ctx, key); err != nil && !errors.Is(err, blob.ErrNotFound) {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					errs = append(errs, fmt.Errorf("delete orphan profile blob %s: %w", key, err))
					continue
				}
				swept++
			}
		}
		return true, nil
	})
	if listErr != nil {
		errs = append(errs, fmt.Errorf("list profile blobs for orphan sweep: %w", listErr))
	}
	return swept, errors.Join(errs...)
}

type SessionStore interface {
	DeleteExpiredSessions(context.Context, time.Time) (int, error)
}

type Sessions struct{ Metadata SessionStore }

func (c Sessions) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteExpiredSessions(ctx, cutoff)
}

type NotificationDeliveryStore interface {
	DeleteExpiredNotificationDeliveries(context.Context, time.Time) (int, error)
}

type NotificationDeliveries struct{ Metadata NotificationDeliveryStore }

func (c NotificationDeliveries) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteExpiredNotificationDeliveries(ctx, cutoff)
}

type NotificationOutboxStore interface {
	DeleteExpiredNotificationOutbox(context.Context, time.Time) (int, error)
}

type NotificationOutbox struct{ Metadata NotificationOutboxStore }

func (c NotificationOutbox) Clean(ctx context.Context, cutoff time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	return c.Metadata.DeleteExpiredNotificationOutbox(ctx, cutoff)
}

type DeletedProjectBlobStore interface {
	ListPendingDeletedProjectBlobs(context.Context, int) ([]string, error)
	MarkDeletedProjectBlobsCleaned(context.Context, string, time.Time) error
}

// DeletedProjectBlobs retries blob prefix removal for deleted projects so
// transient S3 or process failures never leave orphaned project blobs behind.
type DeletedProjectBlobs struct {
	Metadata DeletedProjectBlobStore
	Blobs    blob.Store
	Now      func() time.Time
}

func (c *DeletedProjectBlobs) Clean(ctx context.Context, _ time.Time) (int, error) {
	if c.Metadata == nil || c.Blobs == nil {
		return 0, nil
	}
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	cleaned := 0
	failed := make(map[string]struct{})
	var errs []error
	for {
		slugs, err := c.Metadata.ListPendingDeletedProjectBlobs(ctx, 100)
		if err != nil {
			errs = append(errs, fmt.Errorf("list deleted project blob cleanups: %w", err))
			return cleaned, errors.Join(errs...)
		}
		if len(slugs) == 0 {
			return cleaned, errors.Join(errs...)
		}
		progressed := false
		for _, slug := range slugs {
			if err := ctx.Err(); err != nil {
				errs = append(errs, err)
				return cleaned, errors.Join(errs...)
			}
			if _, skip := failed[slug]; skip {
				continue
			}
			var slugErr error
			for _, prefix := range []string{
				"profiles/" + safeBlobSegment(slug) + "/",
				"replay/" + slug + "/",
				"sourcemaps/" + slug + "/",
			} {
				if err := c.Blobs.DeletePrefix(ctx, prefix); err != nil && !errors.Is(err, blob.ErrNotFound) {
					slugErr = errors.Join(slugErr, fmt.Errorf("delete %s: %w", prefix, err))
				}
			}
			if slugErr != nil {
				failed[slug] = struct{}{}
				errs = append(errs, slugErr)
				continue
			}
			if err := c.Metadata.MarkDeletedProjectBlobsCleaned(ctx, slug, nowFn().UTC()); err != nil {
				failed[slug] = struct{}{}
				errs = append(errs, fmt.Errorf("mark deleted project blobs cleaned for %s: %w", slug, err))
				continue
			}
			cleaned++
			progressed = true
		}
		if !progressed || len(slugs) < 100 {
			return cleaned, errors.Join(errs...)
		}
	}
}

func safeBlobSegment(value string) string {
	value = strings.TrimSpace(value)
	var b strings.Builder
	for _, r := range value {
		if r <= unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 || b.String() == "." || b.String() == ".." {
		return "unknown"
	}
	return b.String()
}

type IssueAIJobStore interface {
	GetAISettings(context.Context) (meta.AISettings, bool, error)
	DeleteExpiredIssueAIJobs(context.Context, meta.IssueAIJobStatus, time.Duration, int) (int64, error)
}

type IssueAIJobs struct {
	Metadata         IssueAIJobStore
	DefaultRetention time.Duration
}

// Clean passes a duration so that the store computes the cutoff on the database clock.
func (c IssueAIJobs) Clean(ctx context.Context, _ time.Time) (int, error) {
	if c.Metadata == nil {
		return 0, nil
	}
	settings, exists, err := c.Metadata.GetAISettings(ctx)
	if err != nil {
		return 0, err
	}
	retention := c.DefaultRetention
	if days := settings.IssueAnalysisHistoryRetentionDays; exists && days != nil {
		retention = time.Duration(*days) * 24 * time.Hour
	}
	const batchSize = 100
	total := 0
	for _, status := range []meta.IssueAIJobStatus{
		meta.IssueAIJobStatusSucceeded, meta.IssueAIJobStatusFailed, meta.IssueAIJobStatusCancelled,
	} {
		for retries := 0; ; {
			if err := ctx.Err(); err != nil {
				return total, err
			}
			n, err := c.Metadata.DeleteExpiredIssueAIJobs(ctx, status, retention, batchSize)
			if errors.Is(err, meta.ErrIssueAIRetryableDeadlock) && retries < 3 {
				select {
				case <-ctx.Done():
					return total, ctx.Err()
				case <-time.After(10 * time.Millisecond << retries):
					retries++
					continue
				}
			}
			if err != nil {
				return total, fmt.Errorf("delete expired %s issue AI jobs: %w", status, err)
			}
			total += int(n)
			if n < batchSize {
				break
			}
			retries = 0
		}
	}
	return total, nil
}
