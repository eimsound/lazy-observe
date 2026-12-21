package issueai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/eimsound/lazy-observe/internal/errortrack"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/query"
)

var (
	// ErrContextUnavailable indicates core evidence could not be read or the
	// snapshot could not be assembled/persisted (B7 counts a prepare failure).
	ErrContextUnavailable = errors.New("issue AI context unavailable")

	// ErrContextTargetNotFound indicates the job's project or issue no longer
	// exists in metadata storage.
	ErrContextTargetNotFound = errors.New("issue AI context target not found")
)

// ContextUnavailableError wraps a core evidence or storage failure so callers
// (B7) can classify prepare failures separately from fencing rejections,
// retryable storage deadlocks, and deleted targets.
type ContextUnavailableError struct {
	Stage string
	Cause error
}

func (e *ContextUnavailableError) Error() string {
	if e == nil {
		return ErrContextUnavailable.Error()
	}
	if e.Cause == nil {
		return fmt.Sprintf("%s (%s)", ErrContextUnavailable, e.Stage)
	}
	return fmt.Sprintf("%s (%s): %v", ErrContextUnavailable, e.Stage, e.Cause)
}

func (e *ContextUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *ContextUnavailableError) Is(target error) bool {
	return target == ErrContextUnavailable
}

// ContextTargetNotFoundError indicates the project or issue referenced by the
// job was deleted before the snapshot could be built.
type ContextTargetNotFoundError struct {
	Resource string
	Cause    error
}

func (e *ContextTargetNotFoundError) Error() string {
	if e == nil {
		return ErrContextTargetNotFound.Error()
	}
	if e.Cause == nil {
		return fmt.Sprintf("%s: %s", ErrContextTargetNotFound, e.Resource)
	}
	return fmt.Sprintf("%s (%s): %v", ErrContextTargetNotFound, e.Resource, e.Cause)
}

func (e *ContextTargetNotFoundError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *ContextTargetNotFoundError) Is(target error) bool {
	return target == ErrContextTargetNotFound
}

// ContextSnapshotStore is the narrow metadata persistence seam required by
// ContextSnapshotBuilder. *meta.Store satisfies this interface directly.
type ContextSnapshotStore interface {
	GetProject(ctx context.Context, id int) (*meta.Project, error)
	GetIssue(ctx context.Context, projectID, id int) (meta.IssueView, error)
	GetIssueAIContextSnapshot(ctx context.Context, jobID int) (meta.IssueAIContextSnapshot, bool, error)
	SaveIssueAIContextSnapshot(
		ctx context.Context,
		input meta.SaveIssueAIContextSnapshotInput,
	) (meta.SaveIssueAIContextSnapshotResult, error)
}

// TelemetryQuerier is the narrow project-scoped read interface required by
// ContextSnapshotBuilder. query.ProjectQuerier satisfies this interface directly.
type TelemetryQuerier interface {
	Query(
		ctx context.Context,
		project meta.ProjectInfo,
		signal query.Signal,
		path string,
		params url.Values,
	) ([]byte, error)
}

// VisibilityWaiter pauses between polls during the bounded pre-snapshot index
// visibility wait. Production uses a context-aware timer; tests inject a
// deterministic fake that never sleeps on the wall clock.
type VisibilityWaiter interface {
	Wait(ctx context.Context, d time.Duration) error
}

type realVisibilityWaiter struct{}

func (realVisibilityWaiter) Wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ContextSnapshotBuilderConfig configures a ContextSnapshotBuilder.
type ContextSnapshotBuilderConfig struct {
	Store   ContextSnapshotStore
	Querier TelemetryQuerier

	// VisibilityWait overrides the maximum pre-snapshot index visibility wait.
	// One shared bound covers both phases: phase 1 polls until an occurrence is
	// visible before cutoff, and phase 2 (when that latest occurrence carries a
	// valid trace ID) polls that exact trace until at least one span is visible
	// or the trace store reports an outage. nil defaults to
	// DefaultSnapshotVisibilityWait (5s); a pointer to 0 disables both phases; a
	// negative duration is rejected by NewContextSnapshotBuilder.
	VisibilityWait *time.Duration

	// VisibilityPollInterval overrides the polling cadence inside the visibility
	// wait. nil defaults to DefaultSnapshotVisibilityPollInterval (200ms); a
	// zero or negative duration is rejected by NewContextSnapshotBuilder.
	VisibilityPollInterval *time.Duration

	// VisibilityWaiter injects the pause primitive between visibility polls.
	// When nil, a context-aware time.Timer waiter is used.
	VisibilityWaiter VisibilityWaiter

	// Now bounds the visibility wait loop against slow probes. It is NEVER
	// written into snapshot text or manifest bytes. Defaults to time.Now.
	Now func() time.Time

	// MaxErrorLineBytes overrides the NDJSON line scanning ceiling from
	// VictoriaLogs. nil defaults to DefaultMaxErrorLine; a zero or negative
	// value is rejected by NewContextSnapshotBuilder.
	MaxErrorLineBytes *int

	// Logger receives slog.Warn records on fencing rejections.
	// Defaults to slog.Default().
	Logger *slog.Logger
}

// EnsureContextSnapshotResult is returned by EnsureContextSnapshot.
// Callers MUST inspect Outcome before using Snapshot: when Outcome is not
// meta.IssueAIFenceOutcomeOK (i.e. cancelled, stale_epoch, or ai_disabled),
// Snapshot is the zero value, Created is false, and the returned error is nil.
type EnsureContextSnapshotResult struct {
	Outcome  meta.IssueAIFenceOutcome
	Snapshot meta.IssueAIContextSnapshot
	Created  bool
}

// ContextSnapshotBuilder turns a claimed Issue AI job into an immutable,
// cutoff-bounded, deterministically trimmed context snapshot persisted under
// the job's fencing claim.
//
// Cutoff semantics: every source includes an item if and only if its
// observed-at instant is strictly before job.ContextCutoffAt (observed_at <
// cutoff). Because telemetry backends filter on event/observed timestamps
// rather than ingestion time, a late-arriving record with a pre-cutoff
// observed timestamp ingested before the first snapshot save may enter that
// first build; once saved, the snapshot is immutable and reused by all retries.
type ContextSnapshotBuilder struct {
	store             ContextSnapshotStore
	querier           TelemetryQuerier
	visibilityWait    time.Duration
	visibilityPoll    time.Duration
	waiter            VisibilityWaiter
	now               func() time.Time
	maxErrorLineBytes int
	logger            *slog.Logger
}

// NewContextSnapshotBuilder validates cfg and constructs a
// ContextSnapshotBuilder with PRD defaults for unset optional fields.
func NewContextSnapshotBuilder(cfg ContextSnapshotBuilderConfig) (*ContextSnapshotBuilder, error) {
	if cfg.Store == nil || cfg.Querier == nil {
		return nil, fmt.Errorf("%w: store and querier are required", meta.ErrIssueAIInvalidInput)
	}
	visibilityWait := DefaultSnapshotVisibilityWait
	if cfg.VisibilityWait != nil {
		if *cfg.VisibilityWait < 0 {
			return nil, fmt.Errorf(
				"%w: visibility_wait %s must be non-negative",
				meta.ErrIssueAIInvalidInput,
				*cfg.VisibilityWait,
			)
		}
		visibilityWait = *cfg.VisibilityWait
	}
	visibilityPoll := DefaultSnapshotVisibilityPollInterval
	if cfg.VisibilityPollInterval != nil {
		if *cfg.VisibilityPollInterval <= 0 {
			return nil, fmt.Errorf(
				"%w: visibility_poll_interval %s must be positive",
				meta.ErrIssueAIInvalidInput,
				*cfg.VisibilityPollInterval,
			)
		}
		visibilityPoll = *cfg.VisibilityPollInterval
	}
	waiter := cfg.VisibilityWaiter
	if waiter == nil {
		waiter = realVisibilityWaiter{}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	maxErrorLineBytes := DefaultMaxErrorLine
	if cfg.MaxErrorLineBytes != nil {
		if *cfg.MaxErrorLineBytes <= 0 {
			return nil, fmt.Errorf(
				"%w: max_error_line_bytes %d must be positive",
				meta.ErrIssueAIInvalidInput,
				*cfg.MaxErrorLineBytes,
			)
		}
		maxErrorLineBytes = *cfg.MaxErrorLineBytes
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &ContextSnapshotBuilder{
		store:             cfg.Store,
		querier:           cfg.Querier,
		visibilityWait:    visibilityWait,
		visibilityPoll:    visibilityPoll,
		waiter:            waiter,
		now:               now,
		maxErrorLineBytes: maxErrorLineBytes,
		logger:            logger,
	}, nil
}

// EnsureContextSnapshot returns the immutable context snapshot for job,
// reusing an existing persisted snapshot without querying telemetry again.
// When no snapshot exists yet, it optionally waits up to one shared
// VisibilityWait bound across two phases—first for an occurrence visible before
// job.ContextCutoffAt, then (when that latest occurrence carries a valid trace
// ID) for its exact trace to become visible—before aggregating all five
// evidence categories strictly before job.ContextCutoffAt (observed_at <
// cutoff), trimming deterministically to job.ContextBudgetBytes, cleaning
// untrusted telemetry for cross-dialect safety, and saving atomically under
// (owner, claimEpoch).
//
// Callers MUST check res.Outcome == meta.IssueAIFenceOutcomeOK before using
// res.Snapshot. When SaveIssueAIContextSnapshot rejects the write due to
// fencing (cancelled, stale_epoch, or ai_disabled), EnsureContextSnapshot logs
// one slog.Warn with job, owner, and claim_epoch and returns
// EnsureContextSnapshotResult{Outcome: outcome}, nil (with zero Snapshot and
// Created == false), matching internal/meta's fence contract.
func (b *ContextSnapshotBuilder) EnsureContextSnapshot(
	ctx context.Context,
	job meta.IssueAIJob,
	owner string,
	claimEpoch int64,
) (EnsureContextSnapshotResult, error) {
	if b == nil || b.store == nil || b.querier == nil {
		return EnsureContextSnapshotResult{}, &ContextUnavailableError{
			Stage: "config",
			Cause: errors.New("context snapshot builder store and querier are required"),
		}
	}
	if err := validateSnapshotJobInput(job, owner, claimEpoch); err != nil {
		return EnsureContextSnapshotResult{}, err
	}

	// 1. Reuse check: retries never re-aggregate or absorb post-cutoff events.
	existing, found, err := b.store.GetIssueAIContextSnapshot(ctx, job.ID)
	if err != nil {
		if errors.Is(err, meta.ErrIssueAIRetryableDeadlock) {
			return EnsureContextSnapshotResult{}, err
		}
		return EnsureContextSnapshotResult{}, &ContextUnavailableError{Stage: "get_snapshot", Cause: err}
	}
	if found {
		return EnsureContextSnapshotResult{
			Outcome:  meta.IssueAIFenceOutcomeOK,
			Snapshot: existing,
			Created:  false,
		}, nil
	}

	// 2. Load project and issue identity from metadata store.
	projectRow, err := b.store.GetProject(ctx, job.ProjectID)
	if err != nil {
		if meta.IsNotFound(err) {
			return EnsureContextSnapshotResult{}, &ContextTargetNotFoundError{Resource: "project", Cause: err}
		}
		if errors.Is(err, meta.ErrIssueAIRetryableDeadlock) {
			return EnsureContextSnapshotResult{}, err
		}
		return EnsureContextSnapshotResult{}, &ContextUnavailableError{Stage: "get_project", Cause: err}
	}
	issueRow, err := b.store.GetIssue(ctx, job.ProjectID, job.IssueID)
	if err != nil {
		if meta.IsNotFound(err) {
			return EnsureContextSnapshotResult{}, &ContextTargetNotFoundError{Resource: "issue", Cause: err}
		}
		if errors.Is(err, meta.ErrIssueAIRetryableDeadlock) {
			return EnsureContextSnapshotResult{}, err
		}
		return EnsureContextSnapshotResult{}, &ContextUnavailableError{Stage: "get_issue", Cause: err}
	}
	project := meta.ProjectInfo{ID: projectRow.ID, Name: projectRow.Name, Slug: projectRow.Slug}
	cutoff := job.ContextCutoffAt.UTC()

	// 3. Bounded index visibility wait (skipped when a snapshot already existed).
	if err := b.waitForVisibleEvidence(ctx, project, issueRow.Fingerprint, cutoff); err != nil {
		return EnsureContextSnapshotResult{}, &ContextUnavailableError{Stage: "visibility_wait", Cause: err}
	}

	// 4. Aggregate all five evidence categories strictly up to cutoff.
	var cleaning ContextCleaningSummary
	collected, err := b.collectCategories(ctx, project, issueRow, cutoff, &cleaning)
	if err != nil {
		return EnsureContextSnapshotResult{}, err
	}

	// 5. Deterministically trim to job.ContextBudgetBytes and build manifest.
	contextText, manifestBytes, err := assembleSnapshot(cutoff, job.ContextBudgetBytes, collected, cleaning)
	if err != nil {
		return EnsureContextSnapshotResult{}, err
	}
	digest := ComputeContextDigest(contextText)

	// 6. Atomically persist under fencing (status='running' AND claim_epoch AND claim_owner).
	saveRes, err := b.store.SaveIssueAIContextSnapshot(ctx, meta.SaveIssueAIContextSnapshotInput{
		JobID:      job.ID,
		Owner:      owner,
		ClaimEpoch: claimEpoch,
		Snapshot: meta.IssueAIContextSnapshotInput{
			ContextText:      contextText,
			Digest:           digest,
			OmissionManifest: manifestBytes,
			ContextBytes:     len(contextText),
		},
	})
	if err != nil {
		if errors.Is(err, meta.ErrIssueAIRetryableDeadlock) {
			return EnsureContextSnapshotResult{}, err
		}
		return EnsureContextSnapshotResult{}, &ContextUnavailableError{Stage: "save_snapshot", Cause: err}
	}
	if saveRes.Outcome != meta.IssueAIFenceOutcomeOK {
		b.logger.WarnContext(
			ctx,
			"issue AI context snapshot save rejected by fence",
			"job_id", job.ID,
			"project_id", job.ProjectID,
			"issue_id", job.IssueID,
			"owner", owner,
			"claim_epoch", claimEpoch,
			"outcome", saveRes.Outcome,
		)
		return EnsureContextSnapshotResult{
			Outcome: saveRes.Outcome,
		}, nil
	}

	// Always return the store's authoritative snapshot (when Created is false,
	// another writer won the race and we return its stored snapshot).
	return EnsureContextSnapshotResult{
		Outcome:  meta.IssueAIFenceOutcomeOK,
		Snapshot: saveRes.Snapshot,
		Created:  saveRes.Created,
	}, nil
}

func validateSnapshotJobInput(job meta.IssueAIJob, owner string, claimEpoch int64) error {
	if job.ID <= 0 || job.ProjectID <= 0 || job.IssueID <= 0 {
		return fmt.Errorf(
			"%w: job_id, project_id, and issue_id must be positive",
			meta.ErrIssueAIInvalidInput,
		)
	}
	if job.ContextCutoffAt.IsZero() {
		return fmt.Errorf("%w: context_cutoff_at is required", meta.ErrIssueAIInvalidInput)
	}
	if job.ContextBudgetBytes <= 0 {
		return fmt.Errorf(
			"%w: context_budget_bytes %d must be positive",
			meta.ErrIssueAIInvalidInput,
			job.ContextBudgetBytes,
		)
	}
	if strings.TrimSpace(owner) == "" {
		return fmt.Errorf("%w: owner is required", meta.ErrIssueAIInvalidInput)
	}
	if claimEpoch <= 0 {
		return fmt.Errorf("%w: claim_epoch must be positive", meta.ErrIssueAIInvalidInput)
	}
	return nil
}

// waitForVisibleEvidence runs a bounded two-phase index visibility wait under
// one shared deadline (b.visibilityWait). Phase 1 polls until an occurrence is
// visible before cutoff. If that latest occurrence carries a valid trace ID and
// time remains before the shared deadline, phase 2 polls only that exact trace
// until at least one span is visible for it (regardless of span cutoff
// filtering), the trace store reports an unavailable-source error, or the
// shared deadline passes. A zero VisibilityWait skips both phases. Polling
// never updates cleaning counters and returns an error only on caller context
// cancellation or deadline expiry.
func (b *ContextSnapshotBuilder) waitForVisibleEvidence(
	ctx context.Context,
	project meta.ProjectInfo,
	fingerprint string,
	cutoff time.Time,
) error {
	if b.visibilityWait <= 0 {
		return ctx.Err()
	}
	deadline := b.now().Add(b.visibilityWait)

	// Phase 1: poll until at least one occurrence is visible before cutoff.
	var latestEvents []Event
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		events, err := b.fetchBoundedEventsSingle(ctx, project, fingerprint, cutoff, 1, nil)
		if err == nil && len(events) > 0 {
			latestEvents = events
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		remaining := deadline.Sub(b.now())
		if remaining <= 0 {
			return nil
		}
		step := min(b.visibilityPoll, remaining)
		if err := b.waiter.Wait(ctx, step); err != nil {
			return err
		}
	}

	// Phase 2: poll the visible latest occurrence's exact trace under the same
	// shared deadline.
	traceID, hasTrace := extractLatestEventTraceID(latestEvents)
	if !hasTrace {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if deadline.Sub(b.now()) <= 0 {
			return nil
		}
		status := b.probeTraceVisibility(ctx, project, traceID)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		switch status {
		case traceVisibilityVisible, traceVisibilityUnavailable:
			return nil
		case traceVisibilityNotYet:
		}
		remaining := deadline.Sub(b.now())
		if remaining <= 0 {
			return nil
		}
		step := min(b.visibilityPoll, remaining)
		if err := b.waiter.Wait(ctx, step); err != nil {
			return err
		}
	}
}

type categoryCandidates struct {
	category           ContextCategory
	candidateLimit     int
	items              []string
	unavailableSources []ContextSourceName
	noTrace            bool
	notApplicable      bool
}

func (b *ContextSnapshotBuilder) collectCategories(
	ctx context.Context,
	project meta.ProjectInfo,
	issueRow meta.IssueView,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) ([]categoryCandidates, error) {
	// Category 1 (core): bounded error occurrences strictly before cutoff.
	// Failure to read core occurrences or zero visible occurrences fails the
	// entire snapshot build as context unavailable (no identity-only fallback).
	events, appliedEventLimit, err := b.fetchBoundedEvents(
		ctx,
		project,
		issueRow.Fingerprint,
		cutoff,
		DefaultSnapshotMaxEvents,
		cleaning,
	)
	if err != nil {
		return nil, &ContextUnavailableError{Stage: "events", Cause: err}
	}
	if len(events) == 0 {
		return nil, &ContextUnavailableError{
			Stage: "events",
			Cause: errors.New("no error occurrences visible before cutoff"),
		}
	}

	identityItem, err := renderIssueIdentityItem(issueRow, events, appliedEventLimit, cutoff, cleaning)
	if err != nil {
		return nil, &ContextUnavailableError{Stage: "issue_identity", Cause: err}
	}
	cat1 := categoryCandidates{
		category:       ContextCategoryIssueAndLatestError,
		candidateLimit: appliedEventLimit,
		items: []string{
			identityItem,
			renderOccurrenceItem(events[0], DefaultSnapshotMaxStackFrames, cleaning),
		},
	}

	// Category 2: latest occurrence's exact trace spans and trace-ID logs.
	cat2, err := b.collectTraceAndLogs(ctx, project, events, cutoff, cleaning)
	if err != nil {
		return nil, err
	}
	cat2.candidateLimit = snapshotTraceHeaderItems + DefaultSnapshotMaxTraceSpans + DefaultSnapshotMaxTraceLogs

	// Category 3: older occurrences (derived from the same cutoff-bounded set).
	olderLimit := max(0, appliedEventLimit-snapshotLatestOccurrenceCount)
	cat3 := categoryCandidates{
		category:       ContextCategoryOlderOccurrences,
		candidateLimit: olderLimit,
	}
	if len(events) <= 1 {
		cat3.notApplicable = true
	} else {
		older := events[1:]
		if len(older) > olderLimit {
			older = older[:olderLimit]
		}
		cat3.items = make([]string, 0, len(older))
		for _, item := range older {
			cat3.items = append(cat3.items, renderOccurrenceItem(item, DefaultSnapshotMaxOlderStackFrames, cleaning))
		}
	}

	// Category 4: release, deployment, and tag distributions from bounded events.
	cat4 := categoryCandidates{
		category:       ContextCategoryDistributions,
		candidateLimit: appliedEventLimit,
		items:          renderDistributionItems(events, cleaning),
	}

	// Category 5: related-service metrics over time windows strictly before cutoff.
	metricsAnchor := resolveMetricsAnchor(events)
	cat5, err := b.collectRelatedMetrics(ctx, project, metricsAnchor, cutoff, cleaning)
	if err != nil {
		return nil, err
	}

	return []categoryCandidates{cat1, cat2, cat3, cat4, cat5}, nil
}

// snapshotIssueIdentity is serialized as a deterministic JSON object (struct
// field order is fixed) containing only immutable issue keys plus fields
// derived strictly from cutoff-bounded occurrences. Live mutable columns
// (title, level, count, user_count, status, first_seen, last_seen,
// regressed_at) are excluded so a snapshot built minutes after cutoff is
// byte-identical.
type snapshotIssueIdentity struct {
	IssueID                 int     `json:"issue_id"`
	ProjectID               int     `json:"project_id"`
	Fingerprint             string  `json:"fingerprint"`
	Title                   string  `json:"title"`
	Level                   string  `json:"level"`
	CutoffAt                string  `json:"cutoff_at"`
	SampledOccurrences      int     `json:"sampled_occurrences"`
	SampledOccurrencesLimit int     `json:"sampled_occurrences_limit"`
	ObservedFirstSeen       string  `json:"observed_first_seen"`
	ObservedLastSeen        string  `json:"observed_last_seen"`
	LatestEventID           *string `json:"latest_event_id,omitempty"`
}

func renderIssueIdentityItem(
	issueRow meta.IssueView,
	events []Event,
	sampledLimit int,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) (string, error) {
	if len(events) == 0 {
		return "", errors.New("cannot render issue identity without bounded occurrences")
	}
	latest := events[0].Event
	firstSeen := events[len(events)-1].Event.Timestamp.UTC().Format(time.RFC3339Nano)
	lastSeen := latest.Timestamp.UTC().Format(time.RFC3339Nano)
	var latestEventIDPtr *string
	if cleanID := sanitizeTelemetryText(latest.EventID, true, MaxSnapshotShortFieldBytes, cleaning); cleanID != "" {
		latestEventIDPtr = &cleanID
	}
	identity := snapshotIssueIdentity{
		IssueID:   issueRow.ID,
		ProjectID: issueRow.ProjectID,
		Fingerprint: sanitizeTelemetryText(
			issueRow.Fingerprint,
			true,
			MaxSnapshotFingerprintBytes,
			cleaning,
		),
		Title:                   sanitizeTelemetryText(latest.Title(), true, MaxSnapshotTitleBytes, cleaning),
		Level:                   sanitizeTelemetryText(latest.Level, true, MaxSnapshotShortFieldBytes, cleaning),
		CutoffAt:                cutoff.UTC().Format(time.RFC3339Nano),
		SampledOccurrences:      len(events),
		SampledOccurrencesLimit: sampledLimit,
		ObservedFirstSeen:       firstSeen,
		ObservedLastSeen:        lastSeen,
		LatestEventID:           latestEventIDPtr,
	}
	return marshalCanonicalJSON(identity, cleaning)
}

func renderOccurrenceItem(item Event, maxFrames int, cleaning *ContextCleaningSummary) string {
	ev := item.Event
	var out strings.Builder
	eventID := sanitizeTelemetryText(ev.EventID, true, MaxSnapshotShortFieldBytes, cleaning)
	level := sanitizeTelemetryText(ev.Level, true, MaxSnapshotShortFieldBytes, cleaning)
	release := sanitizeTelemetryText(ev.Release, true, MaxSnapshotShortFieldBytes, cleaning)
	env := sanitizeTelemetryText(ev.Environment, true, MaxSnapshotShortFieldBytes, cleaning)
	excType := sanitizeTelemetryText(ev.Exception.Type, true, MaxSnapshotFieldBytes, cleaning)
	excVal := sanitizeTelemetryText(ev.Exception.Value, true, MaxSnapshotFieldBytes, cleaning)
	traceID := ""
	if ev.Contexts != nil && ev.Contexts.Trace != nil {
		traceID = sanitizeTelemetryText(ev.Contexts.Trace.TraceID, true, MaxSnapshotShortFieldBytes, cleaning)
	}

	fmt.Fprintf(
		&out,
		"event id=%s at=%s level=%s release=%s env=%s",
		eventID,
		ev.Timestamp.UTC().Format(time.RFC3339Nano),
		level,
		release,
		env,
	)
	if traceID != "" {
		fmt.Fprintf(&out, " trace_id=%s", traceID)
	}
	if excType != "" || excVal != "" {
		fmt.Fprintf(&out, " exception=%s: %s", excType, excVal)
	} else if msg := sanitizeTelemetryText(ev.Message, true, MaxSnapshotFieldBytes, cleaning); msg != "" {
		fmt.Fprintf(&out, " message=%s", msg)
	}

	frames := ev.Exception.Stacktrace.Frames
	// SDKs report stack frames outermost-first (caller -> callee), so retaining
	// the tail keeps the innermost frames where the failure actually occurred.
	if maxFrames > 0 && len(frames) > maxFrames {
		frames = frames[len(frames)-maxFrames:]
	}
	for _, frame := range frames {
		line := "?"
		if frame.Lineno != nil {
			line = strconv.Itoa(*frame.Lineno)
		}
		fn := sanitizeTelemetryText(frame.Function, true, MaxSnapshotFieldBytes, cleaning)
		file := sanitizeTelemetryText(frame.Filename, true, MaxSnapshotFieldBytes, cleaning)
		fmt.Fprintf(
			&out,
			"\n  at %s (%s:%s) in_app=%t symbolicated=%t",
			fn,
			file,
			line,
			frame.InApp,
			frame.Symbolicated,
		)
	}
	return strings.TrimRightFunc(out.String(), unicode.IsSpace)
}

// snapshotEventsLogsQL pins the exact field set read by the builder so a
// future change to query.IssueEventsLogsQL cannot silently widen the response.
// Response-size limits are handled by fetchBoundedEvents' degradation sequence.
func snapshotEventsLogsQL(fingerprint string, limit int) string {
	return query.IssueEventsLogsQL(fingerprint, "", limit) + " | fields " + snapshotEventProjectedFields
}

func addCleaningSummary(dst *ContextCleaningSummary, src ContextCleaningSummary) {
	if dst == nil {
		return
	}
	dst.NULBytesRemoved += src.NULBytesRemoved
	dst.InvalidUTF8BytesReplaced += src.InvalidUTF8BytesReplaced
	dst.ControlCharsRemoved += src.ControlCharsRemoved
	dst.DelimitersEscaped += src.DelimitersEscaped
	dst.SectionHeadersEscaped += src.SectionHeadersEscaped
	dst.LongFieldsClipped += src.LongFieldsClipped
}

type decodedSnapshotEvent struct {
	event        Event
	symBytes     string
	rawCanonical string
	rawBytes     string
	rawLine      string
}

func sortDecodedSnapshotEvents(candidates []decodedSnapshotEvent) {
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i].event.Event, candidates[j].event.Event
		if !a.Timestamp.Equal(b.Timestamp) {
			return a.Timestamp.After(b.Timestamp)
		}
		if a.EventID != b.EventID {
			return a.EventID < b.EventID
		}
		if a.Exception.Type != b.Exception.Type {
			return a.Exception.Type < b.Exception.Type
		}
		if a.Exception.Value != b.Exception.Value {
			return a.Exception.Value < b.Exception.Value
		}
		if a.Message != b.Message {
			return a.Message < b.Message
		}
		if a.Release != b.Release {
			return a.Release < b.Release
		}
		if candidates[i].symBytes != candidates[j].symBytes {
			return candidates[i].symBytes < candidates[j].symBytes
		}
		if candidates[i].rawCanonical != candidates[j].rawCanonical {
			return candidates[i].rawCanonical < candidates[j].rawCanonical
		}
		if candidates[i].rawBytes != candidates[j].rawBytes {
			return candidates[i].rawBytes < candidates[j].rawBytes
		}
		return candidates[i].rawLine < candidates[j].rawLine
	})
}

func (b *ContextSnapshotBuilder) fetchBoundedEvents(
	ctx context.Context,
	project meta.ProjectInfo,
	fingerprint string,
	cutoff time.Time,
	maxLimit int,
	cleaning *ContextCleaningSummary,
) ([]Event, int, error) {
	var initialCleaning ContextCleaningSummary
	events, err := b.fetchBoundedEventsSingle(ctx, project, fingerprint, cutoff, maxLimit, &initialCleaning)
	if err == nil {
		addCleaningSummary(cleaning, initialCleaning)
		return events, maxLimit, nil
	}
	if !errors.Is(err, query.ErrResponseTooLarge) || maxLimit <= 1 {
		return nil, maxLimit, err
	}

	// Deterministic degradation on ErrResponseTooLarge: first verify the latest
	// occurrence fits on its own (limit 1); if even that exceeds the response
	// cap, fail as context unavailable.
	var latestCleaning ContextCleaningSummary
	latestEvents, latestErr := b.fetchBoundedEventsSingle(ctx, project, fingerprint, cutoff, 1, &latestCleaning)
	if latestErr != nil {
		return nil, 1, latestErr
	}

	// Halve the fetch limit deterministically (100 -> 50 -> 25 -> 12 -> 6 -> 3)
	// until the response fits, falling back to the limit=1 latest occurrence.
	for tryLimit := maxLimit / 2; tryLimit > 1; tryLimit /= 2 {
		var tryCleaning ContextCleaningSummary
		tryEvents, tryErr := b.fetchBoundedEventsSingle(ctx, project, fingerprint, cutoff, tryLimit, &tryCleaning)
		if tryErr == nil {
			addCleaningSummary(cleaning, tryCleaning)
			return tryEvents, tryLimit, nil
		}
		if !errors.Is(tryErr, query.ErrResponseTooLarge) {
			return nil, tryLimit, tryErr
		}
	}

	addCleaningSummary(cleaning, latestCleaning)
	return latestEvents, 1, nil
}

func (b *ContextSnapshotBuilder) fetchBoundedEventsSingle(
	ctx context.Context,
	project meta.ProjectInfo,
	fingerprint string,
	cutoff time.Time,
	limit int,
	cleaning *ContextCleaningSummary,
) ([]Event, error) {
	expr := snapshotEventsLogsQL(fingerprint, limit)
	start := query.MinTimestamp.UTC()
	body, err := b.querier.Query(
		ctx,
		project,
		query.SignalLogs,
		"/select/logsql/query",
		url.Values{
			"query": {expr},
			"limit": {strconv.Itoa(limit)},
			"start": {start.Format(time.RFC3339Nano)},
			"end":   {cutoff.UTC().Format(time.RFC3339Nano)},
		},
	)
	if err != nil {
		return nil, err
	}

	candidates := make([]decodedSnapshotEvent, 0, min(limit, DefaultSnapshotMaxEvents))
	nonEmptyLines := 0
	parseErrors := 0
	parsedRecords := 0
	err = query.ReadVLogsLines(bytes.NewReader(body), b.maxErrorLineBytes, func(line []byte) {
		nonEmptyLines++
		line = cleanRawJSONWireBytes(line, cleaning)
		var record map[string]json.RawMessage
		if json.Unmarshal(line, &record) != nil || record == nil {
			parseErrors++
			return
		}
		symField, hasSym := record["symbolicated_event"]
		if !hasSym || len(symField) == 0 {
			parseErrors++
			return
		}
		var symbolicated string
		if json.Unmarshal(symField, &symbolicated) != nil {
			parseErrors++
			return
		}
		symBytes := cleanRawJSONWireBytes([]byte(symbolicated), cleaning)
		trimmedSym := bytes.TrimSpace(symBytes)
		if len(trimmedSym) == 0 || trimmedSym[0] != '{' {
			parseErrors++
			return
		}
		var ev errortrack.Event
		if json.Unmarshal(symBytes, &ev) != nil {
			parseErrors++
			return
		}
		parsedRecords++

		var rawText string
		if rawField, hasRaw := record["raw_event"]; hasRaw && len(rawField) > 0 &&
			!bytes.Equal(bytes.TrimSpace(rawField), []byte("null")) {
			if json.Unmarshal(rawField, &rawText) != nil {
				parseErrors++
				return
			}
		}

		if ev.Timestamp.IsZero() {
			if parsed, ok := extractRecordTimestamp(record); ok {
				ev.Timestamp = parsed
			}
		}
		// Fail closed: untimestamped or at/after-cutoff events never enter the snapshot.
		if ev.Timestamp.IsZero() {
			return
		}
		ev.Timestamp = ev.Timestamp.UTC()
		if !ev.Timestamp.Before(cutoff) {
			return
		}
		rawBytesCleaned := cleanRawJSONWireBytes([]byte(rawText), cleaning)
		var raw map[string]any
		var contexts map[string]any
		rawCanonical := string(rawBytesCleaned)
		if len(bytes.TrimSpace(rawBytesCleaned)) > 0 {
			if decoded, decErr := decodeJSONMapWithNumbers(rawBytesCleaned); decErr == nil {
				raw = decoded
				contexts, _ = raw["contexts"].(map[string]any)
				if canon, canonErr := marshalCanonicalJSON(sanitizeJSONValue(raw, nil), nil); canonErr == nil {
					rawCanonical = canon
				}
			}
		}
		candidates = append(candidates, decodedSnapshotEvent{
			event:        Event{Event: ev, Raw: raw, Contexts: contexts},
			symBytes:     string(symBytes),
			rawCanonical: rawCanonical,
			rawBytes:     string(rawBytesCleaned),
			rawLine:      string(line),
		})
	})
	if err != nil {
		return nil, err
	}
	if parseErrors > 0 || (nonEmptyLines > 0 && parsedRecords == 0) {
		return nil, fmt.Errorf(
			"malformed occurrences response: %d unparsable lines out of %d non-empty lines (%d parsed)",
			parseErrors,
			nonEmptyLines,
			parsedRecords,
		)
	}

	// Sort deterministically BEFORE deduplication so shuffled backend output
	// always yields the exact same ordered set and duplicate winner.
	sortDecodedSnapshotEvents(candidates)

	result := make([]Event, 0, min(len(candidates), limit))
	seen := make(map[string]struct{}, len(candidates))
	for _, item := range candidates {
		if eid := item.event.Event.EventID; eid != "" {
			if _, dup := seen[eid]; dup {
				continue
			}
			seen[eid] = struct{}{}
		}
		result = append(result, item.event)
		if limit > 0 && len(result) == limit {
			break
		}
	}
	return result, nil
}

func extractLatestEventTraceID(events []Event) (string, bool) {
	if len(events) == 0 {
		return "", false
	}
	latest := events[0].Event
	if latest.Contexts == nil || latest.Contexts.Trace == nil {
		return "", false
	}
	traceID := strings.TrimSpace(latest.Contexts.Trace.TraceID)
	if traceID == "" || !query.ValidateTraceID(traceID) {
		return "", false
	}
	return traceID, true
}

func (b *ContextSnapshotBuilder) collectTraceAndLogs(
	ctx context.Context,
	project meta.ProjectInfo,
	events []Event,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) (categoryCandidates, error) {
	cat := categoryCandidates{category: ContextCategoryTraceAndLogs}
	traceID, ok := extractLatestEventTraceID(events)
	if !ok {
		cat.noTrace = true
		return cat, nil
	}
	latest := events[0].Event

	spanItems, traceErr := b.fetchBoundedTraceSpans(ctx, project, traceID, cutoff, cleaning)
	if traceErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cat, &ContextUnavailableError{Stage: "trace", Cause: ctxErr}
		}
		cat.unavailableSources = append(cat.unavailableSources, ContextSourceTrace)
	} else {
		cat.items = append(cat.items, spanItems...)
	}

	logItems, logErr := b.fetchBoundedTraceLogs(ctx, project, traceID, latest.Timestamp, cutoff, cleaning)
	if logErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return cat, &ContextUnavailableError{Stage: "trace_logs", Cause: ctxErr}
		}
		cat.unavailableSources = append(cat.unavailableSources, ContextSourceTraceLogs)
	} else {
		cat.items = append(cat.items, logItems...)
	}

	return cat, nil
}

// isTraceNotFoundError reports whether err is the exact HTTP 404 Jaeger
// "trace not found" response returned by StorageQuerier for a missing trace in
// VictoriaTraces: `query backend returned HTTP 404: {"errors":[{"code":404,"msg":"trace not found"}]}`.
// Other 404 bodies (such as reverse-proxy 404 pages), 5xx responses, and
// transport errors return false so outages stay source_unavailable.
func isTraceNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	const prefix = "query backend returned HTTP 404: "
	msg := err.Error()
	if !strings.HasPrefix(msg, prefix) {
		return false
	}
	rawBody := strings.TrimSpace(strings.TrimPrefix(msg, prefix))
	if rawBody == "" {
		return false
	}
	var payload struct {
		Errors []struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		} `json:"errors"`
	}
	dec := json.NewDecoder(strings.NewReader(rawBody))
	if err := dec.Decode(&payload); err != nil {
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return false
	}
	if len(payload.Errors) != 1 {
		return false
	}
	entry := payload.Errors[0]
	return entry.Code == http.StatusNotFound && strings.EqualFold(strings.TrimSpace(entry.Msg), "trace not found")
}

type snapshotJaegerTrace struct {
	TraceID   string `json:"traceID"`
	Processes map[string]struct {
		ServiceName string `json:"serviceName"`
	} `json:"processes"`
	Spans []struct {
		SpanID        string `json:"spanID"`
		OperationName string `json:"operationName"`
		ProcessID     string `json:"processID"`
		StartTime     int64  `json:"startTime"`
		Duration      int64  `json:"duration"`
		References    []struct {
			RefType string `json:"refType"`
			SpanID  string `json:"spanID"`
		} `json:"references"`
		Tags []struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
		} `json:"tags"`
	} `json:"spans"`
}

type traceVisibilityState uint8

const (
	traceVisibilityNotYet traceVisibilityState = iota
	traceVisibilityVisible
	traceVisibilityUnavailable
)

func traceMatchesID(traceObj snapshotJaegerTrace, traceID string) bool {
	return traceObj.TraceID == "" || strings.EqualFold(strings.TrimSpace(traceObj.TraceID), traceID)
}

func (b *ContextSnapshotBuilder) fetchJaegerTraces(
	ctx context.Context,
	project meta.ProjectInfo,
	traceID string,
	cleaning *ContextCleaningSummary,
) ([]snapshotJaegerTrace, error) {
	body, err := b.querier.Query(
		ctx,
		project,
		query.SignalTraces,
		"/select/jaeger/api/traces/"+url.PathEscape(traceID),
		nil,
	)
	if err != nil {
		if isTraceNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	var envelope struct {
		Data   *json.RawMessage `json:"data"`
		Errors json.RawMessage  `json:"errors"`
		Error  json.RawMessage  `json:"error"`
	}
	body = cleanRawJSONWireBytes(body, cleaning)
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&envelope); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trace response contains trailing data")
	}
	if trimmedErr := bytes.TrimSpace(envelope.Error); len(trimmedErr) > 0 &&
		!bytes.Equal(trimmedErr, []byte("null")) && !bytes.Equal(trimmedErr, []byte(`""`)) {
		return nil, fmt.Errorf("trace response reported error: %s", string(trimmedErr))
	}
	if trimmedErrs := bytes.TrimSpace(envelope.Errors); len(trimmedErrs) > 0 &&
		!bytes.Equal(trimmedErrs, []byte("null")) && !bytes.Equal(trimmedErrs, []byte("[]")) {
		return nil, fmt.Errorf("trace response reported errors: %s", string(trimmedErrs))
	}
	if envelope.Data == nil {
		return nil, errors.New("trace response missing data field")
	}
	var traces []snapshotJaegerTrace
	dataDec := json.NewDecoder(bytes.NewReader(*envelope.Data))
	dataDec.UseNumber()
	if err := dataDec.Decode(&traces); err != nil {
		return nil, err
	}
	if len(traces) == 0 {
		return nil, nil
	}
	return traces, nil
}

func (b *ContextSnapshotBuilder) probeTraceVisibility(
	ctx context.Context,
	project meta.ProjectInfo,
	traceID string,
) traceVisibilityState {
	traces, err := b.fetchJaegerTraces(ctx, project, traceID, nil)
	if err != nil {
		return traceVisibilityUnavailable
	}
	for _, traceObj := range traces {
		if !traceMatchesID(traceObj, traceID) {
			continue
		}
		if len(traceObj.Spans) > 0 {
			return traceVisibilityVisible
		}
	}
	return traceVisibilityNotYet
}

func (b *ContextSnapshotBuilder) fetchBoundedTraceSpans(
	ctx context.Context,
	project meta.ProjectInfo,
	traceID string,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) ([]string, error) {
	traces, err := b.fetchJaegerTraces(ctx, project, traceID, cleaning)
	if err != nil {
		return nil, err
	}
	if len(traces) == 0 {
		return nil, nil
	}

	type parsedSpan struct {
		spanID    string
		parentID  string
		service   string
		operation string
		startUS   int64
		duration  int64
		isError   bool
	}
	parsed := make([]parsedSpan, 0)
	for _, traceObj := range traces {
		if !traceMatchesID(traceObj, traceID) {
			continue
		}
		for _, sp := range traceObj.Spans {
			// Fail closed: drop spans without a valid positive start time, with
			// negative duration, with overflowing end time, or whose reconstructed
			// end plus the Jaeger microsecond-truncation margin is not strictly
			// before cutoff.
			if sp.StartTime <= 0 || sp.Duration < 0 {
				continue
			}
			if sp.Duration > math.MaxInt64-sp.StartTime {
				continue
			}
			endTime := time.UnixMicro(sp.StartTime + sp.Duration).UTC()
			if !endTime.Add(snapshotSpanCutoffMargin).Before(cutoff) {
				continue
			}
			parent := snapshotRootSpanParent
			var parents []string
			for _, ref := range sp.References {
				if strings.EqualFold(ref.RefType, "CHILD_OF") && strings.TrimSpace(ref.SpanID) != "" {
					parents = append(parents, strings.TrimSpace(ref.SpanID))
				}
			}
			if len(parents) > 0 {
				sort.Strings(parents)
				parent = parents[0]
			}
			isError := false
			for _, tag := range sp.Tags {
				valStr := fmt.Sprint(tag.Value)
				if (tag.Key == "error" && strings.EqualFold(valStr, "true")) ||
					(tag.Key == "otel.status_code" && strings.EqualFold(valStr, "ERROR")) {
					isError = true
				}
			}
			service := ""
			if proc, ok := traceObj.Processes[sp.ProcessID]; ok {
				service = proc.ServiceName
			}
			parsed = append(parsed, parsedSpan{
				spanID:    sp.SpanID,
				parentID:  parent,
				service:   service,
				operation: sp.OperationName,
				startUS:   sp.StartTime,
				duration:  sp.Duration,
				isError:   isError,
			})
		}
	}
	if len(parsed) == 0 {
		return nil, nil
	}

	sort.Slice(parsed, func(i, j int) bool {
		a, b := parsed[i], parsed[j]
		if a.startUS != b.startUS {
			return a.startUS < b.startUS
		}
		if a.spanID != b.spanID {
			return a.spanID < b.spanID
		}
		if a.operation != b.operation {
			return a.operation < b.operation
		}
		if a.duration != b.duration {
			return a.duration > b.duration
		}
		if a.service != b.service {
			return a.service < b.service
		}
		if a.parentID != b.parentID {
			return a.parentID < b.parentID
		}
		return a.isError && !b.isError
	})

	deduped := make([]parsedSpan, 0, min(len(parsed), DefaultSnapshotMaxTraceSpans))
	seenSpans := make(map[string]struct{}, len(parsed))
	for _, sp := range parsed {
		if sp.spanID != "" {
			if _, dup := seenSpans[sp.spanID]; dup {
				continue
			}
			seenSpans[sp.spanID] = struct{}{}
		}
		deduped = append(deduped, sp)
		if len(deduped) == DefaultSnapshotMaxTraceSpans {
			break
		}
	}

	items := make([]string, 0, len(deduped)+1)
	items = append(items, fmt.Sprintf("trace_id=%s spans=%d", traceID, len(deduped)))
	for _, sp := range deduped {
		spanID := sanitizeTelemetryText(sp.spanID, true, MaxSnapshotShortFieldBytes, cleaning)
		parentID := sanitizeTelemetryText(sp.parentID, true, MaxSnapshotShortFieldBytes, cleaning)
		service := sanitizeTelemetryText(sp.service, true, MaxSnapshotShortFieldBytes, cleaning)
		op := sanitizeTelemetryText(sp.operation, true, MaxSnapshotFieldBytes, cleaning)
		var line strings.Builder
		fmt.Fprintf(&line, "- span=%s parent=%s", spanID, parentID)
		if service != "" {
			fmt.Fprintf(&line, " service=%s", service)
		}
		fmt.Fprintf(&line, " start=%s", time.UnixMicro(sp.startUS).UTC().Format(time.RFC3339Nano))
		fmt.Fprintf(&line, " operation=%q duration_us=%d error=%t", op, sp.duration, sp.isError)
		items = append(items, strings.TrimRightFunc(line.String(), unicode.IsSpace))
	}
	return items, nil
}

func (b *ContextSnapshotBuilder) fetchBoundedTraceLogs(
	ctx context.Context,
	project meta.ProjectInfo,
	traceID string,
	eventAt time.Time,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) ([]string, error) {
	windowStart := eventAt.UTC().Add(-DefaultSnapshotTraceLogWindow)
	windowEnd := eventAt.UTC().Add(DefaultSnapshotTraceLogWindow)
	if windowEnd.After(cutoff) {
		windowEnd = cutoff.UTC()
	}
	if windowStart.After(windowEnd) {
		windowStart = windowEnd.Add(-DefaultSnapshotTraceLogWindow)
	}

	expr := `(level:="error" OR level:="warn" OR severity_text:="ERROR" OR severity_text:="WARN") AND trace_id:=` +
		strconv.Quote(traceID) +
		` | sort by (_time) desc | limit ` + strconv.Itoa(DefaultSnapshotMaxTraceLogs)
	values := url.Values{
		"query": {expr},
		"limit": {strconv.Itoa(DefaultSnapshotMaxTraceLogs)},
		"start": {windowStart.Format(time.RFC3339Nano)},
		"end":   {windowEnd.Format(time.RFC3339Nano)},
	}
	body, err := b.querier.Query(ctx, project, query.SignalLogs, "/select/logsql/query", values)
	if err != nil {
		return nil, err
	}

	type parsedLog struct {
		ts       time.Time
		level    string
		service  string
		message  string
		rendered string
	}
	parsed := make([]parsedLog, 0, DefaultSnapshotMaxTraceLogs)
	nonEmptyLines := 0
	parseErrors := 0
	parsedValidLines := 0
	err = query.ReadVLogsLines(bytes.NewReader(body), b.maxErrorLineBytes, func(line []byte) {
		nonEmptyLines++
		recMap, decErr := decodeJSONMapWithNumbers(cleanRawJSONWireBytes(line, cleaning))
		if decErr != nil {
			parseErrors++
			return
		}
		ts, ok := extractDecodedMapTimestamp(recMap)
		if !ok {
			if _, hasErr := recMap["error"]; hasErr {
				parseErrors++
			}
			return
		}
		parsedValidLines++
		// Fail closed: log records outside [windowStart, windowEnd) (where
		// windowEnd <= cutoff) never enter the snapshot.
		ts = ts.UTC()
		if !ts.Before(windowEnd) || ts.Before(windowStart) {
			return
		}
		if recTraceID := firstNonEmptyString(recMap, "trace_id", "traceID"); recTraceID != "" &&
			!strings.EqualFold(strings.TrimSpace(recTraceID), traceID) {
			return
		}
		level := sanitizeTelemetryText(
			firstNonEmptyString(recMap, "level", "severity_text"),
			true,
			MaxSnapshotShortFieldBytes,
			cleaning,
		)
		service := sanitizeTelemetryText(
			firstNonEmptyString(recMap, "service_name", "service.name", "service"),
			true,
			MaxSnapshotShortFieldBytes,
			cleaning,
		)
		msg := sanitizeTelemetryText(
			firstNonEmptyString(recMap, "message", "_msg", "body"),
			true,
			MaxSnapshotFieldBytes,
			cleaning,
		)
		var out strings.Builder
		fmt.Fprintf(&out, "log at=%s level=%s", ts.Format(time.RFC3339Nano), level)
		if service != "" {
			fmt.Fprintf(&out, " service=%s", service)
		}
		fmt.Fprintf(&out, " msg=%s", msg)
		rendered := sanitizeTelemetryText(out.String(), true, MaxSnapshotTraceLogLineBytes, cleaning)
		parsed = append(parsed, parsedLog{
			ts:       ts,
			level:    level,
			service:  service,
			message:  msg,
			rendered: rendered,
		})
	})
	if err != nil {
		return nil, err
	}
	if parseErrors > 0 || (nonEmptyLines > 0 && parsedValidLines == 0) {
		return nil, fmt.Errorf(
			"malformed trace logs response: %d unparsable lines out of %d non-empty lines (%d valid)",
			parseErrors,
			nonEmptyLines,
			parsedValidLines,
		)
	}

	sort.Slice(parsed, func(i, j int) bool {
		a, b := parsed[i], parsed[j]
		if !a.ts.Equal(b.ts) {
			return a.ts.After(b.ts)
		}
		if a.level != b.level {
			return a.level < b.level
		}
		if a.service != b.service {
			return a.service < b.service
		}
		return a.message < b.message
	})

	items := make([]string, 0, min(len(parsed), DefaultSnapshotMaxTraceLogs))
	seen := make(map[string]struct{}, len(parsed))
	for _, entry := range parsed {
		if _, dup := seen[entry.rendered]; dup {
			continue
		}
		seen[entry.rendered] = struct{}{}
		items = append(items, entry.rendered)
		if len(items) == DefaultSnapshotMaxTraceLogs {
			break
		}
	}
	return items, nil
}

func renderDistributionItems(events []Event, cleaning *ContextCleaningSummary) []string {
	if len(events) == 0 {
		return nil
	}

	// 1. Release timeline derived strictly from cutoff-bounded occurrences.
	type releaseAgg struct {
		release   string
		firstSeen time.Time
		lastSeen  time.Time
		count     int
	}
	releases := make(map[string]*releaseAgg)
	distributions := make(map[string]map[string]int)
	addCleanDist := func(dim, val string) {
		if dim == "" || val == "" {
			return
		}
		if distributions[dim] == nil {
			distributions[dim] = make(map[string]int)
		}
		distributions[dim][val]++
	}
	addDist := func(dim, rawVal string) {
		dim = sanitizeTelemetryText(strings.TrimSpace(dim), true, MaxSnapshotShortFieldBytes, cleaning)
		val := sanitizeTelemetryText(strings.TrimSpace(rawVal), true, MaxSnapshotFieldBytes, cleaning)
		addCleanDist(dim, val)
	}

	for _, item := range events {
		ev := item.Event
		ts := ev.Timestamp.UTC()
		if rel := sanitizeTelemetryText(
			strings.TrimSpace(ev.Release),
			true,
			MaxSnapshotShortFieldBytes,
			cleaning,
		); rel != "" {
			agg, exists := releases[rel]
			if !exists {
				releases[rel] = &releaseAgg{release: rel, firstSeen: ts, lastSeen: ts, count: 1}
			} else {
				if ts.Before(agg.firstSeen) {
					agg.firstSeen = ts
				}
				if ts.After(agg.lastSeen) {
					agg.lastSeen = ts
				}
				agg.count++
			}
			addCleanDist("release", rel)
		}
		if env := strings.TrimSpace(ev.Environment); env != "" {
			addDist("environment", env)
		}
		tagKeys := make([]string, 0, len(ev.Tags))
		for k := range ev.Tags {
			tagKeys = append(tagKeys, k)
		}
		sort.Strings(tagKeys)
		for _, k := range tagKeys {
			addDist("tag."+k, ev.Tags[k])
		}
		for _, ctxName := range []string{"browser", "os"} {
			if rawVal, ok := item.Contexts[ctxName]; ok {
				cleaned := sanitizeJSONValue(rawVal, cleaning)
				if encoded, err := marshalCanonicalJSON(cleaned, cleaning); err == nil && encoded != "" {
					addDist("context."+ctxName, encoded)
				}
			}
		}
	}

	relList := make([]*releaseAgg, 0, len(releases))
	for _, agg := range releases {
		relList = append(relList, agg)
	}
	sort.Slice(relList, func(i, j int) bool {
		if !relList[i].lastSeen.Equal(relList[j].lastSeen) {
			return relList[i].lastSeen.After(relList[j].lastSeen)
		}
		return relList[i].release < relList[j].release
	})
	if len(relList) > DefaultSnapshotMaxReleases {
		relList = relList[:DefaultSnapshotMaxReleases]
	}

	dimKeys := make([]string, 0, len(distributions))
	for k := range distributions {
		dimKeys = append(dimKeys, k)
	}
	sort.Strings(dimKeys)
	if len(dimKeys) > DefaultSnapshotMaxDistributionKeys {
		dimKeys = dimKeys[:DefaultSnapshotMaxDistributionKeys]
	}

	items := make([]string, 0, len(relList)+len(dimKeys))
	for _, agg := range relList {
		items = append(items, fmt.Sprintf(
			"release=%s count=%d first_seen=%s last_seen=%s",
			agg.release,
			agg.count,
			agg.firstSeen.UTC().Format(time.RFC3339Nano),
			agg.lastSeen.UTC().Format(time.RFC3339Nano),
		))
	}

	type valueCount struct {
		Value string `json:"value"`
		Count int    `json:"count"`
	}
	type distRow struct {
		Dimension string       `json:"dimension"`
		Top       []valueCount `json:"top"`
	}
	for _, dim := range dimKeys {
		counts := distributions[dim]
		pairs := make([]valueCount, 0, len(counts))
		for val, cnt := range counts {
			pairs = append(pairs, valueCount{Value: val, Count: cnt})
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].Count != pairs[j].Count {
				return pairs[i].Count > pairs[j].Count
			}
			return pairs[i].Value < pairs[j].Value
		})
		if len(pairs) > DefaultSnapshotMaxDistributionValues {
			pairs = pairs[:DefaultSnapshotMaxDistributionValues]
		}
		encoded, err := marshalCanonicalJSON(distRow{Dimension: dim, Top: pairs}, cleaning)
		if err == nil && encoded != "" {
			items = append(items, encoded)
		}
	}
	return items
}

func resolveMetricsAnchor(events []Event) time.Time {
	return events[len(events)-1].Event.Timestamp.UTC()
}

func (b *ContextSnapshotBuilder) collectRelatedMetrics(
	ctx context.Context,
	project meta.ProjectInfo,
	anchor time.Time,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) (categoryCandidates, error) {
	cat := categoryCandidates{category: ContextCategoryRelatedMetrics}
	start := anchor.UTC().Add(-DefaultSnapshotMetricsHalfWindow)
	end := anchor.UTC().Add(DefaultSnapshotMetricsHalfWindow)
	// VictoriaMetrics floors ingested sample timestamps to whole milliseconds
	// and query_range treats end as inclusive (rounding end to nearest ms).
	// Because a stored sample timestamp t stands for a real instant in
	// [t, t + 1 ms), fail closed by clamping end to the latest whole
	// millisecond m with m + snapshotMetricCutoffMargin <= cutoff.
	maxEnd := cutoff.UTC().Add(-snapshotMetricCutoffMargin).Truncate(time.Millisecond)
	if end.After(maxEnd) {
		end = maxEnd
	}
	if start.After(end) {
		start = end.Add(-DefaultSnapshotMetricsHalfWindow)
	}

	queries := []struct {
		name   string
		source ContextSourceName
		expr   string
	}{
		{
			name:   "error_rate",
			source: ContextSourceMetricsErrorRate,
			expr:   `sum(rate(http_server_request_duration_seconds_count{http_response_status_code=~"5.."}[5m]))`,
		},
		{
			name:   "request_rate",
			source: ContextSourceMetricsRequestRate,
			expr:   `sum(rate(http_server_request_duration_seconds_count[5m]))`,
		},
	}
	cat.candidateLimit = len(queries) * DefaultSnapshotMaxMetricSeriesPerQuery

	for _, item := range queries {
		body, err := b.querier.Query(
			ctx,
			project,
			query.SignalMetrics,
			"/api/v1/query_range",
			url.Values{
				"query": {item.expr},
				"start": {start.Format(time.RFC3339Nano)},
				"end":   {end.Format(time.RFC3339Nano)},
				"step":  {strconv.Itoa(DefaultSnapshotMetricsStepSeconds)},
			},
		)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return cat, &ContextUnavailableError{Stage: "metrics", Cause: ctxErr}
			}
			cat.unavailableSources = append(cat.unavailableSources, item.source)
			continue
		}
		seriesItems, parseErr := parseBoundedMetricSeries(item.name, body, cutoff, cleaning)
		if parseErr != nil {
			cat.unavailableSources = append(cat.unavailableSources, item.source)
			continue
		}
		cat.items = append(cat.items, seriesItems...)
	}

	return cat, nil
}

func parseBoundedMetricSeries(
	queryName string,
	body []byte,
	cutoff time.Time,
	cleaning *ContextCleaningSummary,
) ([]string, error) {
	type rawMetricSeries struct {
		Metric map[string]string `json:"metric"`
		Values [][]any           `json:"values"`
	}
	var response struct {
		Status string `json:"status"`
		Data   *struct {
			Result *json.RawMessage `json:"result"`
		} `json:"data"`
	}
	body = cleanRawJSONWireBytes(body, cleaning)
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&response); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("metrics query %s returned trailing data", queryName)
	}
	if response.Status != "success" {
		return nil, fmt.Errorf("metrics query %s returned status %q", queryName, response.Status)
	}
	if response.Data == nil || response.Data.Result == nil {
		return nil, fmt.Errorf("metrics query %s missing data.result", queryName)
	}
	var rawResults []rawMetricSeries
	resDec := json.NewDecoder(bytes.NewReader(*response.Data.Result))
	resDec.UseNumber()
	if err := resDec.Decode(&rawResults); err != nil {
		return nil, err
	}

	type metricPoint struct {
		ts    time.Time
		value string
	}
	type parsedSeries struct {
		labelKey string
		labels   map[string]string
		points   []metricPoint
	}
	seriesList := make([]parsedSeries, 0, len(rawResults))
	for _, rawSeries := range rawResults {
		points := make([]metricPoint, 0, len(rawSeries.Values))
		for _, pair := range rawSeries.Values {
			if len(pair) < 2 {
				continue
			}
			ts, ok := parseMetricTimestamp(pair[0])
			if !ok || ts.Add(snapshotMetricCutoffMargin).After(cutoff) {
				continue
			}
			valStr, ok := parseMetricValue(pair[1])
			if !ok {
				continue
			}
			points = append(points, metricPoint{ts: ts.UTC(), value: valStr})
		}
		if len(points) == 0 {
			continue
		}
		sort.Slice(points, func(i, j int) bool {
			if !points[i].ts.Equal(points[j].ts) {
				return points[i].ts.Before(points[j].ts)
			}
			return points[i].value < points[j].value
		})
		if len(points) > DefaultSnapshotMaxMetricPoints {
			downsampled := make([]metricPoint, 0, DefaultSnapshotMaxMetricPoints)
			lastIdx := len(points) - 1
			denom := DefaultSnapshotMaxMetricPoints - 1
			for k := range DefaultSnapshotMaxMetricPoints {
				idx := (k * lastIdx) / denom
				downsampled = append(downsampled, points[idx])
			}
			points = downsampled
		}

		cleanLabels := make(map[string]string, len(rawSeries.Metric))
		labelKeys := make([]string, 0, len(rawSeries.Metric))
		for k := range rawSeries.Metric {
			labelKeys = append(labelKeys, k)
		}
		sort.Strings(labelKeys)
		for _, k := range labelKeys {
			ck := sanitizeTelemetryText(k, true, MaxSnapshotShortFieldBytes, cleaning)
			cv := sanitizeTelemetryText(rawSeries.Metric[k], true, MaxSnapshotShortFieldBytes, cleaning)
			if ck == "" {
				continue
			}
			cleanLabels[ck] = cv
		}
		// Build an injective canonical label key from the deduplicated sanitized
		// labels so distinct label maps never collide (e.g. {"a":"1,b=2"} vs
		// {"a":"1","b":"2"}).
		cleanKeys := make([]string, 0, len(cleanLabels))
		for ck := range cleanLabels {
			cleanKeys = append(cleanKeys, ck)
		}
		sort.Strings(cleanKeys)
		var keyBuilder strings.Builder
		for idx, ck := range cleanKeys {
			if idx > 0 {
				keyBuilder.WriteByte(',')
			}
			keyBuilder.WriteString(strconv.Quote(ck))
			keyBuilder.WriteByte('=')
			keyBuilder.WriteString(strconv.Quote(cleanLabels[ck]))
		}
		seriesList = append(seriesList, parsedSeries{
			labelKey: keyBuilder.String(),
			labels:   cleanLabels,
			points:   points,
		})
	}

	sort.Slice(seriesList, func(i, j int) bool {
		if seriesList[i].labelKey != seriesList[j].labelKey {
			return seriesList[i].labelKey < seriesList[j].labelKey
		}
		if len(seriesList[i].points) != len(seriesList[j].points) {
			return len(seriesList[i].points) > len(seriesList[j].points)
		}
		for k := range seriesList[i].points {
			pi, pj := seriesList[i].points[k], seriesList[j].points[k]
			if !pi.ts.Equal(pj.ts) {
				return pi.ts.Before(pj.ts)
			}
			if pi.value != pj.value {
				return pi.value < pj.value
			}
		}
		return false
	})
	if len(seriesList) > DefaultSnapshotMaxMetricSeriesPerQuery {
		seriesList = seriesList[:DefaultSnapshotMaxMetricSeriesPerQuery]
	}

	type serializedPoint struct {
		At    string `json:"at"`
		Value string `json:"value"`
	}
	type serializedSeries struct {
		Metric string            `json:"metric"`
		Labels map[string]string `json:"labels,omitempty"`
		Points []serializedPoint `json:"points"`
	}
	items := make([]string, 0, len(seriesList))
	for _, s := range seriesList {
		pts := make([]serializedPoint, 0, len(s.points))
		for _, p := range s.points {
			pts = append(pts, serializedPoint{
				At:    p.ts.UTC().Format(time.RFC3339),
				Value: p.value,
			})
		}
		encoded, err := marshalCanonicalJSON(serializedSeries{
			Metric: queryName,
			Labels: s.labels,
			Points: pts,
		}, cleaning)
		if err == nil && encoded != "" {
			items = append(items, encoded)
		}
	}
	return items, nil
}

type assembledSection struct {
	title string
	items []string
}

// assembleSnapshot performs deterministic strict-prefix trimming across the
// five priority-ordered categories and assembles the final <untrusted_telemetry>
// text directly from the exact accounted pieces (wrapper open, section headers,
// item separators, items, wrapper close), with no post-accounting trimming,
// clipping, or escaping:
//   - len(contextText) <= budget always
//   - increasing budget never omits an item included at a smaller budget
//   - every category satisfies CandidateItems == IncludedItems + OmittedItems
//     and CandidateBytes == IncludedBytes + OmittedBytes
//   - OverheadBytes is summed from the wrapper, headers, and separators
//   - verifyAssembledSnapshot proves len(contextText) == IncludedBytes +
//     OverheadBytes and that every included item appears verbatim.
func assembleSnapshot(
	cutoff time.Time,
	budget int,
	collected []categoryCandidates,
	cleaning ContextCleaningSummary,
) (string, json.RawMessage, error) {
	openTag := "<" + UntrustedTelemetryTag + ">\n"
	closeTag := "\n</" + UntrustedTelemetryTag + ">"
	wrapperOverhead := len(openTag) + len(closeTag)
	innerBudget := budget - wrapperOverhead
	if innerBudget <= 0 {
		return "", nil, &ContextUnavailableError{
			Stage: "budget",
			Cause: fmt.Errorf(
				"context budget %d bytes cannot fit untrusted wrapper (%d bytes)",
				budget,
				wrapperOverhead,
			),
		}
	}

	usedBodyBytes := 0
	anySectionStarted := false
	budgetExhausted := false
	sections := make([]assembledSection, 0, len(collected))
	manifests := make([]ContextCategoryManifest, 0, len(collected))
	totalIncludedBytes := 0
	overheadBytes := wrapperOverhead

	for _, cat := range collected {
		catManifest := ContextCategoryManifest{
			Category:           cat.category,
			CandidateLimit:     cat.candidateLimit,
			CandidateItems:     len(cat.items),
			UnavailableSources: cat.unavailableSources,
		}
		for _, item := range cat.items {
			catManifest.CandidateBytes += len(item)
		}

		includedItems := make([]string, 0, len(cat.items))
		sectionStarted := false
		headerLen := len("== " + cat.category.SectionTitle() + " ==\n")
		if anySectionStarted {
			headerLen = len("\n== " + cat.category.SectionTitle() + " ==\n")
		}

		for itemIdx, item := range cat.items {
			if budgetExhausted {
				catManifest.OmittedItems++
				catManifest.OmittedBytes += len(item)
				continue
			}

			itemOverhead := 1 // "\n" separator between items in the same section
			if !sectionStarted {
				itemOverhead = headerLen
			}
			remaining := innerBudget - usedBodyBytes

			if itemOverhead+len(item) <= remaining {
				usedBodyBytes += itemOverhead + len(item)
				overheadBytes += itemOverhead
				sectionStarted = true
				anySectionStarted = true
				includedItems = append(includedItems, item)
				catManifest.IncludedItems++
				catManifest.IncludedBytes += len(item)
				continue
			}

			// Category 1 Item 0 (issue identity) is the always-present minimum:
			// if it does not fit whole with the wrapper and header, the build
			// fails as context unavailable rather than truncating identity JSON.
			if cat.category == ContextCategoryIssueAndLatestError && itemIdx == 0 {
				required := wrapperOverhead + itemOverhead + len(item)
				return "", nil, &ContextUnavailableError{
					Stage: "budget",
					Cause: fmt.Errorf(
						"context budget %d bytes cannot fit issue identity (%d bytes required)",
						budget,
						required,
					),
				}
			}

			// Category 1 Item 1 (latest error + stack) may be deterministically
			// truncated on a UTF-8 boundary when at least minTruncatedItemBytes
			// remain. Categories 2..5 are strictly whole-or-omit.
			if cat.category == ContextCategoryIssueAndLatestError && itemIdx == 1 {
				availForItem := remaining - itemOverhead
				if availForItem >= minTruncatedItemBytes {
					kept := clipUTF8Block(item, availForItem)
					if len(kept) > 0 && len(kept) < len(item) {
						usedBodyBytes += itemOverhead + len(kept)
						overheadBytes += itemOverhead
						sectionStarted = true
						anySectionStarted = true
						includedItems = append(includedItems, kept)
						catManifest.IncludedItems++
						catManifest.TruncatedItems++
						catManifest.IncludedBytes += len(kept)
						catManifest.OmittedBytes += len(item) - len(kept)
						budgetExhausted = true
						continue
					}
				}
			}

			catManifest.OmittedItems++
			catManifest.OmittedBytes += len(item)
			budgetExhausted = true
		}

		catManifest.Reason = resolveCategoryReason(cat, catManifest)
		manifests = append(manifests, catManifest)
		totalIncludedBytes += catManifest.IncludedBytes

		if len(includedItems) > 0 {
			sections = append(sections, assembledSection{
				title: cat.category.SectionTitle(),
				items: includedItems,
			})
		}
	}

	var textBuilder strings.Builder
	textBuilder.Grow(totalIncludedBytes + overheadBytes)
	textBuilder.WriteString(openTag)
	for secIdx, sec := range sections {
		if secIdx == 0 {
			textBuilder.WriteString("== ")
		} else {
			textBuilder.WriteString("\n== ")
		}
		textBuilder.WriteString(sec.title)
		textBuilder.WriteString(" ==\n")
		for itemIdx, item := range sec.items {
			if itemIdx > 0 {
				textBuilder.WriteByte('\n')
			}
			textBuilder.WriteString(item)
		}
	}
	textBuilder.WriteString(closeTag)
	contextText := textBuilder.String()

	if err := verifyAssembledSnapshot(
		contextText,
		openTag,
		closeTag,
		sections,
		budget,
		totalIncludedBytes,
		overheadBytes,
	); err != nil {
		return "", nil, err
	}

	manifest := ContextOmissionManifest{
		Version:         ContextOmissionManifestVersion,
		DigestAlgorithm: ContextSnapshotDigestAlgorithm,
		CutoffAt:        cutoff.UTC().Format(time.RFC3339Nano),
		BudgetBytes:     budget,
		TotalBytes:      len(contextText),
		IncludedBytes:   totalIncludedBytes,
		OverheadBytes:   overheadBytes,
		Categories:      manifests,
		Cleaning:        cleaning,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return "", nil, &ContextUnavailableError{Stage: "marshal_manifest", Cause: err}
	}
	return contextText, json.RawMessage(manifestBytes), nil
}

// verifyAssembledSnapshot independently checks that contextText fits budget,
// satisfies len(contextText) == totalIncludedBytes + overheadBytes, matches
// the exact overhead of wrapper + headers + separators, and contains every
// included item verbatim in order.
func verifyAssembledSnapshot(
	contextText string,
	openTag string,
	closeTag string,
	sections []assembledSection,
	budget int,
	totalIncludedBytes int,
	overheadBytes int,
) error {
	if len(contextText) > budget {
		return &ContextUnavailableError{
			Stage: "assemble_verify",
			Cause: fmt.Errorf("assembled context %d bytes exceeds budget %d", len(contextText), budget),
		}
	}
	if strings.TrimSpace(contextText) == "" || len(sections) == 0 {
		return &ContextUnavailableError{
			Stage: "assemble_verify",
			Cause: errors.New("assembled context is empty"),
		}
	}
	if len(contextText) != totalIncludedBytes+overheadBytes {
		return &ContextUnavailableError{
			Stage: "assemble_verify",
			Cause: fmt.Errorf(
				"assembled context length %d != included (%d) + overhead (%d)",
				len(contextText),
				totalIncludedBytes,
				overheadBytes,
			),
		}
	}

	pos := 0
	if !strings.HasPrefix(contextText[pos:], openTag) {
		return &ContextUnavailableError{
			Stage: "assemble_verify",
			Cause: errors.New("assembled context missing opening untrusted wrapper"),
		}
	}
	pos += len(openTag)
	recomputedOverhead := len(openTag) + len(closeTag)
	recomputedIncluded := 0

	for secIdx, sec := range sections {
		header := "== " + sec.title + " ==\n"
		if secIdx > 0 {
			header = "\n== " + sec.title + " ==\n"
		}
		if !strings.HasPrefix(contextText[pos:], header) {
			return &ContextUnavailableError{
				Stage: "assemble_verify",
				Cause: fmt.Errorf("assembled context missing expected section header %q", sec.title),
			}
		}
		pos += len(header)
		recomputedOverhead += len(header)

		for itemIdx, item := range sec.items {
			if itemIdx > 0 {
				if pos >= len(contextText) || contextText[pos] != '\n' {
					return &ContextUnavailableError{
						Stage: "assemble_verify",
						Cause: fmt.Errorf("assembled context missing item separator in section %q", sec.title),
					}
				}
				pos++
				recomputedOverhead++
			}
			if !strings.HasPrefix(contextText[pos:], item) {
				return &ContextUnavailableError{
					Stage: "assemble_verify",
					Cause: fmt.Errorf("assembled context missing verbatim item %d in section %q", itemIdx, sec.title),
				}
			}
			pos += len(item)
			recomputedIncluded += len(item)
		}
	}

	if contextText[pos:] != closeTag {
		return &ContextUnavailableError{
			Stage: "assemble_verify",
			Cause: errors.New("assembled context missing closing untrusted wrapper"),
		}
	}
	if recomputedIncluded != totalIncludedBytes || recomputedOverhead != overheadBytes {
		return &ContextUnavailableError{
			Stage: "assemble_verify",
			Cause: fmt.Errorf(
				"accounting mismatch: recomputed included=%d overhead=%d vs manifest included=%d overhead=%d",
				recomputedIncluded,
				recomputedOverhead,
				totalIncludedBytes,
				overheadBytes,
			),
		}
	}
	return nil
}

func resolveCategoryReason(cat categoryCandidates, m ContextCategoryManifest) ContextOmissionReason {
	if len(cat.unavailableSources) > 0 {
		return ContextOmissionReasonSourceUnavailable
	}
	if cat.noTrace {
		return ContextOmissionReasonNoTrace
	}
	if cat.notApplicable {
		return ContextOmissionReasonNotApplicable
	}
	if m.CandidateItems == 0 {
		return ContextOmissionReasonNoData
	}
	if m.OmittedItems > 0 || m.OmittedBytes > 0 || m.TruncatedItems > 0 {
		return ContextOmissionReasonBudgetExhausted
	}
	return ContextOmissionReasonNone
}

func extractRecordTimestamp(record map[string]json.RawMessage) (time.Time, bool) {
	for _, key := range []string{"_time", "timestamp"} {
		raw, ok := record[key]
		if !ok || len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if t, parsed := parseTimestampString(s); parsed {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func extractDecodedMapTimestamp(record map[string]any) (time.Time, bool) {
	for _, key := range []string{"_time", "timestamp"} {
		val, ok := record[key]
		if !ok || val == nil {
			continue
		}
		switch v := val.(type) {
		case string:
			if t, parsed := parseTimestampString(v); parsed {
				return t, true
			}
		case json.Number:
			if t, parsed := parseMetricTimestamp(v); parsed {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func parseTimestampString(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func parseMetricTimestamp(v any) (time.Time, bool) {
	var f float64
	switch raw := v.(type) {
	case json.Number:
		parsed, err := strconv.ParseFloat(raw.String(), 64)
		if err != nil {
			return time.Time{}, false
		}
		f = parsed
	case float64:
		f = raw
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return time.Time{}, false
		}
		f = parsed
	default:
		return time.Time{}, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > maxMetricUnixTimestampSeconds {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(math.Round(f * 1000))).UTC(), true
}

func parseMetricValue(v any) (string, bool) {
	var s string
	switch raw := v.(type) {
	case string:
		s = strings.TrimSpace(raw)
	case json.Number:
		s = strings.TrimSpace(raw.String())
	case float64:
		s = strconv.FormatFloat(raw, 'g', 6, 64)
	default:
		return "", false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return "", false
	}
	if f == 0 {
		f = 0 // normalize -0 to 0
	}
	return strconv.FormatFloat(f, 'g', 6, 64), true
}

func firstNonEmptyString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		raw, ok := m[key]
		if !ok || raw == nil {
			continue
		}
		if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
