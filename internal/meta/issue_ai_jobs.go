package meta

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"entgo.io/ent/dialect"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	issueAIJobUpdateChunkSize       = 500
	issueAICreateConflictMaxRetries = 3

	// issueAIOwnerClaimAdvisoryLockNamespace is the PostgreSQL two-key advisory
	// lock namespace for per-Agent claim concurrency serialization.
	// Taken two-key advisory lock namespaces in this repository:
	//   7301: sourceMapAdvisoryLockNamespace (internal/meta/sourcemaps.go)
	//   7302: replaySegmentAdvisoryLockNamespace (internal/meta/replays.go)
	//   7303: projectSlugAdvisoryLockNamespace (internal/meta/store.go)
	//   7304: adminRoleAdvisoryLockNamespace (internal/meta/account_ops.go)
	//   7305: issueAIOwnerClaimAdvisoryLockNamespace (internal/meta/issue_ai_jobs.go)
	issueAIOwnerClaimAdvisoryLockNamespace = 7305
)

const issueAIJobSelectCols = `id, project_id, issue_id, trigger, requested_by, lifecycle_event_id,
	status, terminal_reason, context_cutoff_at, max_attempts, context_budget_bytes,
	attempts_used, prepare_failures, eligible_at, completion_notice_state,
	created_at, started_at, finished_at, updated_at`

const issueAIJobWithLeaseSelectCols = `id, project_id, issue_id, trigger, requested_by, lifecycle_event_id,
	status, terminal_reason, context_cutoff_at, max_attempts, context_budget_bytes,
	attempts_used, prepare_failures, eligible_at, completion_notice_state,
	created_at, started_at, finished_at, updated_at,
	claim_owner, claim_epoch, lease_until`

const issueAIAttemptSelectCols = `id, job_id, seq, claim_epoch, status, error_class, error_message, http_status,
	system_prompt, messages, model_params, provider, model, thinking_config,
	base_url, protocol, connect_timeout_seconds, total_timeout_seconds, max_response_bytes,
	response_content, response_reasoning, tool_calls, raw_usage,
	input_tokens, output_tokens, total_tokens, reasoning_tokens, cache_read_tokens, cache_creation_tokens,
	provider_request_id, finish_reason, parse_error, events_incomplete,
	started_at, finished_at, next_retry_at`

// issueAIJobRecord holds the full internal row (including fencing metadata)
// used exclusively inside internal/meta transactions and warning logs.
type issueAIJobRecord struct {
	job        IssueAIJob
	claimOwner *string
	claimEpoch int64
	leaseUntil *time.Time
}

type issueAIAttemptRecord struct {
	attempt    IssueAIAttempt
	claimEpoch int64
}

type issueAISettingsSnapshot struct {
	exists             bool
	enabled            bool
	maxAttempts        int
	contextBudgetBytes int
}

// lockProjectIssueAIJobsTx locks all issue_ai_jobs rows belonging to projectID
// in ascending id order on PostgreSQL so DeleteProject follows the global lock
// order (projects -> issue_ai_jobs(id ASC) -> issue_ai_attempts -> issues) and
// cannot deadlock against concurrent Issue AI settlement or sweep transactions.
func (s *Store) lockProjectIssueAIJobsTx(ctx context.Context, tx *sql.Tx, projectID int) error {
	if s.dialect != dialect.Postgres {
		return nil
	}
	rows, err := tx.QueryContext(
		ctx,
		bind(s.dialect, `SELECT id FROM issue_ai_jobs WHERE project_id = ? ORDER BY id ASC FOR UPDATE`),
		projectID,
	)
	if err != nil {
		return fmt.Errorf("lock project issue AI jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("scan locked issue AI job id: %w", err)
		}
	}
	return rows.Err()
}

// CreateAutomaticIssueAIJob durably creates or coalesces an automatic Issue AI
// analysis job for a lifecycle event in one transaction.
//
// Lock order: ai_settings (PG: FOR SHARE) -> projects (PG: FOR NO KEY UPDATE)
// -> issue_ai_jobs. Policy refusals (global disabled, project disabled, daily
// limit reached, duplicate lifecycle_event_id) are returned as typed outcomes
// with a nil error.
//
// When coalescing into an active job whose lifecycle_event_id is NULL (such as
// a manual job), this transaction stamps input.LifecycleEventID onto that job
// without changing its trigger or any other column (so a manual job stays
// manual and does not count against the daily limit). Any subsequent
// redelivery of the same lifecycle_event_id — whether while the job is still
// active or after it reaches a terminal state — returns
// IssueAICreateOutcomeDuplicateLifecycleEvent. If the active job already
// carries a different lifecycle_event_id, it coalesces without overwriting it;
// deduplicating multiple distinct lifecycle events onto a single job is not
// possible without a schema change (in production only new_issue events reach
// this operation).
func (s *Store) CreateAutomaticIssueAIJob(
	ctx context.Context,
	input CreateAutomaticIssueAIJobInput,
) (res CreateIssueAIJobResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "CreateAutomaticIssueAIJob", 0, retErr)
	}()
	if input.ProjectID <= 0 || input.IssueID <= 0 ||
		input.LifecycleEventID <= 0 || input.LifecycleEventID > math.MaxInt32 {
		return CreateIssueAIJobResult{}, fmt.Errorf(
			"%w: project_id, issue_id, and lifecycle_event_id must be positive 32-bit integers",
			ErrIssueAIInvalidInput,
		)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CreateIssueAIJobResult{}, fmt.Errorf("begin create automatic issue AI job: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	settings, err := s.lockAISettingsForCreateTx(ctx, tx)
	if err != nil {
		return CreateIssueAIJobResult{}, err
	}
	if !settings.exists || !settings.enabled {
		return CreateIssueAIJobResult{Outcome: IssueAICreateOutcomeDisabled}, nil
	}

	if err := s.lockProjectForIssueAICreateTx(ctx, tx, input.ProjectID); err != nil {
		return CreateIssueAIJobResult{}, err
	}

	var autoEnabled bool
	var dailyLimit int64
	cfgErr := tx.QueryRowContext(
		ctx,
		bind(
			s.dialect,
			`SELECT automatic_issue_analysis_enabled, automatic_daily_limit FROM project_ai_configs WHERE project_id = ?`,
		),
		input.ProjectID,
	).Scan(&autoEnabled, &dailyLimit)
	if errors.Is(cfgErr, sql.ErrNoRows) {
		return CreateIssueAIJobResult{Outcome: IssueAICreateOutcomeProjectDisabled}, nil
	}
	if cfgErr != nil {
		return CreateIssueAIJobResult{}, fmt.Errorf("read project AI config: %w", cfgErr)
	}
	if !autoEnabled {
		return CreateIssueAIJobResult{Outcome: IssueAICreateOutcomeProjectDisabled}, nil
	}

	existingByLC, foundLC, err := s.findIssueAIJobByLifecycleEventTx(ctx, tx, input.LifecycleEventID)
	if err != nil {
		return CreateIssueAIJobResult{}, err
	}
	if foundLC {
		return CreateIssueAIJobResult{
			Outcome: IssueAICreateOutcomeDuplicateLifecycleEvent,
			Job:     existingByLC,
		}, nil
	}

	if err := s.ensureIssueExistsInProjectTx(ctx, tx, input.ProjectID, input.IssueID); err != nil {
		return CreateIssueAIJobResult{}, err
	}

	windowExpr, windowArg := s.alertLeaseExpiry(-IssueAIDailyLimitWindow)
	for range issueAICreateConflictMaxRetries {
		active, foundActive, err := s.findActiveIssueAIJobTx(ctx, tx, input.IssueID)
		if err != nil {
			return CreateIssueAIJobResult{}, err
		}
		if foundActive {
			if active.LifecycleEventID != nil {
				if *active.LifecycleEventID == input.LifecycleEventID {
					return CreateIssueAIJobResult{
						Outcome: IssueAICreateOutcomeDuplicateLifecycleEvent,
						Job:     active,
					}, nil
				}
				return CreateIssueAIJobResult{
					Outcome:   IssueAICreateOutcomeCoalesced,
					Job:       active,
					Coalesced: true,
				}, nil
			}

			stamped, stampErr := scanIssueAIJob(
				tx.QueryRowContext(
					ctx,
					bind(
						s.dialect,
						`UPDATE issue_ai_jobs
						SET lifecycle_event_id = ?
						WHERE id = ?
						  AND status IN ('pending', 'running')
						  AND lifecycle_event_id IS NULL
						RETURNING `+issueAIJobSelectCols,
					),
					input.LifecycleEventID,
					active.ID,
				),
			)
			if errors.Is(stampErr, sql.ErrNoRows) {
				// Active job became terminal or gained a lifecycle_event_id
				// between lookup and update; re-evaluate within the bounded loop.
				continue
			}
			if stampErr != nil {
				return CreateIssueAIJobResult{}, fmt.Errorf(
					"stamp lifecycle_event_id on active issue AI job %d: %w",
					active.ID,
					stampErr,
				)
			}
			if err := tx.Commit(); err != nil {
				return CreateIssueAIJobResult{}, fmt.Errorf("commit coalesced automatic issue AI job: %w", err)
			}
			return CreateIssueAIJobResult{
				Outcome:   IssueAICreateOutcomeCoalesced,
				Job:       stamped,
				Coalesced: true,
			}, nil
		}

		var recentCount int64
		countQuery := `SELECT COUNT(*) FROM issue_ai_jobs
			WHERE project_id = ? AND trigger = ? AND created_at > ` + windowExpr
		if err := tx.QueryRowContext(
			ctx,
			s.alertClockSQL(countQuery),
			input.ProjectID,
			string(IssueAIJobTriggerAutomatic),
			windowArg,
		).Scan(&recentCount); err != nil {
			return CreateIssueAIJobResult{}, fmt.Errorf("count recent automatic issue AI jobs: %w", err)
		}
		if recentCount >= dailyLimit {
			return CreateIssueAIJobResult{Outcome: IssueAICreateOutcomeDailyLimitReached}, nil
		}

		lifecycleID := input.LifecycleEventID
		created, inserted, err := s.insertPendingIssueAIJobTx(
			ctx,
			tx,
			input.ProjectID,
			input.IssueID,
			IssueAIJobTriggerAutomatic,
			nil,
			&lifecycleID,
			settings.maxAttempts,
			settings.contextBudgetBytes,
		)
		if err != nil {
			return CreateIssueAIJobResult{}, err
		}
		if inserted {
			if err := tx.Commit(); err != nil {
				return CreateIssueAIJobResult{}, fmt.Errorf("commit automatic issue AI job: %w", err)
			}
			return CreateIssueAIJobResult{
				Outcome:   IssueAICreateOutcomeCreated,
				Job:       created,
				Coalesced: false,
			}, nil
		}

		// ON CONFLICT DO NOTHING hit either lifecycle_event_id or active issue unique index.
		existingByLC, foundLC, err := s.findIssueAIJobByLifecycleEventTx(ctx, tx, input.LifecycleEventID)
		if err != nil {
			return CreateIssueAIJobResult{}, err
		}
		if foundLC {
			return CreateIssueAIJobResult{
				Outcome: IssueAICreateOutcomeDuplicateLifecycleEvent,
				Job:     existingByLC,
			}, nil
		}
	}

	return CreateIssueAIJobResult{}, errors.New("concurrent conflict creating automatic issue AI job")
}

// CreateManualIssueAIJob durably creates or coalesces a manual Issue AI
// analysis job and records its idempotency key in one transaction.
//
// Lock order: ai_settings (PG: FOR SHARE) -> projects (PG: FOR NO KEY UPDATE)
// -> issue_ai_job_requests / issue_ai_jobs.
func (s *Store) CreateManualIssueAIJob(
	ctx context.Context,
	input CreateManualIssueAIJobInput,
) (res CreateIssueAIJobResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "CreateManualIssueAIJob", 0, retErr)
	}()
	if input.ProjectID <= 0 || input.IssueID <= 0 {
		return CreateIssueAIJobResult{}, fmt.Errorf(
			"%w: project_id and issue_id must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if strings.TrimSpace(input.Actor) == "" || len(input.Actor) > IssueAIMaxActorBytes {
		return CreateIssueAIJobResult{}, fmt.Errorf(
			"%w: actor is required and must be at most %d bytes",
			ErrIssueAIInvalidInput,
			IssueAIMaxActorBytes,
		)
	}
	if strings.TrimSpace(input.IdempotencyKey) == "" || len(input.IdempotencyKey) > IssueAIMaxIdempotencyKeyBytes {
		return CreateIssueAIJobResult{}, fmt.Errorf(
			"%w: idempotency_key is required and must be at most %d bytes",
			ErrIssueAIInvalidInput,
			IssueAIMaxIdempotencyKeyBytes,
		)
	}
	if err := validateIssueAIText(input.Actor); err != nil {
		return CreateIssueAIJobResult{}, err
	}
	if err := validateIssueAIText(input.IdempotencyKey); err != nil {
		return CreateIssueAIJobResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CreateIssueAIJobResult{}, fmt.Errorf("begin create manual issue AI job: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	settings, err := s.lockAISettingsForCreateTx(ctx, tx)
	if err != nil {
		return CreateIssueAIJobResult{}, err
	}
	if err := s.lockProjectForIssueAICreateTx(ctx, tx, input.ProjectID); err != nil {
		return CreateIssueAIJobResult{}, err
	}

	// Check existing idempotency key under the project lock first so replays of
	// an accepted request remain idempotent and cross-issue reuse always maps to
	// ErrIssueAIIdempotencyKeyConflict (HTTP 409).
	if replay, found, err := s.lookupManualRequestTx(ctx, tx, input); err != nil {
		return CreateIssueAIJobResult{}, err
	} else if found {
		return replay, nil
	}

	if !settings.exists || !settings.enabled {
		return CreateIssueAIJobResult{Outcome: IssueAICreateOutcomeDisabled}, nil
	}

	if err := s.ensureIssueExistsInProjectTx(ctx, tx, input.ProjectID, input.IssueID); err != nil {
		return CreateIssueAIJobResult{}, err
	}

	actor := input.Actor
	var targetJob IssueAIJob
	var coalesced bool
	var resolved bool
	for range issueAICreateConflictMaxRetries {
		active, foundActive, err := s.findActiveIssueAIJobTx(ctx, tx, input.IssueID)
		if err != nil {
			return CreateIssueAIJobResult{}, err
		}
		if foundActive {
			targetJob = active
			coalesced = true
			resolved = true
			break
		}

		created, inserted, err := s.insertPendingIssueAIJobTx(
			ctx,
			tx,
			input.ProjectID,
			input.IssueID,
			IssueAIJobTriggerManual,
			&actor,
			nil,
			settings.maxAttempts,
			settings.contextBudgetBytes,
		)
		if err != nil {
			return CreateIssueAIJobResult{}, err
		}
		if inserted {
			targetJob = created
			coalesced = false
			resolved = true
			break
		}
	}
	if !resolved {
		return CreateIssueAIJobResult{}, errors.New("concurrent conflict creating manual issue AI job")
	}

	var reqID int
	reqErr := tx.QueryRowContext(
		ctx,
		s.alertClockSQL(`INSERT INTO issue_ai_job_requests(
			project_id, actor, idempotency_key, issue_id, job_id, coalesced, created_at
		) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(project_id, actor, idempotency_key) DO NOTHING
		RETURNING id`),
		input.ProjectID,
		input.Actor,
		input.IdempotencyKey,
		input.IssueID,
		targetJob.ID,
		coalesced,
	).Scan(&reqID)
	if errors.Is(reqErr, sql.ErrNoRows) {
		replay, found, lookupErr := s.lookupManualRequestTx(ctx, tx, input)
		if lookupErr != nil {
			return CreateIssueAIJobResult{}, lookupErr
		}
		if found {
			return replay, nil
		}
		return CreateIssueAIJobResult{}, errors.New("manual issue AI idempotency conflict without stored request")
	}
	if reqErr != nil {
		if isForeignKeyViolation(reqErr) {
			return CreateIssueAIJobResult{}, &NotFoundError{Label: "issue"}
		}
		return CreateIssueAIJobResult{}, fmt.Errorf("record manual issue AI job request: %w", reqErr)
	}

	if err := tx.Commit(); err != nil {
		return CreateIssueAIJobResult{}, fmt.Errorf("commit manual issue AI job: %w", err)
	}
	outcome := IssueAICreateOutcomeCreated
	if coalesced {
		outcome = IssueAICreateOutcomeCoalesced
	}
	return CreateIssueAIJobResult{
		Outcome:   outcome,
		Job:       targetJob,
		Coalesced: coalesced,
	}, nil
}

// ClaimIssueAIJobs atomically settles encountered expired running jobs and
// stale (>24h) pending jobs according to the platform sweep rules, checks the
// global AI switch inside the transaction, enforces the per-Agent concurrency
// cap, and claims up to Limit due pending jobs in (eligible_at, created_at, id)
// order on the database clock.
//
// Note: settling expired running jobs and terminating stale pending jobs is an
// explicit, documented part of the Claim transaction (ADR 0019 item 5).
func (s *Store) ClaimIssueAIJobs(
	ctx context.Context,
	input ClaimIssueAIJobsInput,
) (res ClaimIssueAIJobsResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "ClaimIssueAIJobs", 0, retErr)
	}()
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return ClaimIssueAIJobsResult{}, err
	}
	if input.Limit <= 0 || input.Limit > math.MaxInt32 ||
		input.LeaseDuration <= 0 ||
		input.MaxInFlightPerOwner <= 0 || input.MaxInFlightPerOwner > math.MaxInt32 {
		return ClaimIssueAIJobsResult{}, fmt.Errorf(
			"%w: limit, lease_duration, and max_in_flight_per_owner must be positive and within bounds",
			ErrIssueAIInvalidInput,
		)
	}
	sweepInput := SweepIssueAIJobsInput{
		BatchSize:                input.SweepLimit,
		LeaseLostRetryDelay:      input.LeaseLostRetryDelay,
		PrepareFailureRetryDelay: input.PrepareFailureRetryDelay,
		LeaseLostBackoff:         input.LeaseLostBackoff,
		PrepareFailureBackoff:    input.PrepareFailureBackoff,
	}
	if err := validateSweepInput(&sweepInput); err != nil {
		return ClaimIssueAIJobsResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ClaimIssueAIJobsResult{}, fmt.Errorf("begin claim issue AI jobs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect != dialect.Postgres {
		if _, err := tx.ExecContext(ctx, `UPDATE ai_settings SET updated_at = updated_at WHERE id = 1`); err != nil {
			return ClaimIssueAIJobsResult{}, fmt.Errorf("upgrade SQLite claim transaction: %w", err)
		}
	}

	enabled, err := s.readAISettingsEnabledTx(ctx, tx)
	if err != nil {
		return ClaimIssueAIJobsResult{}, err
	}
	if !enabled {
		return ClaimIssueAIJobsResult{
			LeaseDuration: input.LeaseDuration,
			AIDisabled:    true,
		}, nil
	}

	if s.dialect == dialect.Postgres {
		if _, err := tx.ExecContext(
			ctx,
			`SELECT pg_advisory_xact_lock($1, $2)`,
			issueAIOwnerClaimAdvisoryLockNamespace,
			hashIssueAIOwner(input.Owner),
		); err != nil {
			return ClaimIssueAIJobsResult{}, fmt.Errorf("lock issue AI agent claim slot: %w", err)
		}
	}

	swept, err := s.sweepIssueAIJobsTx(ctx, tx, sweepInput)
	if err != nil {
		return ClaimIssueAIJobsResult{}, err
	}

	var currentHeld int
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT COUNT(*) FROM issue_ai_jobs WHERE status = ? AND claim_owner = ?`),
		string(IssueAIJobStatusRunning),
		input.Owner,
	).Scan(&currentHeld); err != nil {
		return ClaimIssueAIJobsResult{}, fmt.Errorf("count agent held issue AI jobs: %w", err)
	}
	remaining := input.MaxInFlightPerOwner - currentHeld
	if remaining <= 0 {
		if err := tx.Commit(); err != nil {
			return ClaimIssueAIJobsResult{}, fmt.Errorf("commit claim sweep without new claims: %w", err)
		}
		return ClaimIssueAIJobsResult{
			LeaseDuration: input.LeaseDuration,
			Swept:         swept,
		}, nil
	}
	effectiveLimit := min(input.Limit, remaining)

	orderedIDs, err := s.selectClaimableIssueAIJobIDsTx(ctx, tx, effectiveLimit)
	if err != nil {
		return ClaimIssueAIJobsResult{}, err
	}

	if len(orderedIDs) == 0 {
		if err := tx.Commit(); err != nil {
			return ClaimIssueAIJobsResult{}, fmt.Errorf("commit empty issue AI claim: %w", err)
		}
		return ClaimIssueAIJobsResult{
			LeaseDuration: input.LeaseDuration,
			Swept:         swept,
		}, nil
	}

	// Update in ascending id order while preserving the exact FIFO order
	// (eligible_at, created_at, id) in the returned slice.
	sortedIDs := slices.Clone(orderedIDs)
	slices.Sort(sortedIDs)

	pendingCutoffExpr, pendingCutoffArg := s.alertLeaseExpiry(-IssueAIPendingMaxWait)

	leaseExpr, leaseArg := s.alertLeaseExpiry(input.LeaseDuration)
	updateQuery := s.alertClockSQL(`UPDATE issue_ai_jobs
		SET status = ?,
		    claim_owner = ?,
		    claim_epoch = claim_epoch + 1,
		    lease_until = ` + leaseExpr + `,
		    started_at = COALESCE(started_at, CURRENT_TIMESTAMP),
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = ?
		  AND status = ?
		  AND eligible_at <= CURRENT_TIMESTAMP
		  AND eligible_at >= ` + pendingCutoffExpr + `
		  AND EXISTS (SELECT 1 FROM ai_settings WHERE id = 1 AND enabled = TRUE)
		RETURNING ` + issueAIJobWithLeaseSelectCols)

	claimedByID := make(map[int]IssueAIJobClaim, len(sortedIDs))
	for _, id := range sortedIDs {
		rec, scanErr := scanIssueAIJobWithLease(
			tx.QueryRowContext(
				ctx,
				updateQuery,
				string(IssueAIJobStatusRunning),
				input.Owner,
				leaseArg,
				id,
				string(IssueAIJobStatusPending),
				pendingCutoffArg,
			),
		)
		if errors.Is(scanErr, sql.ErrNoRows) {
			continue
		}
		if scanErr != nil {
			return ClaimIssueAIJobsResult{}, fmt.Errorf("claim issue AI job %d: %w", id, scanErr)
		}
		if rec.claimOwner == nil || rec.leaseUntil == nil {
			return ClaimIssueAIJobsResult{}, fmt.Errorf("claimed issue AI job %d missing lease fields", id)
		}
		claimedByID[id] = IssueAIJobClaim{
			Job:        rec.job,
			ClaimOwner: *rec.claimOwner,
			ClaimEpoch: rec.claimEpoch,
			LeaseUntil: *rec.leaseUntil,
		}
	}

	claims := make([]IssueAIJobClaim, 0, len(claimedByID))
	for _, id := range orderedIDs {
		if claim, ok := claimedByID[id]; ok {
			claims = append(claims, claim)
		}
	}

	aiDisabled := false
	if len(claims) == 0 && len(orderedIDs) > 0 {
		enabledNow, checkErr := s.readAISettingsEnabledTx(ctx, tx)
		if checkErr != nil {
			return ClaimIssueAIJobsResult{}, checkErr
		}
		aiDisabled = !enabledNow
	}

	if err := tx.Commit(); err != nil {
		return ClaimIssueAIJobsResult{}, fmt.Errorf("commit claim issue AI jobs: %w", err)
	}
	return ClaimIssueAIJobsResult{
		Claims:        claims,
		LeaseDuration: input.LeaseDuration,
		AIDisabled:    aiDisabled,
		Swept:         swept,
	}, nil
}

// SaveIssueAIContextSnapshot persists the immutable context snapshot for a
// running job under the fencing condition (status='running' AND claim_epoch=?
// AND claim_owner=?). If a snapshot already exists for the job, the existing
// snapshot is returned unchanged (whole-or-absent reuse across retries).
func (s *Store) SaveIssueAIContextSnapshot(
	ctx context.Context,
	input SaveIssueAIContextSnapshotInput,
) (res SaveIssueAIContextSnapshotResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "SaveIssueAIContextSnapshot", input.JobID, retErr)
	}()
	if input.JobID <= 0 || input.ClaimEpoch <= 0 {
		return SaveIssueAIContextSnapshotResult{}, fmt.Errorf(
			"%w: job_id and claim_epoch must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return SaveIssueAIContextSnapshotResult{}, err
	}
	if err := validateIssueAIContextSnapshotInput(input.Snapshot); err != nil {
		return SaveIssueAIContextSnapshotResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SaveIssueAIContextSnapshotResult{}, fmt.Errorf("begin save issue AI context snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, input.JobID)
	if err != nil {
		return SaveIssueAIContextSnapshotResult{}, err
	}
	if !found {
		slog.WarnContext(ctx, "issue AI save context snapshot rejected: job not found",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return SaveIssueAIContextSnapshotResult{Outcome: IssueAIFenceOutcomeStaleEpoch}, nil
	}
	if rec.job.Status == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI save context snapshot rejected: job cancelled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return SaveIssueAIContextSnapshotResult{Outcome: IssueAIFenceOutcomeCancelled, Job: rec.job}, nil
	}
	if !rec.matchesFence(input.Owner, input.ClaimEpoch) {
		slog.WarnContext(ctx, "issue AI save context snapshot rejected: stale fence",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "stale_fence")
		return SaveIssueAIContextSnapshotResult{Outcome: IssueAIFenceOutcomeStaleEpoch, Job: rec.job}, nil
	}

	enabled, err := s.readAISettingsEnabledTx(ctx, tx)
	if err != nil {
		return SaveIssueAIContextSnapshotResult{}, err
	}
	if !enabled {
		slog.WarnContext(ctx, "issue AI save context snapshot rejected: global AI disabled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "ai_disabled")
		return SaveIssueAIContextSnapshotResult{Outcome: IssueAIFenceOutcomeAIDisabled, Job: rec.job}, nil
	}

	snap, created, err := s.upsertIssueAIContextSnapshotTx(ctx, tx, input.JobID, input.Snapshot)
	if err != nil {
		return SaveIssueAIContextSnapshotResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SaveIssueAIContextSnapshotResult{}, fmt.Errorf("commit issue AI context snapshot: %w", err)
	}
	return SaveIssueAIContextSnapshotResult{
		Outcome:  IssueAIFenceOutcomeOK,
		Snapshot: snap,
		Created:  created,
		Job:      rec.job,
	}, nil
}

// StartIssueAIAttempt creates the durable attempt for (job_id, claim_epoch)
// under the fencing condition and increments attempts_used once, optionally
// persisting the job's immutable context snapshot atomically in the same
// transaction. Replaying StartIssueAIAttempt in the same claim epoch returns
// the existing attempt unchanged without consuming additional budget.
//
// Starting a new attempt requires a context snapshot: the caller saves or
// reads the snapshot first (SaveIssueAIContextSnapshot /
// GetIssueAIContextSnapshot), builds its messages from that stored snapshot,
// and then starts the attempt passing either no snapshot (nil) or the
// identical one (matching context_text and digest). If no snapshot is stored
// yet and input.Snapshot is provided, it is persisted atomically with the
// attempt; if neither exists, no attempt is created and ErrIssueAIInvalidInput
// is returned. If a snapshot is already stored and a non-nil input.Snapshot
// differs in context_text or digest, no attempt is created, nothing is
// modified, a warning is logged, and ErrIssueAIContextSnapshotMismatch is
// returned.
func (s *Store) StartIssueAIAttempt(
	ctx context.Context,
	input StartIssueAIAttemptInput,
) (res StartIssueAIAttemptResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "StartIssueAIAttempt", input.JobID, retErr)
	}()
	if input.JobID <= 0 || input.ClaimEpoch <= 0 {
		return StartIssueAIAttemptResult{}, fmt.Errorf(
			"%w: job_id and claim_epoch must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return StartIssueAIAttemptResult{}, err
	}
	if err := validateIssueAIAttemptInvocationInput(input.Invocation); err != nil {
		return StartIssueAIAttemptResult{}, err
	}
	if input.Snapshot != nil {
		if err := validateIssueAIContextSnapshotInput(*input.Snapshot); err != nil {
			return StartIssueAIAttemptResult{}, err
		}
	}
	budgetReason := input.BudgetExhaustedReason
	if strings.TrimSpace(budgetReason) == "" {
		return StartIssueAIAttemptResult{}, fmt.Errorf(
			"%w: budget_exhausted_reason is required",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIText(budgetReason); err != nil {
		return StartIssueAIAttemptResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return StartIssueAIAttemptResult{}, fmt.Errorf("begin start issue AI attempt: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, input.JobID)
	if err != nil {
		return StartIssueAIAttemptResult{}, err
	}
	if !found {
		slog.WarnContext(ctx, "issue AI start attempt rejected: job not found",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return StartIssueAIAttemptResult{Outcome: IssueAIStartAttemptStaleEpoch}, nil
	}
	if rec.job.Status == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI start attempt rejected: job cancelled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return StartIssueAIAttemptResult{Outcome: IssueAIStartAttemptCancelled, Job: rec.job}, nil
	}
	if !rec.matchesFence(input.Owner, input.ClaimEpoch) {
		slog.WarnContext(ctx, "issue AI start attempt rejected: stale fence",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "stale_fence")
		return StartIssueAIAttemptResult{Outcome: IssueAIStartAttemptStaleEpoch, Job: rec.job}, nil
	}

	enabled, err := s.readAISettingsEnabledTx(ctx, tx)
	if err != nil {
		return StartIssueAIAttemptResult{}, err
	}
	if !enabled {
		slog.WarnContext(ctx, "issue AI start attempt rejected: global AI disabled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "ai_disabled")
		return StartIssueAIAttemptResult{Outcome: IssueAIStartAttemptAIDisabled, Job: rec.job}, nil
	}

	// Idempotent replay check MUST precede the budget check so a replay when
	// attempts_used == max_attempts returns the existing attempt rather than
	// falsely reporting budget exhaustion.
	existingAtt, foundAtt, err := s.findIssueAIAttemptByEpochTx(ctx, tx, input.JobID, input.ClaimEpoch)
	if err != nil {
		return StartIssueAIAttemptResult{}, err
	}
	if foundAtt {
		snapPtr, snapErr := s.loadOptionalSnapshotTx(ctx, tx, input.JobID)
		if snapErr != nil {
			return StartIssueAIAttemptResult{}, snapErr
		}
		if err := tx.Commit(); err != nil {
			return StartIssueAIAttemptResult{}, fmt.Errorf("commit replayed issue AI attempt: %w", err)
		}
		return StartIssueAIAttemptResult{
			Outcome:  IssueAIStartAttemptReplayed,
			Job:      rec.job,
			Attempt:  existingAtt.attempt,
			Snapshot: snapPtr,
		}, nil
	}

	if rec.job.AttemptsUsed >= rec.job.MaxAttempts {
		slog.WarnContext(ctx, "issue AI start attempt rejected: budget exhausted",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"attempts_used", rec.job.AttemptsUsed, "max_attempts", rec.job.MaxAttempts,
			"reason", "budget_exhausted")
		terminated, termErr := scanIssueAIJobWithLease(
			tx.QueryRowContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    terminal_reason = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    finished_at = CURRENT_TIMESTAMP,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
					RETURNING `+issueAIJobWithLeaseSelectCols),
				string(IssueAIJobStatusFailed),
				budgetReason,
				input.JobID,
				string(IssueAIJobStatusRunning),
				input.ClaimEpoch,
				input.Owner,
			),
		)
		if termErr != nil {
			return StartIssueAIAttemptResult{}, fmt.Errorf("terminate budget-exhausted issue AI job: %w", termErr)
		}
		if err := tx.Commit(); err != nil {
			return StartIssueAIAttemptResult{}, fmt.Errorf("commit budget-exhausted issue AI job: %w", err)
		}
		return StartIssueAIAttemptResult{
			Outcome: IssueAIStartAttemptBudgetExhausted,
			Job:     terminated.job,
		}, nil
	}

	var snapPtr *IssueAIContextSnapshot
	if input.Snapshot != nil {
		snap, created, snapErr := s.upsertIssueAIContextSnapshotTx(ctx, tx, input.JobID, *input.Snapshot)
		if snapErr != nil {
			return StartIssueAIAttemptResult{}, snapErr
		}
		if !created && (snap.ContextText != input.Snapshot.ContextText || snap.Digest != input.Snapshot.Digest) {
			slog.WarnContext(ctx, "issue AI start attempt rejected: context snapshot mismatch",
				"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
				"reason", "context_snapshot_mismatch")
			return StartIssueAIAttemptResult{}, fmt.Errorf(
				"%w: stored snapshot for job %d differs from input snapshot",
				ErrIssueAIContextSnapshotMismatch,
				input.JobID,
			)
		}
		snapPtr = &snap
	} else {
		var snapErr error
		snapPtr, snapErr = s.loadOptionalSnapshotTx(ctx, tx, input.JobID)
		if snapErr != nil {
			return StartIssueAIAttemptResult{}, snapErr
		}
		if snapPtr == nil {
			return StartIssueAIAttemptResult{}, fmt.Errorf(
				"%w: context snapshot must exist or be provided when starting an attempt",
				ErrIssueAIInvalidInput,
			)
		}
	}

	// Update job first under the fencing condition (ADR 0019 item 6).
	updatedJobRec, err := scanIssueAIJobWithLease(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`UPDATE issue_ai_jobs
				SET attempts_used = attempts_used + 1,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
				  AND attempts_used < max_attempts
				RETURNING `+issueAIJobWithLeaseSelectCols),
			input.JobID,
			string(IssueAIJobStatusRunning),
			input.ClaimEpoch,
			input.Owner,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		slog.WarnContext(ctx, "issue AI start attempt rejected on conditional update",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "conditional_update_zero_rows")
		return StartIssueAIAttemptResult{Outcome: IssueAIStartAttemptStaleEpoch, Job: rec.job}, nil
	}
	if err != nil {
		return StartIssueAIAttemptResult{}, fmt.Errorf("increment issue AI job attempts_used: %w", err)
	}

	var nextSeq int
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT COALESCE(MAX(seq), 0) + 1 FROM issue_ai_attempts WHERE job_id = ?`),
		input.JobID,
	).Scan(&nextSeq); err != nil {
		return StartIssueAIAttemptResult{}, fmt.Errorf("compute next attempt seq: %w", err)
	}

	var thinkingArg any
	if len(input.Invocation.ThinkingConfig) > 0 {
		thinkingArg = string(input.Invocation.ThinkingConfig)
	}
	createdAtt, err := scanIssueAIAttemptRecord(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`INSERT INTO issue_ai_attempts(
				job_id, seq, claim_epoch, status,
				system_prompt, messages, model_params, provider, model, thinking_config,
				base_url, protocol, connect_timeout_seconds, total_timeout_seconds, max_response_bytes,
				events_incomplete, started_at
			) VALUES (
				?, ?, ?, ?,
				?, ?, ?, ?, ?, ?,
				?, ?, ?, ?, ?,
				FALSE, CURRENT_TIMESTAMP
			) RETURNING `+issueAIAttemptSelectCols),
			input.JobID,
			nextSeq,
			input.ClaimEpoch,
			string(IssueAIAttemptStatusRunning),
			input.Invocation.SystemPrompt,
			string(input.Invocation.Messages),
			string(input.Invocation.ModelParams),
			input.Invocation.Provider,
			input.Invocation.Model,
			thinkingArg,
			input.Invocation.BaseURL,
			input.Invocation.Protocol,
			input.Invocation.ConnectTimeoutSeconds,
			input.Invocation.TotalTimeoutSeconds,
			input.Invocation.MaxResponseBytes,
		),
	)
	if err != nil {
		return StartIssueAIAttemptResult{}, fmt.Errorf("insert issue AI attempt: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return StartIssueAIAttemptResult{}, fmt.Errorf("commit start issue AI attempt: %w", err)
	}
	return StartIssueAIAttemptResult{
		Outcome:  IssueAIStartAttemptStarted,
		Job:      updatedJobRec.job,
		Attempt:  createdAtt.attempt,
		Snapshot: snapPtr,
	}, nil
}

// RecordIssueAIPrepareFailure records a pre-attempt context preparation failure
// under the fencing condition. It increments prepare_failures without consuming
// attempt budget, postpones eligible_at by RetryDelay on the database clock,
// and terminates the job as failed/context_unavailable on the 10th failure.
func (s *Store) RecordIssueAIPrepareFailure(
	ctx context.Context,
	input RecordIssueAIPrepareFailureInput,
) (res RecordIssueAIPrepareFailureResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "RecordIssueAIPrepareFailure", input.JobID, retErr)
	}()
	if input.JobID <= 0 || input.ClaimEpoch <= 0 || input.RetryDelay <= 0 {
		return RecordIssueAIPrepareFailureResult{}, fmt.Errorf(
			"%w: job_id, claim_epoch, and retry_delay must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return RecordIssueAIPrepareFailureResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RecordIssueAIPrepareFailureResult{}, fmt.Errorf("begin record prepare failure: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, input.JobID)
	if err != nil {
		return RecordIssueAIPrepareFailureResult{}, err
	}
	if !found {
		slog.WarnContext(ctx, "issue AI prepare failure rejected: job not found",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return RecordIssueAIPrepareFailureResult{Outcome: IssueAIPrepareFailureStaleEpoch}, nil
	}
	if rec.job.Status == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI prepare failure rejected: job cancelled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return RecordIssueAIPrepareFailureResult{Outcome: IssueAIPrepareFailureCancelled, Job: rec.job}, nil
	}
	if !rec.matchesFence(input.Owner, input.ClaimEpoch) {
		slog.WarnContext(ctx, "issue AI prepare failure rejected: stale fence",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "stale_fence")
		return RecordIssueAIPrepareFailureResult{Outcome: IssueAIPrepareFailureStaleEpoch, Job: rec.job}, nil
	}

	var attemptCount int
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ? AND claim_epoch = ?`),
		input.JobID,
		input.ClaimEpoch,
	).Scan(&attemptCount); err != nil {
		return RecordIssueAIPrepareFailureResult{}, fmt.Errorf("check started attempt before prepare failure: %w", err)
	}
	if attemptCount > 0 {
		slog.WarnContext(ctx, "issue AI prepare failure rejected: attempt already started",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "attempt_already_started")
		return RecordIssueAIPrepareFailureResult{
			Outcome: IssueAIPrepareFailureAttemptAlreadyStarted,
			Job:     rec.job,
		}, nil
	}

	nextFailures := rec.job.PrepareFailures + 1
	var updated issueAIJobRecord
	var outcome IssueAIPrepareFailureOutcome
	if nextFailures >= IssueAIMaxPrepareFailures {
		updated, err = scanIssueAIJobWithLease(
			tx.QueryRowContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    terminal_reason = ?,
					    prepare_failures = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    finished_at = CURRENT_TIMESTAMP,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
					RETURNING `+issueAIJobWithLeaseSelectCols),
				string(IssueAIJobStatusFailed),
				IssueAITerminalReasonContextUnavailable,
				nextFailures,
				input.JobID,
				string(IssueAIJobStatusRunning),
				input.ClaimEpoch,
				input.Owner,
			),
		)
		outcome = IssueAIPrepareFailureTerminated
	} else {
		eligibleExpr, eligibleArg := s.alertLeaseExpiry(input.RetryDelay)
		updated, err = scanIssueAIJobWithLease(
			tx.QueryRowContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    prepare_failures = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    eligible_at = `+eligibleExpr+`,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
					RETURNING `+issueAIJobWithLeaseSelectCols),
				string(IssueAIJobStatusPending),
				nextFailures,
				eligibleArg,
				input.JobID,
				string(IssueAIJobStatusRunning),
				input.ClaimEpoch,
				input.Owner,
			),
		)
		outcome = IssueAIPrepareFailureRequeued
	}
	if err != nil {
		return RecordIssueAIPrepareFailureResult{}, fmt.Errorf("update issue AI job prepare failure: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return RecordIssueAIPrepareFailureResult{}, fmt.Errorf("commit issue AI prepare failure: %w", err)
	}
	return RecordIssueAIPrepareFailureResult{
		Outcome: outcome,
		Job:     updated.job,
	}, nil
}

// AppendIssueAIAttemptEvents appends a batch of 1-based stream events for an
// unsettled attempt under the fencing condition. Re-sending an already
// committed (attempt_id, seq) is a no-op (idempotent).
func (s *Store) AppendIssueAIAttemptEvents(
	ctx context.Context,
	input AppendIssueAIAttemptEventsInput,
) (res AppendIssueAIAttemptEventsResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "AppendIssueAIAttemptEvents", input.JobID, retErr)
	}()
	if input.JobID <= 0 || input.AttemptID <= 0 || input.ClaimEpoch <= 0 {
		return AppendIssueAIAttemptEventsResult{}, fmt.Errorf(
			"%w: job_id, attempt_id, and claim_epoch must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return AppendIssueAIAttemptEventsResult{}, err
	}
	for _, ev := range input.Events {
		if ev.Seq < 1 || ev.Seq > math.MaxInt32 {
			return AppendIssueAIAttemptEventsResult{}, fmt.Errorf(
				"%w: stream event seq must be between 1 and %d",
				ErrIssueAIInvalidInput,
				math.MaxInt32,
			)
		}
		if ev.Kind != IssueAIAttemptEventKindReasoning && ev.Kind != IssueAIAttemptEventKindContent {
			return AppendIssueAIAttemptEventsResult{}, fmt.Errorf(
				"%w: unsupported stream event kind %q",
				ErrIssueAIInvalidInput,
				ev.Kind,
			)
		}
		if err := validateIssueAIText(ev.Data); err != nil {
			return AppendIssueAIAttemptEventsResult{}, err
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AppendIssueAIAttemptEventsResult{}, fmt.Errorf("begin append attempt events: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, input.JobID)
	if err != nil {
		return AppendIssueAIAttemptEventsResult{}, err
	}
	if !found {
		slog.WarnContext(ctx, "issue AI append events rejected: job not found",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsStaleEpoch}, nil
	}
	if rec.job.Status == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI append events rejected: job cancelled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsCancelled}, nil
	}
	if !rec.matchesFence(input.Owner, input.ClaimEpoch) {
		slog.WarnContext(ctx, "issue AI append events rejected: stale fence",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "stale_fence")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsStaleEpoch}, nil
	}

	if input.AttemptID > math.MaxInt32 {
		slog.WarnContext(ctx, "issue AI append events rejected: attempt does not match fenced epoch",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "attempt_epoch_mismatch")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsStaleEpoch}, nil
	}

	attQuery := `SELECT job_id, claim_epoch, status FROM issue_ai_attempts WHERE id = ?`
	if s.dialect == dialect.Postgres {
		attQuery += " FOR UPDATE"
	}
	var attJobID int
	var attEpoch int64
	var attStatus string
	err = tx.QueryRowContext(ctx, bind(s.dialect, attQuery), input.AttemptID).Scan(&attJobID, &attEpoch, &attStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AppendIssueAIAttemptEventsResult{}, fmt.Errorf("read attempt for stream events: %w", err)
	}
	if errors.Is(err, sql.ErrNoRows) || attJobID != input.JobID || attEpoch != input.ClaimEpoch {
		slog.WarnContext(ctx, "issue AI append events rejected: attempt does not match fenced epoch",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "attempt_epoch_mismatch")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsStaleEpoch}, nil
	}
	if IssueAIAttemptStatus(attStatus) == IssueAIAttemptStatusCancelled {
		slog.WarnContext(ctx, "issue AI append events rejected: attempt cancelled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "attempt_cancelled")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsCancelled}, nil
	}
	if IssueAIAttemptStatus(attStatus) != IssueAIAttemptStatusRunning {
		slog.WarnContext(ctx, "issue AI append events rejected: attempt already settled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"attempt_status", attStatus, "reason", "attempt_settled")
		return AppendIssueAIAttemptEventsResult{Outcome: IssueAIAppendEventsAttemptSettled}, nil
	}

	insertStmt := s.alertClockSQL(`INSERT INTO issue_ai_attempt_events(
		attempt_id, seq, kind, data, created_at
	) VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
	ON CONFLICT(attempt_id, seq) DO NOTHING`)
	inserted := 0
	for _, ev := range input.Events {
		res, execErr := tx.ExecContext(ctx, insertStmt, input.AttemptID, ev.Seq, string(ev.Kind), ev.Data)
		if execErr != nil {
			return AppendIssueAIAttemptEventsResult{}, fmt.Errorf(
				"insert stream event seq %d for attempt %d: %w",
				ev.Seq,
				input.AttemptID,
				execErr,
			)
		}
		affected, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return AppendIssueAIAttemptEventsResult{}, fmt.Errorf("count inserted stream events: %w", rowsErr)
		}
		inserted += int(affected)
	}

	if err := tx.Commit(); err != nil {
		return AppendIssueAIAttemptEventsResult{}, fmt.Errorf("commit stream events: %w", err)
	}
	return AppendIssueAIAttemptEventsResult{
		Outcome:    IssueAIAppendEventsOK,
		Inserted:   inserted,
		Duplicates: len(input.Events) - inserted,
	}, nil
}

// RenewIssueAIJobLease extends lease_until on the database clock under the
// fencing condition (status='running' AND claim_epoch=? AND claim_owner=?).
func (s *Store) RenewIssueAIJobLease(
	ctx context.Context,
	input RenewIssueAIJobLeaseInput,
) (res RenewIssueAIJobLeaseResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "RenewIssueAIJobLease", input.JobID, retErr)
	}()
	if input.JobID <= 0 || input.ClaimEpoch <= 0 || input.LeaseDuration <= 0 {
		return RenewIssueAIJobLeaseResult{}, fmt.Errorf(
			"%w: job_id, claim_epoch, and lease_duration must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return RenewIssueAIJobLeaseResult{}, err
	}
	if input.JobID > math.MaxInt32 {
		slog.WarnContext(ctx, "issue AI lease renew rejected: job not found",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return RenewIssueAIJobLeaseResult{Outcome: IssueAIRenewOutcomeStaleEpoch}, nil
	}

	leaseExpr, leaseArg := s.alertLeaseExpiry(input.LeaseDuration)
	var leaseUntil, dbNow time.Time
	err := s.db.QueryRowContext(
		ctx,
		s.alertClockSQL(`UPDATE issue_ai_jobs
			SET lease_until = `+leaseExpr+`,
			    updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
			RETURNING lease_until, updated_at`),
		leaseArg,
		input.JobID,
		string(IssueAIJobStatusRunning),
		input.ClaimEpoch,
		input.Owner,
	).Scan(&leaseUntil, &dbNow)
	if err == nil {
		leaseUntil = leaseUntil.UTC()
		dbNow = dbNow.UTC()
		remaining := max(leaseUntil.Sub(dbNow), 0)
		return RenewIssueAIJobLeaseResult{
			Outcome:       IssueAIRenewOutcomeRenewed,
			LeaseDuration: input.LeaseDuration,
			Remaining:     remaining,
			LeaseUntil:    leaseUntil,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return RenewIssueAIJobLeaseResult{}, fmt.Errorf("renew issue AI job lease %d: %w", input.JobID, err)
	}

	var status string
	var actualEpoch int64
	inspectErr := s.db.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT status, claim_epoch FROM issue_ai_jobs WHERE id = ?`),
		input.JobID,
	).Scan(&status, &actualEpoch)
	if errors.Is(inspectErr, sql.ErrNoRows) {
		slog.WarnContext(ctx, "issue AI lease renew rejected: job not found",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return RenewIssueAIJobLeaseResult{Outcome: IssueAIRenewOutcomeStaleEpoch}, nil
	}
	if inspectErr != nil {
		return RenewIssueAIJobLeaseResult{}, fmt.Errorf(
			"inspect issue AI job %d after renew miss: %w",
			input.JobID,
			inspectErr,
		)
	}
	if IssueAIJobStatus(status) == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI lease renew rejected: job cancelled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return RenewIssueAIJobLeaseResult{Outcome: IssueAIRenewOutcomeCancelled}, nil
	}
	slog.WarnContext(ctx, "issue AI lease renew rejected: stale fence",
		"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
		"actual_status", status, "actual_epoch", actualEpoch,
		"reason", "stale_fence")
	return RenewIssueAIJobLeaseResult{Outcome: IssueAIRenewOutcomeStaleEpoch}, nil
}

// CompleteIssueAIAttempt settles an attempt and transitions its job in one
// conditional transaction. Repeated completion of an already-settled attempt
// returns the first settlement's result without mutating state. On success,
// issues.ai_analysis / ai_analysis_at / ai_analysis_job_id are published
// atomically and completion_notice_state is set to pending only for automatic
// jobs whose project has notify_on_automatic_analysis enabled.
//
// Accepted PostgreSQL deadlock residual (ADR 0019 / D2a): successful
// publication locks issue_ai_jobs -> issue_ai_attempts -> issues, while
// standalone issue deletion locks issues -> issue_ai_jobs (cascade). Either
// transaction may be chosen as the deadlock victim; when this operation is the
// victim, its transaction rolls back cleanly and it returns
// ErrIssueAIRetryableDeadlock (with a slog.Warn log).
func (s *Store) CompleteIssueAIAttempt(
	ctx context.Context,
	input CompleteIssueAIAttemptInput,
) (res CompleteIssueAIAttemptResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "CompleteIssueAIAttempt", input.JobID, retErr)
	}()
	if err := validateCompleteIssueAIAttemptInput(input); err != nil {
		return CompleteIssueAIAttemptResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf("begin complete issue AI attempt: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, input.JobID)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, err
	}
	if !found {
		slog.WarnContext(ctx, "issue AI complete attempt rejected: job not found",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return CompleteIssueAIAttemptResult{Outcome: IssueAICompleteOutcomeStaleEpoch}, nil
	}

	attRec, foundAtt, err := s.lockIssueAIAttemptByIDTx(ctx, tx, input.JobID, input.AttemptID)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, err
	}
	if !foundAtt || attRec.claimEpoch != input.ClaimEpoch {
		if rec.job.Status == IssueAIJobStatusCancelled && rec.claimEpoch == input.ClaimEpoch {
			slog.WarnContext(
				ctx,
				"issue AI complete attempt rejected: job cancelled",
				"job_id",
				input.JobID,
				"attempt_id",
				input.AttemptID,
				"owner",
				input.Owner,
				"claim_epoch",
				input.ClaimEpoch,
				"reason",
				"job_cancelled",
			)
			return CompleteIssueAIAttemptResult{Outcome: IssueAICompleteOutcomeCancelled, Job: rec.job}, nil
		}
		slog.WarnContext(ctx, "issue AI complete attempt rejected: attempt missing or epoch mismatch",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_epoch", rec.claimEpoch, "reason", "attempt_epoch_mismatch")
		return CompleteIssueAIAttemptResult{Outcome: IssueAICompleteOutcomeStaleEpoch, Job: rec.job}, nil
	}

	switch attRec.attempt.Status {
	case IssueAIAttemptStatusCancelled:
		slog.WarnContext(ctx, "issue AI complete attempt rejected: attempt cancelled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "attempt_cancelled")
		return CompleteIssueAIAttemptResult{
			Outcome: IssueAICompleteOutcomeCancelled,
			Job:     rec.job,
			Attempt: attRec.attempt,
		}, nil
	case IssueAIAttemptStatusLeaseLost:
		slog.WarnContext(ctx, "issue AI complete attempt rejected: attempt lease lost",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "attempt_lease_lost")
		return CompleteIssueAIAttemptResult{
			Outcome: IssueAICompleteOutcomeStaleEpoch,
			Job:     rec.job,
			Attempt: attRec.attempt,
		}, nil
	case IssueAIAttemptStatusSucceeded, IssueAIAttemptStatusFailed:
		slog.WarnContext(ctx, "issue AI complete attempt replay: attempt already settled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"attempt_status", attRec.attempt.Status, "reason", "already_settled")
		return CompleteIssueAIAttemptResult{
			Outcome: IssueAICompleteOutcomeAlreadySettled,
			Job:     rec.job,
			Attempt: attRec.attempt,
		}, nil
	}

	// Attempt is still running; verify the job fencing condition.
	if rec.job.Status == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI complete attempt rejected: job cancelled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return CompleteIssueAIAttemptResult{
			Outcome: IssueAICompleteOutcomeCancelled,
			Job:     rec.job,
			Attempt: attRec.attempt,
		}, nil
	}
	if !rec.matchesFence(input.Owner, input.ClaimEpoch) {
		slog.WarnContext(ctx, "issue AI complete attempt rejected: stale fence",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "stale_fence")
		return CompleteIssueAIAttemptResult{
			Outcome: IssueAICompleteOutcomeStaleEpoch,
			Job:     rec.job,
			Attempt: attRec.attempt,
		}, nil
	}

	switch input.Kind {
	case IssueAICompleteSuccess:
		return s.completeIssueAIAttemptSuccessTx(ctx, tx, rec, attRec, input)
	case IssueAICompleteRetryableFailure:
		return s.completeIssueAIAttemptFailureTx(ctx, tx, rec, attRec, input, true)
	case IssueAICompleteTerminalFailure:
		return s.completeIssueAIAttemptFailureTx(ctx, tx, rec, attRec, input, false)
	default:
		return CompleteIssueAIAttemptResult{}, fmt.Errorf(
			"%w: unsupported completion kind %q",
			ErrIssueAIInvalidInput,
			input.Kind,
		)
	}
}

func (s *Store) completeIssueAIAttemptSuccessTx(
	ctx context.Context,
	tx *sql.Tx,
	rec issueAIJobRecord,
	attRec issueAIAttemptRecord,
	input CompleteIssueAIAttemptInput,
) (CompleteIssueAIAttemptResult, error) {
	enabled, err := s.readAISettingsEnabledTx(ctx, tx)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, err
	}
	if !enabled {
		slog.WarnContext(ctx, "issue AI complete success rejected: global AI disabled",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "ai_disabled")
		return CompleteIssueAIAttemptResult{
			Outcome: IssueAICompleteOutcomeAIDisabled,
			Job:     rec.job,
			Attempt: attRec.attempt,
		}, nil
	}

	var noticeState any
	noticePending := false
	if rec.job.Trigger == IssueAIJobTriggerAutomatic {
		var notifyOnAuto bool
		notifyErr := tx.QueryRowContext(
			ctx,
			bind(s.dialect, `SELECT notify_on_automatic_analysis FROM project_ai_configs WHERE project_id = ?`),
			rec.job.ProjectID,
		).Scan(&notifyOnAuto)
		if notifyErr != nil && !errors.Is(notifyErr, sql.ErrNoRows) {
			return CompleteIssueAIAttemptResult{}, fmt.Errorf("read project AI notify config: %w", notifyErr)
		}
		if notifyErr == nil && notifyOnAuto {
			noticeState = string(IssueAICompletionNoticePending)
			noticePending = true
		}
	}

	// Step 1: update job first under the fencing predicate.
	updatedJobRec, err := scanIssueAIJobWithLease(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`UPDATE issue_ai_jobs
				SET status = ?,
				    terminal_reason = NULL,
				    claim_owner = NULL,
				    lease_until = NULL,
				    completion_notice_state = ?,
				    finished_at = CURRENT_TIMESTAMP,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
				RETURNING `+issueAIJobWithLeaseSelectCols),
			string(IssueAIJobStatusSucceeded),
			noticeState,
			input.JobID,
			string(IssueAIJobStatusRunning),
			input.ClaimEpoch,
			input.Owner,
		),
	)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf("settle succeeded issue AI job %d: %w", input.JobID, err)
	}

	// Step 2: update attempt.
	updatedAtt, err := s.updateSettledAttemptTx(ctx, tx, input, IssueAIAttemptStatusSucceeded, nil, nil, nil)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, err
	}

	// Step 3: atomically publish projection to issues.
	res, err := tx.ExecContext(
		ctx,
		s.alertClockSQL(`UPDATE issues
			SET ai_analysis = ?,
			    ai_analysis_at = CURRENT_TIMESTAMP,
			    ai_analysis_job_id = ?
			WHERE id = ? AND project_id = ?`),
		string(input.Projection),
		input.JobID,
		rec.job.IssueID,
		rec.job.ProjectID,
	)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf(
			"publish issue AI projection for issue %d: %w",
			rec.job.IssueID,
			err,
		)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf("check published issue projection rows: %w", err)
	}
	if affected == 0 {
		slog.WarnContext(ctx, "issue AI complete success rejected: issue deleted before publication",
			"job_id", input.JobID, "attempt_id", input.AttemptID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"issue_id", rec.job.IssueID, "reason", "issue_not_found")
		return CompleteIssueAIAttemptResult{Outcome: IssueAICompleteOutcomeStaleEpoch}, nil
	}

	if err := tx.Commit(); err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf("commit succeeded issue AI attempt: %w", err)
	}
	return CompleteIssueAIAttemptResult{
		Outcome:                 IssueAICompleteOutcomeSettled,
		Job:                     updatedJobRec.job,
		Attempt:                 updatedAtt.attempt,
		Published:               true,
		CompletionNoticePending: noticePending,
	}, nil
}

func (s *Store) completeIssueAIAttemptFailureTx(
	ctx context.Context,
	tx *sql.Tx,
	rec issueAIJobRecord,
	_ issueAIAttemptRecord,
	input CompleteIssueAIAttemptInput,
	retryable bool,
) (CompleteIssueAIAttemptResult, error) {
	requeue := retryable && rec.job.AttemptsUsed < rec.job.MaxAttempts

	var updatedJobRec issueAIJobRecord
	var err error
	var nextRetryDelay *time.Duration
	if requeue {
		delay := input.RetryDelay
		nextRetryDelay = &delay
		expr, arg := s.alertLeaseExpiry(delay)
		updatedJobRec, err = scanIssueAIJobWithLease(
			tx.QueryRowContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    eligible_at = `+expr+`,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
					RETURNING `+issueAIJobWithLeaseSelectCols),
				string(IssueAIJobStatusPending),
				arg,
				input.JobID,
				string(IssueAIJobStatusRunning),
				input.ClaimEpoch,
				input.Owner,
			),
		)
	} else {
		updatedJobRec, err = scanIssueAIJobWithLease(
			tx.QueryRowContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    terminal_reason = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    finished_at = CURRENT_TIMESTAMP,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
					RETURNING `+issueAIJobWithLeaseSelectCols),
				string(IssueAIJobStatusFailed),
				input.TerminalReason,
				input.JobID,
				string(IssueAIJobStatusRunning),
				input.ClaimEpoch,
				input.Owner,
			),
		)
	}
	if err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf("settle failed issue AI job %d: %w", input.JobID, err)
	}

	errClass := input.ErrorClass
	updatedAtt, err := s.updateSettledAttemptTx(
		ctx,
		tx,
		input,
		IssueAIAttemptStatusFailed,
		&errClass,
		nullableNonEmptyStringPtr(input.ErrorMessage),
		nextRetryDelay,
	)
	if err != nil {
		return CompleteIssueAIAttemptResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return CompleteIssueAIAttemptResult{}, fmt.Errorf("commit failed issue AI attempt: %w", err)
	}
	return CompleteIssueAIAttemptResult{
		Outcome:  IssueAICompleteOutcomeSettled,
		Job:      updatedJobRec.job,
		Attempt:  updatedAtt.attempt,
		Requeued: requeue,
	}, nil
}

func (s *Store) updateSettledAttemptTx(
	ctx context.Context,
	tx *sql.Tx,
	input CompleteIssueAIAttemptInput,
	targetStatus IssueAIAttemptStatus,
	errorClass *string,
	errorMessage any,
	nextRetryDelay *time.Duration,
) (issueAIAttemptRecord, error) {
	var toolCallsArg any
	if len(input.ToolCalls) > 0 {
		toolCallsArg = string(input.ToolCalls)
	}
	args := []any{
		string(targetStatus),
		nullableNonEmptyStringPtr(errorClass),
		errorMessage,
		input.HTTPStatus,
		input.ResponseContent,
		input.ResponseReasoning,
		toolCallsArg,
		input.RawUsage,
		input.InputTokens,
		input.OutputTokens,
		input.TotalTokens,
		input.ReasoningTokens,
		input.CacheReadTokens,
		input.CacheCreationTokens,
		nullableNonEmptyStringPtr(input.ProviderRequestID),
		nullableNonEmptyStringPtr(input.FinishReason),
		nullableNonEmptyStringPtr(input.ParseError),
		input.EventsIncomplete,
	}

	var query string
	if nextRetryDelay != nil {
		nextRetryExpr, nextRetryArg := s.alertLeaseExpiry(*nextRetryDelay)
		args = append(
			args,
			nextRetryArg,
			input.AttemptID,
			input.JobID,
			input.ClaimEpoch,
			string(IssueAIAttemptStatusRunning),
		)
		query = `UPDATE issue_ai_attempts
			SET status = ?,
			    error_class = ?,
			    error_message = ?,
			    http_status = ?,
			    response_content = ?,
			    response_reasoning = ?,
			    tool_calls = ?,
			    raw_usage = ?,
			    input_tokens = ?,
			    output_tokens = ?,
			    total_tokens = ?,
			    reasoning_tokens = ?,
			    cache_read_tokens = ?,
			    cache_creation_tokens = ?,
			    provider_request_id = ?,
			    finish_reason = ?,
			    parse_error = ?,
			    events_incomplete = ?,
			    finished_at = CURRENT_TIMESTAMP,
			    next_retry_at = ` + nextRetryExpr + `
			WHERE id = ? AND job_id = ? AND claim_epoch = ? AND status = ?
			RETURNING ` + issueAIAttemptSelectCols
	} else {
		args = append(args, input.AttemptID, input.JobID, input.ClaimEpoch, string(IssueAIAttemptStatusRunning))
		query = `UPDATE issue_ai_attempts
			SET status = ?,
			    error_class = ?,
			    error_message = ?,
			    http_status = ?,
			    response_content = ?,
			    response_reasoning = ?,
			    tool_calls = ?,
			    raw_usage = ?,
			    input_tokens = ?,
			    output_tokens = ?,
			    total_tokens = ?,
			    reasoning_tokens = ?,
			    cache_read_tokens = ?,
			    cache_creation_tokens = ?,
			    provider_request_id = ?,
			    finish_reason = ?,
			    parse_error = ?,
			    events_incomplete = ?,
			    finished_at = CURRENT_TIMESTAMP,
			    next_retry_at = NULL
			WHERE id = ? AND job_id = ? AND claim_epoch = ? AND status = ?
			RETURNING ` + issueAIAttemptSelectCols
	}

	updated, err := scanIssueAIAttemptRecord(tx.QueryRowContext(ctx, s.alertClockSQL(query), args...))
	if err != nil {
		return issueAIAttemptRecord{}, fmt.Errorf("update settled issue AI attempt %d: %w", input.AttemptID, err)
	}
	return updated, nil
}

// ReleaseIssueAIJob returns a claimed job that has NOT started an attempt back
// to pending under the fencing condition. It leaves eligible_at and
// prepare_failures unchanged and clears claim_owner and lease_until. If an
// attempt has already been started in this claim epoch, the job is not modified
// and IssueAIReleaseOutcomeAttemptStarted is returned (its budget will be
// settled on lease expiry if the Agent shuts down).
func (s *Store) ReleaseIssueAIJob(
	ctx context.Context,
	input ReleaseIssueAIJobInput,
) (res ReleaseIssueAIJobResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "ReleaseIssueAIJob", input.JobID, retErr)
	}()
	if input.JobID <= 0 || input.ClaimEpoch <= 0 {
		return ReleaseIssueAIJobResult{}, fmt.Errorf(
			"%w: job_id and claim_epoch must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return ReleaseIssueAIJobResult{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReleaseIssueAIJobResult{}, fmt.Errorf("begin release issue AI job: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, input.JobID)
	if err != nil {
		return ReleaseIssueAIJobResult{}, err
	}
	if !found {
		slog.WarnContext(ctx, "issue AI release rejected: job not found",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_not_found")
		return ReleaseIssueAIJobResult{Outcome: IssueAIReleaseOutcomeStaleEpoch}, nil
	}
	if rec.job.Status == IssueAIJobStatusCancelled {
		slog.WarnContext(ctx, "issue AI release rejected: job cancelled",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "job_cancelled")
		return ReleaseIssueAIJobResult{Outcome: IssueAIReleaseOutcomeCancelled, Job: rec.job}, nil
	}
	if !rec.matchesFence(input.Owner, input.ClaimEpoch) {
		slog.WarnContext(ctx, "issue AI release rejected: stale fence",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"actual_status", rec.job.Status, "actual_epoch", rec.claimEpoch,
			"reason", "stale_fence")
		return ReleaseIssueAIJobResult{Outcome: IssueAIReleaseOutcomeStaleEpoch, Job: rec.job}, nil
	}

	var attemptCount int
	if err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT COUNT(*) FROM issue_ai_attempts WHERE job_id = ? AND claim_epoch = ?`),
		input.JobID,
		input.ClaimEpoch,
	).Scan(&attemptCount); err != nil {
		return ReleaseIssueAIJobResult{}, fmt.Errorf("check started attempts before release: %w", err)
	}
	if attemptCount > 0 {
		slog.WarnContext(ctx, "issue AI release rejected: attempt already started in epoch",
			"job_id", input.JobID, "owner", input.Owner, "claim_epoch", input.ClaimEpoch,
			"reason", "attempt_already_started")
		return ReleaseIssueAIJobResult{
			Outcome: IssueAIReleaseOutcomeAttemptStarted,
			Job:     rec.job,
		}, nil
	}

	updated, err := scanIssueAIJobWithLease(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`UPDATE issue_ai_jobs
				SET status = ?,
				    claim_owner = NULL,
				    lease_until = NULL,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id = ? AND status = ? AND claim_epoch = ? AND claim_owner = ?
				RETURNING `+issueAIJobWithLeaseSelectCols),
			string(IssueAIJobStatusPending),
			input.JobID,
			string(IssueAIJobStatusRunning),
			input.ClaimEpoch,
			input.Owner,
		),
	)
	if err != nil {
		return ReleaseIssueAIJobResult{}, fmt.Errorf("release issue AI job %d: %w", input.JobID, err)
	}
	if err := tx.Commit(); err != nil {
		return ReleaseIssueAIJobResult{}, fmt.Errorf("commit release issue AI job: %w", err)
	}
	return ReleaseIssueAIJobResult{
		Outcome: IssueAIReleaseOutcomeReleased,
		Job:     updated.job,
	}, nil
}

// SweepIssueAIJobs runs one bounded platform-side sweep batch on the database
// clock:
//  1. Expired running jobs (lease_until <= CURRENT_TIMESTAMP) locked in
//     ascending id order with FOR UPDATE SKIP LOCKED:
//     - If an unsettled attempt exists for (job_id, claim_epoch), it is marked
//     lease_lost (consuming attempt budget) and the job either returns to
//     pending with backoff or terminates as failed/lease_lost.
//     - If no attempt was started in that epoch, prepare_failures is
//     incremented (per ADR 0019 item 5) and the job returns to pending with
//     backoff or terminates as failed/context_unavailable at 10 failures.
//  2. Pending jobs whose eligible_at is older than 24 hours on the database
//     clock are terminated as cancelled/agent_unavailable regardless of
//     attempts_used.
func (s *Store) SweepIssueAIJobs(
	ctx context.Context,
	input SweepIssueAIJobsInput,
) (res SweepIssueAIJobsResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "SweepIssueAIJobs", 0, retErr)
	}()
	if err := validateSweepInput(&input); err != nil {
		return SweepIssueAIJobsResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SweepIssueAIJobsResult{}, fmt.Errorf("begin sweep issue AI jobs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	sweepRes, err := s.sweepIssueAIJobsTx(ctx, tx, input)
	if err != nil {
		return SweepIssueAIJobsResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SweepIssueAIJobsResult{}, fmt.Errorf("commit sweep issue AI jobs: %w", err)
	}
	return sweepRes, nil
}

func (s *Store) sweepIssueAIJobsTx(
	ctx context.Context,
	tx *sql.Tx,
	input SweepIssueAIJobsInput,
) (SweepIssueAIJobsResult, error) {
	var result SweepIssueAIJobsResult

	// Part 1: Settle expired running jobs in ascending id order.
	expiredRunning, err := s.selectExpiredRunningIssueAIJobsTx(ctx, tx, input.BatchSize)
	if err != nil {
		return SweepIssueAIJobsResult{}, err
	}

	for _, rec := range expiredRunning {
		var runningAttemptID int
		attErr := tx.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT id FROM issue_ai_attempts WHERE job_id = ? AND claim_epoch = ? AND status = ?`,
			),
			rec.job.ID,
			rec.claimEpoch,
			string(IssueAIAttemptStatusRunning),
		).Scan(&runningAttemptID)
		if attErr != nil && !errors.Is(attErr, sql.ErrNoRows) {
			return SweepIssueAIJobsResult{}, fmt.Errorf(
				"check running attempt for expired job %d: %w",
				rec.job.ID,
				attErr,
			)
		}
		if attErr == nil {
			// Running attempt exists -> lease_lost (consumes budget already counted in attempts_used).
			if rec.job.AttemptsUsed < rec.job.MaxAttempts {
				delay, delayErr := resolveSweepDelay(
					input.LeaseLostBackoff,
					input.LeaseLostRetryDelay,
					rec.job.AttemptsUsed,
				)
				if delayErr != nil {
					return SweepIssueAIJobsResult{}, delayErr
				}
				eligibleExpr, eligibleArg := s.alertLeaseExpiry(delay)
				if _, err := tx.ExecContext(
					ctx,
					s.alertClockSQL(`UPDATE issue_ai_jobs
						SET status = ?,
						    claim_owner = NULL,
						    lease_until = NULL,
						    eligible_at = `+eligibleExpr+`,
						    updated_at = CURRENT_TIMESTAMP
						WHERE id = ? AND status = ? AND claim_epoch = ?`),
					string(IssueAIJobStatusPending),
					eligibleArg,
					rec.job.ID,
					string(IssueAIJobStatusRunning),
					rec.claimEpoch,
				); err != nil {
					return SweepIssueAIJobsResult{}, fmt.Errorf(
						"requeue lease-lost issue AI job %d: %w",
						rec.job.ID,
						err,
					)
				}
				if _, err := tx.ExecContext(
					ctx,
					s.alertClockSQL(`UPDATE issue_ai_attempts
						SET status = ?,
						    finished_at = CURRENT_TIMESTAMP,
						    next_retry_at = `+eligibleExpr+`
						WHERE id = ? AND status = ?`),
					string(IssueAIAttemptStatusLeaseLost),
					eligibleArg,
					runningAttemptID,
					string(IssueAIAttemptStatusRunning),
				); err != nil {
					return SweepIssueAIJobsResult{}, fmt.Errorf("mark attempt %d lease_lost: %w", runningAttemptID, err)
				}
				result.LeaseLostRequeued++
			} else {
				if _, err := tx.ExecContext(
					ctx,
					s.alertClockSQL(`UPDATE issue_ai_jobs
						SET status = ?,
						    terminal_reason = ?,
						    claim_owner = NULL,
						    lease_until = NULL,
						    finished_at = CURRENT_TIMESTAMP,
						    updated_at = CURRENT_TIMESTAMP
						WHERE id = ? AND status = ? AND claim_epoch = ?`),
					string(IssueAIJobStatusFailed),
					IssueAITerminalReasonLeaseLost,
					rec.job.ID,
					string(IssueAIJobStatusRunning),
					rec.claimEpoch,
				); err != nil {
					return SweepIssueAIJobsResult{}, fmt.Errorf("fail lease-lost issue AI job %d: %w", rec.job.ID, err)
				}
				if _, err := tx.ExecContext(
					ctx,
					s.alertClockSQL(`UPDATE issue_ai_attempts
						SET status = ?,
						    finished_at = CURRENT_TIMESTAMP,
						    next_retry_at = NULL
						WHERE id = ? AND status = ?`),
					string(IssueAIAttemptStatusLeaseLost),
					runningAttemptID,
					string(IssueAIAttemptStatusRunning),
				); err != nil {
					return SweepIssueAIJobsResult{}, fmt.Errorf(
						"mark terminal attempt %d lease_lost: %w",
						runningAttemptID,
						err,
					)
				}
				result.LeaseLostFailed++
			}
			continue
		}

		// No running attempt started in this epoch -> counts as prepare failure (ADR 0019 item 5).
		nextFailures := rec.job.PrepareFailures + 1
		if nextFailures >= IssueAIMaxPrepareFailures {
			if _, err := tx.ExecContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    terminal_reason = ?,
					    prepare_failures = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    finished_at = CURRENT_TIMESTAMP,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ?`),
				string(IssueAIJobStatusFailed),
				IssueAITerminalReasonContextUnavailable,
				nextFailures,
				rec.job.ID,
				string(IssueAIJobStatusRunning),
				rec.claimEpoch,
			); err != nil {
				return SweepIssueAIJobsResult{}, fmt.Errorf("fail prepare-expired issue AI job %d: %w", rec.job.ID, err)
			}
			result.PrepareExpiredFailed++
		} else {
			delay, delayErr := resolveSweepDelay(
				input.PrepareFailureBackoff,
				input.PrepareFailureRetryDelay,
				nextFailures,
			)
			if delayErr != nil {
				return SweepIssueAIJobsResult{}, delayErr
			}
			eligibleExpr, eligibleArg := s.alertLeaseExpiry(delay)
			if _, err := tx.ExecContext(
				ctx,
				s.alertClockSQL(`UPDATE issue_ai_jobs
					SET status = ?,
					    prepare_failures = ?,
					    claim_owner = NULL,
					    lease_until = NULL,
					    eligible_at = `+eligibleExpr+`,
					    updated_at = CURRENT_TIMESTAMP
					WHERE id = ? AND status = ? AND claim_epoch = ?`),
				string(IssueAIJobStatusPending),
				nextFailures,
				eligibleArg,
				rec.job.ID,
				string(IssueAIJobStatusRunning),
				rec.claimEpoch,
			); err != nil {
				return SweepIssueAIJobsResult{}, fmt.Errorf(
					"requeue prepare-expired issue AI job %d: %w",
					rec.job.ID,
					err,
				)
			}
			result.PrepareExpiredRequeued++
		}
	}

	// Part 2: Terminate pending jobs with eligible_at older than 24 hours.
	staleIDs, err := s.selectStalePendingIssueAIJobIDsTx(ctx, tx, input.BatchSize)
	if err != nil {
		return SweepIssueAIJobsResult{}, err
	}

	if len(staleIDs) > 0 {
		cancelledJobs, _, err := s.cancelIssueAIJobIDsTx(
			ctx,
			tx,
			staleIDs,
			IssueAITerminalReasonAgentUnavailable,
		)
		if err != nil {
			return SweepIssueAIJobsResult{}, err
		}
		result.PendingExpiredCancelled = int(cancelledJobs)
	}

	return result, nil
}

// CancelIssueAIJob cancels one active (pending or running) Issue AI job within
// projectID, setting any unsettled attempt to cancelled in a separate statement
// inside the same transaction. Cancelling an already-terminal job is a no-op
// returning Cancelled=false.
func (s *Store) CancelIssueAIJob(
	ctx context.Context,
	projectID, jobID int,
	terminalReason string,
) (res CancelIssueAIJobResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "CancelIssueAIJob", jobID, retErr)
	}()
	if projectID <= 0 || jobID <= 0 || strings.TrimSpace(terminalReason) == "" {
		return CancelIssueAIJobResult{}, fmt.Errorf(
			"%w: project_id, job_id, and terminal_reason are required",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIText(terminalReason); err != nil {
		return CancelIssueAIJobResult{}, err
	}
	if projectID > math.MaxInt32 || jobID > math.MaxInt32 {
		return CancelIssueAIJobResult{}, &NotFoundError{Label: "issue_ai_job"}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CancelIssueAIJobResult{}, fmt.Errorf("begin cancel issue AI job: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rec, found, err := s.lockIssueAIJobTx(ctx, tx, jobID)
	if err != nil {
		return CancelIssueAIJobResult{}, err
	}
	if !found || rec.job.ProjectID != projectID {
		return CancelIssueAIJobResult{}, &NotFoundError{Label: "issue_ai_job"}
	}
	if rec.job.Status.IsTerminal() {
		return CancelIssueAIJobResult{Cancelled: false, Job: rec.job}, nil
	}

	// Update job first, then unsettled attempts in a separate statement (ADR 0019).
	updated, err := scanIssueAIJobWithLease(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`UPDATE issue_ai_jobs
				SET status = ?,
				    terminal_reason = ?,
				    claim_owner = NULL,
				    lease_until = NULL,
				    finished_at = CURRENT_TIMESTAMP,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id = ? AND project_id = ? AND status IN ('pending', 'running')
				RETURNING `+issueAIJobWithLeaseSelectCols),
			string(IssueAIJobStatusCancelled),
			terminalReason,
			jobID,
			projectID,
		),
	)
	if err != nil {
		return CancelIssueAIJobResult{}, fmt.Errorf("cancel issue AI job %d: %w", jobID, err)
	}

	attRes, err := tx.ExecContext(
		ctx,
		s.alertClockSQL(`UPDATE issue_ai_attempts
			SET status = ?,
			    finished_at = CURRENT_TIMESTAMP
			WHERE job_id = ? AND status = ?`),
		string(IssueAIAttemptStatusCancelled),
		jobID,
		string(IssueAIAttemptStatusRunning),
	)
	if err != nil {
		return CancelIssueAIJobResult{}, fmt.Errorf("cancel unsettled attempts for job %d: %w", jobID, err)
	}
	cancelledAttempts, err := attRes.RowsAffected()
	if err != nil {
		return CancelIssueAIJobResult{}, fmt.Errorf("count cancelled attempts for job %d: %w", jobID, err)
	}

	if err := tx.Commit(); err != nil {
		return CancelIssueAIJobResult{}, fmt.Errorf("commit cancel issue AI job: %w", err)
	}
	return CancelIssueAIJobResult{
		Cancelled:         true,
		CancelledAttempts: cancelledAttempts,
		Job:               updated.job,
	}, nil
}

// CancelAllActiveIssueAIJobsTx cancels every active (pending or running) Issue
// AI job and its unsettled attempts inside a caller-supplied transaction.
//
// Callers implementing "disable global AI and cancel active jobs" (such as task
// B8a) MUST acquire the exclusive lock on ai_settings(id=1) in tx before
// calling this method, preserving the global lock order:
// ai_settings (exclusive) -> issue_ai_jobs (id ASC) -> issue_ai_attempts.
//
// Accepted PostgreSQL deadlock residual (D2b): cancelling all active jobs locks
// issue_ai_jobs in ascending id order, whereas a multi-issue deletion (such as
// closed-issue retention) locks issues in its own order and cascades to their
// active jobs. Either transaction may be chosen as the deadlock victim; when
// this operation is the victim, it returns ErrIssueAIRetryableDeadlock (with a
// slog.Warn log) so the caller rolls back and retries.
func (s *Store) CancelAllActiveIssueAIJobsTx(
	ctx context.Context,
	tx *sql.Tx,
	terminalReason string,
) (res CancelAllIssueAIJobsResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "CancelAllActiveIssueAIJobsTx", 0, retErr)
	}()
	if tx == nil || strings.TrimSpace(terminalReason) == "" {
		return CancelAllIssueAIJobsResult{}, fmt.Errorf(
			"%w: tx and terminal_reason are required",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIText(terminalReason); err != nil {
		return CancelAllIssueAIJobsResult{}, err
	}

	ids, err := s.selectActiveIssueAIJobIDsForUpdateTx(ctx, tx)
	if err != nil {
		return CancelAllIssueAIJobsResult{}, err
	}
	if len(ids) == 0 {
		return CancelAllIssueAIJobsResult{}, nil
	}

	cancelledJobs, cancelledAttempts, err := s.cancelIssueAIJobIDsTx(ctx, tx, ids, terminalReason)
	if err != nil {
		return CancelAllIssueAIJobsResult{}, err
	}
	return CancelAllIssueAIJobsResult{
		CancelledJobs:     cancelledJobs,
		CancelledAttempts: cancelledAttempts,
	}, nil
}

// DisableGlobalAIAndCancelIssueAIJobs atomically sets ai_settings.enabled to
// false under an exclusive settings lock (advancing ai_settings.updated_at
// monotonically by the same rule as CompareAndSwapAISettings) and cancels every
// active Issue AI job and unsettled attempt in the same transaction.
//
// Accepted PostgreSQL deadlock residual (D2b): cancelling all active jobs can
// deadlock against a concurrent multi-issue deletion whose issues carry active
// jobs in a different order than ascending job id. Either side may be the
// victim; when this operation is the victim, its transaction rolls back cleanly
// and it returns ErrIssueAIRetryableDeadlock (with a slog.Warn log).
func (s *Store) DisableGlobalAIAndCancelIssueAIJobs(
	ctx context.Context,
	updatedBy string,
	terminalReason string,
) (res CancelAllIssueAIJobsResult, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "DisableGlobalAIAndCancelIssueAIJobs", 0, retErr)
	}()
	if strings.TrimSpace(terminalReason) == "" {
		return CancelAllIssueAIJobsResult{}, fmt.Errorf(
			"%w: terminal_reason is required",
			ErrIssueAIInvalidInput,
		)
	}
	if len(updatedBy) > IssueAIMaxActorBytes {
		return CancelAllIssueAIJobsResult{}, fmt.Errorf(
			"%w: updated_by must be at most %d bytes",
			ErrIssueAIInvalidInput,
			IssueAIMaxActorBytes,
		)
	}
	if err := validateIssueAIText(updatedBy); err != nil {
		return CancelAllIssueAIJobsResult{}, err
	}
	if err := validateIssueAIText(terminalReason); err != nil {
		return CancelAllIssueAIJobsResult{}, err
	}

	if s.dialect != dialect.Postgres {
		s.aiSettingsMu.Lock()
		defer s.aiSettingsMu.Unlock()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CancelAllIssueAIJobsResult{}, fmt.Errorf("begin disable AI and cancel jobs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect != dialect.Postgres {
		// Acquire SQLite's RESERVED write lock immediately so concurrent
		// Disable and Create transactions serialize cleanly under _busy_timeout.
		if _, err := tx.ExecContext(ctx, `UPDATE ai_settings SET updated_at = updated_at WHERE id = 1`); err != nil {
			return CancelAllIssueAIJobsResult{}, fmt.Errorf("upgrade SQLite disable transaction: %w", err)
		}
	}

	// Lock ai_settings(id=1) exclusively on PostgreSQL (serializing against
	// Create's FOR SHARE) and advance updated_at monotonically via the shared
	// helper used by CompareAndSwapAISettings.
	selectSettingsQuery := `SELECT updated_at FROM ai_settings WHERE id = ?`
	if s.dialect == dialect.Postgres {
		selectSettingsQuery += " FOR UPDATE"
	}
	var currentUpdatedAt time.Time
	scanErr := tx.QueryRowContext(ctx, bind(s.dialect, selectSettingsQuery), aiSettingsRowID).Scan(&currentUpdatedAt)
	switch {
	case scanErr == nil:
		nextUpdatedAt := nextMonotonicAISettingsUpdatedAt(&currentUpdatedAt, time.Now().UTC())
		if _, err := tx.ExecContext(
			ctx,
			bind(s.dialect, `UPDATE ai_settings SET enabled = FALSE, updated_at = ?, updated_by = ? WHERE id = ?`),
			nextUpdatedAt,
			updatedBy,
			aiSettingsRowID,
		); err != nil {
			return CancelAllIssueAIJobsResult{}, fmt.Errorf("disable global AI settings: %w", err)
		}
	case errors.Is(scanErr, sql.ErrNoRows):
		nextUpdatedAt := nextMonotonicAISettingsUpdatedAt(nil, time.Now().UTC())
		insRes, execErr := tx.ExecContext(
			ctx,
			bind(s.dialect, `INSERT INTO ai_settings(id, enabled, updated_at, updated_by)
				VALUES (?, FALSE, ?, ?)
				ON CONFLICT(id) DO NOTHING`),
			aiSettingsRowID,
			nextUpdatedAt,
			updatedBy,
		)
		if execErr != nil {
			return CancelAllIssueAIJobsResult{}, fmt.Errorf("insert disabled global AI settings: %w", execErr)
		}
		affected, rowsErr := insRes.RowsAffected()
		if rowsErr != nil {
			return CancelAllIssueAIJobsResult{}, fmt.Errorf("count inserted disabled global AI settings: %w", rowsErr)
		}
		if affected == 0 {
			if err := tx.QueryRowContext(
				ctx,
				bind(s.dialect, selectSettingsQuery),
				aiSettingsRowID,
			).Scan(&currentUpdatedAt); err != nil {
				return CancelAllIssueAIJobsResult{}, fmt.Errorf("reload global AI settings for disable: %w", err)
			}
			nextUpdatedAt = nextMonotonicAISettingsUpdatedAt(&currentUpdatedAt, time.Now().UTC())
			if _, err := tx.ExecContext(
				ctx,
				bind(s.dialect, `UPDATE ai_settings SET enabled = FALSE, updated_at = ?, updated_by = ? WHERE id = ?`),
				nextUpdatedAt,
				updatedBy,
				aiSettingsRowID,
			); err != nil {
				return CancelAllIssueAIJobsResult{}, fmt.Errorf(
					"disable global AI settings after insert conflict: %w",
					err,
				)
			}
		}
	default:
		return CancelAllIssueAIJobsResult{}, fmt.Errorf("lock global AI settings for disable: %w", scanErr)
	}

	cancelRes, err := s.CancelAllActiveIssueAIJobsTx(ctx, tx, terminalReason)
	if err != nil {
		return CancelAllIssueAIJobsResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return CancelAllIssueAIJobsResult{}, fmt.Errorf("commit disable AI and cancel jobs: %w", err)
	}
	return cancelRes, nil
}

// DeleteExpiredIssueAIJobs deletes at most batchSize terminal jobs of one
// status whose finished_at is older than retention on the database clock,
// ordered by (finished_at, id). Jobs with completion_notice_state='pending' are
// never deleted. Issue projections are preserved because issues.ai_analysis_job_id
// uses ON DELETE SET NULL.
//
// Never-wait rule (PostgreSQL): this operation runs in a single transaction
// that never waits on any row lock. It locks candidate jobs with FOR UPDATE
// SKIP LOCKED, inspects which candidates own an issues projection, locks those
// issues in (project_id, fingerprint) order with FOR NO KEY UPDATE SKIP LOCKED,
// skips any candidate whose owning issue could not be locked without waiting,
// and deletes only the remaining candidates. A skipped job is left for a later
// batch (so callers looping "until deleted < batchSize" stop early on this pass
// and pick up skipped jobs on the next maintenance tick).
func (s *Store) DeleteExpiredIssueAIJobs(
	ctx context.Context,
	status IssueAIJobStatus,
	retention time.Duration,
	batchSize int,
) (deleted int64, retErr error) {
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, "DeleteExpiredIssueAIJobs", 0, retErr)
	}()
	if !status.IsTerminal() {
		return 0, fmt.Errorf("%w: status %q must be terminal", ErrIssueAIInvalidInput, status)
	}
	if retention <= 0 || batchSize <= 0 || batchSize > math.MaxInt32 {
		return 0, fmt.Errorf(
			"%w: retention and batch_size must be positive and within bounds",
			ErrIssueAIInvalidInput,
		)
	}

	if s.dialect == dialect.Postgres {
		return s.deleteExpiredIssueAIJobsPostgres(ctx, status, retention, batchSize)
	}

	cutoffExpr, cutoffArg := s.alertLeaseExpiry(-retention)
	query := `DELETE FROM issue_ai_jobs WHERE id IN (
		SELECT id FROM issue_ai_jobs
		WHERE status = ?
		  AND finished_at < ` + cutoffExpr + `
		  AND (completion_notice_state IS NULL OR completion_notice_state <> 'pending')
		ORDER BY finished_at ASC, id ASC
		LIMIT ?
	)`
	res, err := s.db.ExecContext(ctx, s.alertClockSQL(query), string(status), cutoffArg, batchSize)
	if err != nil {
		return 0, fmt.Errorf("delete expired %s issue AI jobs: %w", status, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count deleted expired %s issue AI jobs: %w", status, err)
	}
	return affected, nil
}

func (s *Store) deleteExpiredIssueAIJobsPostgres(
	ctx context.Context,
	status IssueAIJobStatus,
	retention time.Duration,
	batchSize int,
) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin delete expired %s issue AI jobs: %w", status, err)
	}
	defer func() { _ = tx.Rollback() }()

	// Step 1: lock candidate terminal jobs without waiting.
	candidates, err := s.selectExpiredIssueAIJobCandidatesTx(ctx, tx, status, retention, batchSize)
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	// Step 2a: non-blocking snapshot lookup of which candidate jobs currently
	// own an issues projection (uses partial index issues_ai_analysis_job_id).
	// No new issue can start pointing to these already-terminal locked jobs.
	seenRefCount, err := s.countIssuesReferencingJobIDsTx(ctx, tx, status, candidates, false)
	if err != nil {
		return 0, err
	}

	// Step 2b: lock referencing issues in error-ingestion order
	// (project_id, fingerprint) without waiting. Any candidate whose owning
	// issue could not be locked is skipped for a later batch.
	var lockedRefCount map[int32]int
	if len(seenRefCount) > 0 {
		referencedIDs := make([]int32, 0, len(seenRefCount))
		for jobID := range seenRefCount {
			referencedIDs = append(referencedIDs, jobID)
		}
		slices.Sort(referencedIDs)
		lockedRefCount, err = s.countIssuesReferencingJobIDsTx(ctx, tx, status, referencedIDs, true)
		if err != nil {
			return 0, err
		}
	}

	deletable := make([]int32, 0, len(candidates))
	for _, id := range candidates {
		if seenRefCount[id] == 0 || lockedRefCount[id] == seenRefCount[id] {
			deletable = append(deletable, id)
		}
	}
	if len(deletable) == 0 {
		return 0, nil
	}
	slices.Sort(deletable)

	// Step 3: delete only candidates that own no projection or whose owning
	// issue is already locked FOR NO KEY UPDATE by this transaction.
	delRes, err := tx.ExecContext(ctx, `DELETE FROM issue_ai_jobs WHERE id = ANY($1::integer[])`, deletable)
	if err != nil {
		return 0, fmt.Errorf("delete expired %s issue AI jobs: %w", status, err)
	}
	affected, err := delRes.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count deleted expired %s issue AI jobs: %w", status, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit delete expired %s issue AI jobs: %w", status, err)
	}
	return affected, nil
}

func (s *Store) selectExpiredIssueAIJobCandidatesTx(
	ctx context.Context,
	tx *sql.Tx,
	status IssueAIJobStatus,
	retention time.Duration,
	batchSize int,
) ([]int32, error) {
	cutoffExpr, cutoffArg := s.alertLeaseExpiry(-retention)
	rows, err := tx.QueryContext(
		ctx,
		s.alertClockSQL(`SELECT id FROM issue_ai_jobs
			WHERE status = ?
			  AND finished_at < `+cutoffExpr+`
			  AND (completion_notice_state IS NULL OR completion_notice_state <> 'pending')
			ORDER BY finished_at ASC, id ASC
			LIMIT ?
			FOR UPDATE SKIP LOCKED`),
		string(status),
		cutoffArg,
		batchSize,
	)
	if err != nil {
		return nil, fmt.Errorf("select expired %s issue AI jobs: %w", status, err)
	}
	defer rows.Close()
	var candidates []int32
	for rows.Next() {
		var id int32
		if scanErr := rows.Scan(&id); scanErr != nil {
			return nil, fmt.Errorf("scan expired %s issue AI job id: %w", status, scanErr)
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired %s issue AI job ids: %w", status, err)
	}
	return candidates, nil
}

func (s *Store) countIssuesReferencingJobIDsTx(
	ctx context.Context,
	tx *sql.Tx,
	status IssueAIJobStatus,
	jobIDs []int32,
	lockSkipLocked bool,
) (map[int32]int, error) {
	query := `SELECT ai_analysis_job_id
		FROM issues
		WHERE ai_analysis_job_id IS NOT NULL
		  AND ai_analysis_job_id = ANY($1::integer[])`
	if lockSkipLocked {
		query += `
		ORDER BY project_id ASC, fingerprint ASC
		FOR NO KEY UPDATE SKIP LOCKED`
	}
	rows, err := tx.QueryContext(ctx, query, jobIDs)
	if err != nil {
		if lockSkipLocked {
			return nil, fmt.Errorf("lock issues referencing expired %s issue AI jobs: %w", status, err)
		}
		return nil, fmt.Errorf("lookup issues referencing expired %s issue AI jobs: %w", status, err)
	}
	defer rows.Close()
	counts := make(map[int32]int)
	for rows.Next() {
		var jobID int32
		if scanErr := rows.Scan(&jobID); scanErr != nil {
			return nil, fmt.Errorf("scan referencing issue job id: %w", scanErr)
		}
		counts[jobID]++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate referencing issue job ids: %w", err)
	}
	return counts, nil
}

// ListPendingIssueAICompletionNotices returns succeeded automatic jobs whose
// completion_notice_state is 'pending', ordered by (finished_at, id). Uses the
// literal 'pending' predicate so issue_ai_jobs_completion_notice_pending is used.
func (s *Store) ListPendingIssueAICompletionNotices(ctx context.Context, limit int) ([]IssueAIJob, error) {
	if limit <= 0 || limit > math.MaxInt32 {
		return nil, fmt.Errorf("%w: limit must be positive and within bounds", ErrIssueAIInvalidInput)
	}
	rows, err := s.db.QueryContext(
		ctx,
		bind(
			s.dialect,
			`SELECT `+issueAIJobSelectCols+`
			FROM issue_ai_jobs
			WHERE completion_notice_state = 'pending'
			ORDER BY finished_at ASC, id ASC
			LIMIT ?`,
		),
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending issue AI completion notices: %w", err)
	}
	defer rows.Close()
	jobs := make([]IssueAIJob, 0)
	for rows.Next() {
		job, scanErr := scanIssueAIJob(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan pending issue AI completion notice: %w", scanErr)
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// MarkIssueAICompletionNoticeEnqueued conditionally transitions a job's
// completion_notice_state from 'pending' to 'enqueued' (idempotent).
func (s *Store) MarkIssueAICompletionNoticeEnqueued(
	ctx context.Context,
	jobID int,
) (IssueAICompletionNoticeTransitionResult, error) {
	return s.transitionIssueAICompletionNotice(ctx, jobID, IssueAICompletionNoticeEnqueued)
}

// MarkIssueAICompletionNoticeSkipped conditionally transitions a job's
// completion_notice_state from 'pending' to 'skipped' (idempotent).
func (s *Store) MarkIssueAICompletionNoticeSkipped(
	ctx context.Context,
	jobID int,
) (IssueAICompletionNoticeTransitionResult, error) {
	return s.transitionIssueAICompletionNotice(ctx, jobID, IssueAICompletionNoticeSkipped)
}

func (s *Store) transitionIssueAICompletionNotice(
	ctx context.Context,
	jobID int,
	target IssueAICompletionNoticeState,
) (res IssueAICompletionNoticeTransitionResult, retErr error) {
	op := "MarkIssueAICompletionNoticeEnqueued"
	if target == IssueAICompletionNoticeSkipped {
		op = "MarkIssueAICompletionNoticeSkipped"
	}
	defer func() {
		retErr = wrapIssueAIDeadlockErr(ctx, op, jobID, retErr)
	}()
	if jobID <= 0 {
		return IssueAICompletionNoticeTransitionResult{}, fmt.Errorf(
			"%w: job_id must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if jobID > math.MaxInt32 {
		return IssueAICompletionNoticeTransitionResult{}, &NotFoundError{Label: "issue_ai_job"}
	}
	var updated string
	// Keep the literal 'pending' predicate so the partial index
	// issue_ai_jobs_completion_notice_pending is used.
	err := s.db.QueryRowContext(
		ctx,
		s.alertClockSQL(`UPDATE issue_ai_jobs
			SET completion_notice_state = ?,
			    updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND completion_notice_state = 'pending'
			RETURNING completion_notice_state`),
		string(target),
		jobID,
	).Scan(&updated)
	if err == nil {
		state := IssueAICompletionNoticeState(updated)
		return IssueAICompletionNoticeTransitionResult{
			Transitioned:         true,
			AlreadyInTargetState: false,
			State:                &state,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return IssueAICompletionNoticeTransitionResult{}, fmt.Errorf(
			"transition issue AI completion notice for job %d to %s: %w",
			jobID,
			target,
			err,
		)
	}

	var current sql.NullString
	inspectErr := s.db.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT completion_notice_state FROM issue_ai_jobs WHERE id = ?`),
		jobID,
	).Scan(&current)
	if errors.Is(inspectErr, sql.ErrNoRows) {
		return IssueAICompletionNoticeTransitionResult{}, &NotFoundError{Label: "issue_ai_job"}
	}
	if inspectErr != nil {
		return IssueAICompletionNoticeTransitionResult{}, fmt.Errorf(
			"read issue AI completion notice state for job %d: %w",
			jobID,
			inspectErr,
		)
	}
	var statePtr *IssueAICompletionNoticeState
	if current.Valid {
		s := IssueAICompletionNoticeState(current.String)
		statePtr = &s
	}
	return IssueAICompletionNoticeTransitionResult{
		Transitioned:         false,
		AlreadyInTargetState: statePtr != nil && *statePtr == target,
		State:                statePtr,
	}, nil
}

// GetIssueAIJob returns the reader-safe job state (no owner or epoch).
func (s *Store) GetIssueAIJob(ctx context.Context, jobID int) (IssueAIJob, error) {
	if jobID <= 0 {
		return IssueAIJob{}, fmt.Errorf("%w: job_id must be positive", ErrIssueAIInvalidInput)
	}
	if jobID > math.MaxInt32 {
		return IssueAIJob{}, &NotFoundError{Label: "issue_ai_job"}
	}
	job, err := scanIssueAIJob(
		s.db.QueryRowContext(
			ctx,
			bind(s.dialect, `SELECT `+issueAIJobSelectCols+` FROM issue_ai_jobs WHERE id = ?`),
			jobID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IssueAIJob{}, &NotFoundError{Label: "issue_ai_job"}
	}
	if err != nil {
		return IssueAIJob{}, fmt.Errorf("read issue AI job %d: %w", jobID, err)
	}
	return job, nil
}

// GetActiveIssueAIJob returns the single active (pending or running) job for an
// issue inside projectID, if one exists (pure read, no owner or epoch).
func (s *Store) GetActiveIssueAIJob(
	ctx context.Context,
	projectID, issueID int,
) (IssueAIJob, bool, error) {
	if projectID <= 0 || issueID <= 0 {
		return IssueAIJob{}, false, fmt.Errorf(
			"%w: project_id and issue_id must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if projectID > math.MaxInt32 || issueID > math.MaxInt32 {
		return IssueAIJob{}, false, nil
	}
	job, err := scanIssueAIJob(
		s.db.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT `+issueAIJobSelectCols+`
				FROM issue_ai_jobs
				WHERE project_id = ? AND issue_id = ? AND status IN ('pending', 'running')`,
			),
			projectID,
			issueID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IssueAIJob{}, false, nil
	}
	if err != nil {
		return IssueAIJob{}, false, fmt.Errorf("read active issue AI job for issue %d: %w", issueID, err)
	}
	return job, true, nil
}

// GetIssueAIContextSnapshot returns the immutable context snapshot for a job,
// if one has been persisted.
func (s *Store) GetIssueAIContextSnapshot(
	ctx context.Context,
	jobID int,
) (IssueAIContextSnapshot, bool, error) {
	if jobID <= 0 {
		return IssueAIContextSnapshot{}, false, fmt.Errorf("%w: job_id must be positive", ErrIssueAIInvalidInput)
	}
	if jobID > math.MaxInt32 {
		return IssueAIContextSnapshot{}, false, nil
	}
	snap, err := scanIssueAIContextSnapshot(
		s.db.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT id, job_id, context_text, digest, omission_manifest, context_bytes, created_at
				FROM issue_ai_context_snapshots WHERE job_id = ?`,
			),
			jobID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IssueAIContextSnapshot{}, false, nil
	}
	if err != nil {
		return IssueAIContextSnapshot{}, false, fmt.Errorf("read issue AI context snapshot for job %d: %w", jobID, err)
	}
	return snap, true, nil
}

// ListIssueAIAttempts returns all reader-safe attempts of a job ordered by seq
// ascending (pure read, claim_epoch excluded).
func (s *Store) ListIssueAIAttempts(ctx context.Context, jobID int) ([]IssueAIAttempt, error) {
	if jobID <= 0 {
		return nil, fmt.Errorf("%w: job_id must be positive", ErrIssueAIInvalidInput)
	}
	if jobID > math.MaxInt32 {
		return make([]IssueAIAttempt, 0), nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		bind(
			s.dialect,
			`SELECT `+issueAIAttemptSelectCols+` FROM issue_ai_attempts WHERE job_id = ? ORDER BY seq ASC`,
		),
		jobID,
	)
	if err != nil {
		return nil, fmt.Errorf("list issue AI attempts for job %d: %w", jobID, err)
	}
	defer rows.Close()
	attempts := make([]IssueAIAttempt, 0)
	for rows.Next() {
		rec, scanErr := scanIssueAIAttemptRecord(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan issue AI attempt for job %d: %w", jobID, scanErr)
		}
		attempts = append(attempts, rec.attempt)
	}
	return attempts, rows.Err()
}

// ListIssueAIAttemptEvents returns committed stream events for an attempt with
// seq > afterSeq ordered by seq ascending (pure read).
func (s *Store) ListIssueAIAttemptEvents(
	ctx context.Context,
	attemptID int,
	afterSeq int,
	limit int,
) ([]IssueAIAttemptEvent, error) {
	if attemptID <= 0 || afterSeq < 0 || limit <= 0 || limit > math.MaxInt32 {
		return nil, fmt.Errorf(
			"%w: attempt_id and limit must be positive (within bounds) and after_seq >= 0",
			ErrIssueAIInvalidInput,
		)
	}
	if attemptID > math.MaxInt32 || afterSeq > math.MaxInt32 {
		return make([]IssueAIAttemptEvent, 0), nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		bind(
			s.dialect,
			`SELECT id, attempt_id, seq, kind, data, created_at
			FROM issue_ai_attempt_events
			WHERE attempt_id = ? AND seq > ?
			ORDER BY seq ASC
			LIMIT ?`,
		),
		attemptID,
		afterSeq,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list stream events for attempt %d: %w", attemptID, err)
	}
	defer rows.Close()
	events := make([]IssueAIAttemptEvent, 0)
	for rows.Next() {
		var ev IssueAIAttemptEvent
		var kind string
		if err := rows.Scan(&ev.ID, &ev.AttemptID, &ev.Seq, &kind, &ev.Data, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan stream event for attempt %d: %w", attemptID, err)
		}
		ev.Kind = IssueAIAttemptEventKind(kind)
		ev.CreatedAt = ev.CreatedAt.UTC()
		events = append(events, ev)
	}
	return events, rows.Err()
}

// --- Internal helpers ---

func (s *Store) selectClaimableIssueAIJobIDsTx(ctx context.Context, tx *sql.Tx, limit int) ([]int, error) {
	pendingCutoffExpr, pendingCutoffArg := s.alertLeaseExpiry(-IssueAIPendingMaxWait)
	selectQuery := `SELECT id FROM issue_ai_jobs
		WHERE status = ?
		  AND eligible_at <= CURRENT_TIMESTAMP
		  AND eligible_at >= ` + pendingCutoffExpr + `
		ORDER BY eligible_at ASC, created_at ASC, id ASC
		LIMIT ?`
	if s.dialect == dialect.Postgres {
		selectQuery += " FOR UPDATE SKIP LOCKED"
	}
	rows, err := tx.QueryContext(
		ctx,
		s.alertClockSQL(selectQuery),
		string(IssueAIJobStatusPending),
		pendingCutoffArg,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("select claimable issue AI jobs: %w", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan claimable issue AI job id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claimable issue AI job ids: %w", err)
	}
	return ids, nil
}

func (s *Store) selectExpiredRunningIssueAIJobsTx(
	ctx context.Context,
	tx *sql.Tx,
	batchSize int,
) ([]issueAIJobRecord, error) {
	runningQuery := `SELECT ` + issueAIJobWithLeaseSelectCols + `
		FROM issue_ai_jobs
		WHERE status = ? AND lease_until <= CURRENT_TIMESTAMP
		ORDER BY id ASC
		LIMIT ?`
	if s.dialect == dialect.Postgres {
		runningQuery += " FOR UPDATE SKIP LOCKED"
	}
	rows, err := tx.QueryContext(ctx, s.alertClockSQL(runningQuery), string(IssueAIJobStatusRunning), batchSize)
	if err != nil {
		return nil, fmt.Errorf("select expired running issue AI jobs: %w", err)
	}
	defer rows.Close()
	var expired []issueAIJobRecord
	for rows.Next() {
		rec, scanErr := scanIssueAIJobWithLease(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan expired running issue AI job: %w", scanErr)
		}
		expired = append(expired, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired running issue AI jobs: %w", err)
	}
	return expired, nil
}

func (s *Store) selectStalePendingIssueAIJobIDsTx(ctx context.Context, tx *sql.Tx, batchSize int) ([]int, error) {
	cutoffExpr, cutoffArg := s.alertLeaseExpiry(-IssueAIPendingMaxWait)
	stalePendingQuery := `SELECT id FROM issue_ai_jobs
		WHERE status = ? AND eligible_at < ` + cutoffExpr + `
		ORDER BY id ASC
		LIMIT ?`
	if s.dialect == dialect.Postgres {
		stalePendingQuery += " FOR UPDATE SKIP LOCKED"
	}
	rows, err := tx.QueryContext(
		ctx,
		s.alertClockSQL(stalePendingQuery),
		string(IssueAIJobStatusPending),
		cutoffArg,
		batchSize,
	)
	if err != nil {
		return nil, fmt.Errorf("select stale pending issue AI jobs: %w", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan stale pending issue AI job id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stale pending issue AI jobs: %w", err)
	}
	return ids, nil
}

func (s *Store) selectActiveIssueAIJobIDsForUpdateTx(ctx context.Context, tx *sql.Tx) ([]int, error) {
	selectQuery := `SELECT id FROM issue_ai_jobs
		WHERE status IN ('pending', 'running')
		ORDER BY id ASC`
	if s.dialect == dialect.Postgres {
		selectQuery += " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, bind(s.dialect, selectQuery))
	if err != nil {
		return nil, fmt.Errorf("lock active issue AI jobs for cancel: %w", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan active issue AI job id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active issue AI job ids: %w", err)
	}
	return ids, nil
}

func (r issueAIJobRecord) matchesFence(owner string, epoch int64) bool {
	return r.job.Status == IssueAIJobStatusRunning &&
		r.claimOwner != nil &&
		*r.claimOwner == owner &&
		r.claimEpoch == epoch
}

func (s *Store) lockAISettingsForCreateTx(ctx context.Context, tx *sql.Tx) (issueAISettingsSnapshot, error) {
	if s.dialect != dialect.Postgres {
		// Acquire SQLite's RESERVED write lock immediately so concurrent
		// Create and Disable transactions across connections serialize cleanly
		// under _busy_timeout rather than failing on a deferred write upgrade.
		if _, err := tx.ExecContext(ctx, `UPDATE ai_settings SET updated_at = updated_at WHERE id = 1`); err != nil {
			return issueAISettingsSnapshot{}, fmt.Errorf("acquire SQLite AI settings write lock: %w", err)
		}
	}
	query := `SELECT enabled, issue_analysis_retry_count, issue_analysis_context_budget_bytes
		FROM ai_settings WHERE id = ?`
	if s.dialect == dialect.Postgres {
		query += " FOR SHARE"
	}
	var enabled bool
	var retryCount, budgetBytes int
	err := tx.QueryRowContext(ctx, bind(s.dialect, query), aiSettingsRowID).Scan(&enabled, &retryCount, &budgetBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return issueAISettingsSnapshot{exists: false}, nil
	}
	if err != nil {
		return issueAISettingsSnapshot{}, fmt.Errorf("read AI settings for job creation: %w", err)
	}
	return issueAISettingsSnapshot{
		exists:             true,
		enabled:            enabled,
		maxAttempts:        retryCount + 1,
		contextBudgetBytes: budgetBytes,
	}, nil
}

func (s *Store) readAISettingsEnabledTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var enabled bool
	err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT enabled FROM ai_settings WHERE id = ?`),
		aiSettingsRowID,
	).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read global AI enabled switch: %w", err)
	}
	return enabled, nil
}

func (s *Store) lockProjectForIssueAICreateTx(ctx context.Context, tx *sql.Tx, projectID int) error {
	if projectID > math.MaxInt32 {
		return &NotFoundError{Label: "project"}
	}
	query := `SELECT id FROM projects WHERE id = ?`
	if s.dialect == dialect.Postgres {
		query += " FOR NO KEY UPDATE"
	}
	var id int
	err := tx.QueryRowContext(ctx, bind(s.dialect, query), projectID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return &NotFoundError{Label: "project"}
	}
	if err != nil {
		return fmt.Errorf("lock project %d for issue AI job creation: %w", projectID, err)
	}
	return nil
}

func (s *Store) ensureIssueExistsInProjectTx(ctx context.Context, tx *sql.Tx, projectID, issueID int) error {
	if projectID > math.MaxInt32 || issueID > math.MaxInt32 {
		return &NotFoundError{Label: "issue"}
	}
	var id int
	err := tx.QueryRowContext(
		ctx,
		bind(s.dialect, `SELECT id FROM issues WHERE id = ? AND project_id = ?`),
		issueID,
		projectID,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return &NotFoundError{Label: "issue"}
	}
	if err != nil {
		return fmt.Errorf("verify issue %d in project %d: %w", issueID, projectID, err)
	}
	return nil
}

func (s *Store) findIssueAIJobByLifecycleEventTx(
	ctx context.Context,
	tx *sql.Tx,
	lifecycleEventID int,
) (IssueAIJob, bool, error) {
	job, err := scanIssueAIJob(
		tx.QueryRowContext(
			ctx,
			bind(s.dialect, `SELECT `+issueAIJobSelectCols+` FROM issue_ai_jobs WHERE lifecycle_event_id = ?`),
			lifecycleEventID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IssueAIJob{}, false, nil
	}
	if err != nil {
		return IssueAIJob{}, false, fmt.Errorf(
			"lookup issue AI job by lifecycle_event_id %d: %w",
			lifecycleEventID,
			err,
		)
	}
	return job, true, nil
}

func (s *Store) findActiveIssueAIJobTx(ctx context.Context, tx *sql.Tx, issueID int) (IssueAIJob, bool, error) {
	job, err := scanIssueAIJob(
		tx.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT `+issueAIJobSelectCols+`
				FROM issue_ai_jobs
				WHERE issue_id = ? AND status IN ('pending', 'running')`,
			),
			issueID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IssueAIJob{}, false, nil
	}
	if err != nil {
		return IssueAIJob{}, false, fmt.Errorf("lookup active issue AI job for issue %d: %w", issueID, err)
	}
	return job, true, nil
}

func (s *Store) insertPendingIssueAIJobTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID, issueID int,
	trigger IssueAIJobTrigger,
	requestedBy *string,
	lifecycleEventID *int,
	maxAttempts, contextBudgetBytes int,
) (IssueAIJob, bool, error) {
	job, err := scanIssueAIJob(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`INSERT INTO issue_ai_jobs(
				project_id, issue_id, trigger, requested_by, lifecycle_event_id,
				status, context_cutoff_at, max_attempts, context_budget_bytes,
				attempts_used, prepare_failures, eligible_at, claim_epoch,
				created_at, updated_at
			) VALUES (
				?, ?, ?, ?, ?,
				?, CURRENT_TIMESTAMP, ?, ?,
				0, 0, CURRENT_TIMESTAMP, 0,
				CURRENT_TIMESTAMP, CURRENT_TIMESTAMP
			)
			ON CONFLICT DO NOTHING
			RETURNING `+issueAIJobSelectCols),
			projectID,
			issueID,
			string(trigger),
			requestedBy,
			lifecycleEventID,
			string(IssueAIJobStatusPending),
			maxAttempts,
			contextBudgetBytes,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return IssueAIJob{}, false, nil
	}
	if err != nil {
		if isForeignKeyViolation(err) {
			return IssueAIJob{}, false, &NotFoundError{Label: "issue"}
		}
		return IssueAIJob{}, false, fmt.Errorf("insert issue AI job: %w", err)
	}
	return job, true, nil
}

func (s *Store) lookupManualRequestTx(
	ctx context.Context,
	tx *sql.Tx,
	input CreateManualIssueAIJobInput,
) (CreateIssueAIJobResult, bool, error) {
	var storedIssueID, storedJobID int
	var storedCoalesced bool
	err := tx.QueryRowContext(
		ctx,
		bind(
			s.dialect,
			`SELECT issue_id, job_id, coalesced
			FROM issue_ai_job_requests
			WHERE project_id = ? AND actor = ? AND idempotency_key = ?`,
		),
		input.ProjectID,
		input.Actor,
		input.IdempotencyKey,
	).Scan(&storedIssueID, &storedJobID, &storedCoalesced)
	if errors.Is(err, sql.ErrNoRows) {
		return CreateIssueAIJobResult{}, false, nil
	}
	if err != nil {
		return CreateIssueAIJobResult{}, false, fmt.Errorf("lookup manual issue AI job request: %w", err)
	}
	if storedIssueID != input.IssueID {
		return CreateIssueAIJobResult{}, false, ErrIssueAIIdempotencyKeyConflict
	}
	job, err := scanIssueAIJob(
		tx.QueryRowContext(
			ctx,
			bind(s.dialect, `SELECT `+issueAIJobSelectCols+` FROM issue_ai_jobs WHERE id = ?`),
			storedJobID,
		),
	)
	if err != nil {
		return CreateIssueAIJobResult{}, false, fmt.Errorf(
			"load idempotent manual issue AI job %d: %w",
			storedJobID,
			err,
		)
	}
	return CreateIssueAIJobResult{
		Outcome:   IssueAICreateOutcomeIdempotentReplay,
		Job:       job,
		Coalesced: storedCoalesced,
	}, true, nil
}

func (s *Store) lockIssueAIJobTx(ctx context.Context, tx *sql.Tx, jobID int) (issueAIJobRecord, bool, error) {
	if jobID > math.MaxInt32 {
		return issueAIJobRecord{}, false, nil
	}
	query := `SELECT ` + issueAIJobWithLeaseSelectCols + ` FROM issue_ai_jobs WHERE id = ?`
	if s.dialect == dialect.Postgres {
		query += " FOR UPDATE"
	}
	rec, err := scanIssueAIJobWithLease(tx.QueryRowContext(ctx, bind(s.dialect, query), jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return issueAIJobRecord{}, false, nil
	}
	if err != nil {
		return issueAIJobRecord{}, false, fmt.Errorf("lock issue AI job %d: %w", jobID, err)
	}
	return rec, true, nil
}

func (s *Store) findIssueAIAttemptByEpochTx(
	ctx context.Context,
	tx *sql.Tx,
	jobID int,
	claimEpoch int64,
) (issueAIAttemptRecord, bool, error) {
	rec, err := scanIssueAIAttemptRecord(
		tx.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT `+issueAIAttemptSelectCols+` FROM issue_ai_attempts WHERE job_id = ? AND claim_epoch = ?`,
			),
			jobID,
			claimEpoch,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return issueAIAttemptRecord{}, false, nil
	}
	if err != nil {
		return issueAIAttemptRecord{}, false, fmt.Errorf("read attempt for job %d epoch %d: %w", jobID, claimEpoch, err)
	}
	return rec, true, nil
}

func (s *Store) lockIssueAIAttemptByIDTx(
	ctx context.Context,
	tx *sql.Tx,
	jobID, attemptID int,
) (issueAIAttemptRecord, bool, error) {
	if jobID > math.MaxInt32 || attemptID > math.MaxInt32 {
		return issueAIAttemptRecord{}, false, nil
	}
	query := `SELECT ` + issueAIAttemptSelectCols + ` FROM issue_ai_attempts WHERE id = ? AND job_id = ?`
	if s.dialect == dialect.Postgres {
		query += " FOR UPDATE"
	}
	rec, err := scanIssueAIAttemptRecord(tx.QueryRowContext(ctx, bind(s.dialect, query), attemptID, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return issueAIAttemptRecord{}, false, nil
	}
	if err != nil {
		return issueAIAttemptRecord{}, false, fmt.Errorf("lock attempt %d for job %d: %w", attemptID, jobID, err)
	}
	return rec, true, nil
}

func (s *Store) upsertIssueAIContextSnapshotTx(
	ctx context.Context,
	tx *sql.Tx,
	jobID int,
	input IssueAIContextSnapshotInput,
) (IssueAIContextSnapshot, bool, error) {
	snap, err := scanIssueAIContextSnapshot(
		tx.QueryRowContext(
			ctx,
			s.alertClockSQL(`INSERT INTO issue_ai_context_snapshots(
				job_id, context_text, digest, omission_manifest, context_bytes, created_at
			) VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(job_id) DO NOTHING
			RETURNING id, job_id, context_text, digest, omission_manifest, context_bytes, created_at`),
			jobID,
			input.ContextText,
			input.Digest,
			string(input.OmissionManifest),
			input.ContextBytes,
		),
	)
	if err == nil {
		return snap, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return IssueAIContextSnapshot{}, false, fmt.Errorf("insert context snapshot for job %d: %w", jobID, err)
	}

	existing, err := scanIssueAIContextSnapshot(
		tx.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT id, job_id, context_text, digest, omission_manifest, context_bytes, created_at
				FROM issue_ai_context_snapshots WHERE job_id = ?`,
			),
			jobID,
		),
	)
	if err != nil {
		return IssueAIContextSnapshot{}, false, fmt.Errorf("read existing context snapshot for job %d: %w", jobID, err)
	}
	return existing, false, nil
}

func (s *Store) loadOptionalSnapshotTx(
	ctx context.Context,
	tx *sql.Tx,
	jobID int,
) (*IssueAIContextSnapshot, error) {
	snap, err := scanIssueAIContextSnapshot(
		tx.QueryRowContext(
			ctx,
			bind(
				s.dialect,
				`SELECT id, job_id, context_text, digest, omission_manifest, context_bytes, created_at
				FROM issue_ai_context_snapshots WHERE job_id = ?`,
			),
			jobID,
		),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read context snapshot for job %d: %w", jobID, err)
	}
	return &snap, nil
}

// cancelIssueAIJobIDsTx updates issue_ai_jobs first and then issue_ai_attempts
// in a separate statement, chunked in ascending id order.
func (s *Store) cancelIssueAIJobIDsTx(
	ctx context.Context,
	tx *sql.Tx,
	ids []int,
	terminalReason string,
) (cancelledJobs, cancelledAttempts int64, err error) {
	for start := 0; start < len(ids); start += issueAIJobUpdateChunkSize {
		end := min(start+issueAIJobUpdateChunkSize, len(ids))
		chunk := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")

		jobArgs := make([]any, 0, len(chunk)+2)
		jobArgs = append(jobArgs, string(IssueAIJobStatusCancelled), terminalReason)
		for _, id := range chunk {
			jobArgs = append(jobArgs, id)
		}
		jobRes, execErr := tx.ExecContext(
			ctx,
			s.alertClockSQL(`UPDATE issue_ai_jobs
				SET status = ?,
				    terminal_reason = ?,
				    claim_owner = NULL,
				    lease_until = NULL,
				    finished_at = CURRENT_TIMESTAMP,
				    updated_at = CURRENT_TIMESTAMP
				WHERE id IN (`+placeholders+`) AND status IN ('pending', 'running')`),
			jobArgs...,
		)
		if execErr != nil {
			return 0, 0, fmt.Errorf("cancel issue AI jobs batch: %w", execErr)
		}
		jCount, rowsErr := jobRes.RowsAffected()
		if rowsErr != nil {
			return 0, 0, fmt.Errorf("count cancelled issue AI jobs: %w", rowsErr)
		}
		cancelledJobs += jCount

		attArgs := make([]any, 0, len(chunk)+2)
		attArgs = append(attArgs, string(IssueAIAttemptStatusCancelled))
		for _, id := range chunk {
			attArgs = append(attArgs, id)
		}
		attArgs = append(attArgs, string(IssueAIAttemptStatusRunning))
		attRes, execErr := tx.ExecContext(
			ctx,
			s.alertClockSQL(`UPDATE issue_ai_attempts
				SET status = ?,
				    finished_at = CURRENT_TIMESTAMP
				WHERE job_id IN (`+placeholders+`) AND status = ?`),
			attArgs...,
		)
		if execErr != nil {
			return 0, 0, fmt.Errorf("cancel issue AI attempts batch: %w", execErr)
		}
		aCount, rowsErr := attRes.RowsAffected()
		if rowsErr != nil {
			return 0, 0, fmt.Errorf("count cancelled issue AI attempts: %w", rowsErr)
		}
		cancelledAttempts += aCount
	}
	return cancelledJobs, cancelledAttempts, nil
}

// --- Scanners ---

func scanIssueAIJob(scanner rowScanner) (IssueAIJob, error) {
	var job IssueAIJob
	var trigger, status string
	var requestedBy, terminalReason, noticeState sql.NullString
	var lifecycleEventID sql.NullInt64
	var startedAt, finishedAt sql.NullTime
	if err := scanner.Scan(
		&job.ID,
		&job.ProjectID,
		&job.IssueID,
		&trigger,
		&requestedBy,
		&lifecycleEventID,
		&status,
		&terminalReason,
		&job.ContextCutoffAt,
		&job.MaxAttempts,
		&job.ContextBudgetBytes,
		&job.AttemptsUsed,
		&job.PrepareFailures,
		&job.EligibleAt,
		&noticeState,
		&job.CreatedAt,
		&startedAt,
		&finishedAt,
		&job.UpdatedAt,
	); err != nil {
		return IssueAIJob{}, err
	}
	job.Trigger = IssueAIJobTrigger(trigger)
	job.Status = IssueAIJobStatus(status)
	if requestedBy.Valid {
		v := requestedBy.String
		job.RequestedBy = &v
	}
	if lifecycleEventID.Valid {
		v := int(lifecycleEventID.Int64)
		job.LifecycleEventID = &v
	}
	if terminalReason.Valid {
		v := terminalReason.String
		job.TerminalReason = &v
	}
	if noticeState.Valid {
		v := IssueAICompletionNoticeState(noticeState.String)
		job.CompletionNoticeState = &v
	}
	job.ContextCutoffAt = job.ContextCutoffAt.UTC()
	job.EligibleAt = job.EligibleAt.UTC()
	job.CreatedAt = job.CreatedAt.UTC()
	job.UpdatedAt = job.UpdatedAt.UTC()
	if startedAt.Valid {
		t := startedAt.Time.UTC()
		job.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		job.FinishedAt = &t
	}
	return job, nil
}

func scanIssueAIJobWithLease(scanner rowScanner) (issueAIJobRecord, error) {
	var rec issueAIJobRecord
	var trigger, status string
	var requestedBy, terminalReason, noticeState, claimOwner sql.NullString
	var lifecycleEventID sql.NullInt64
	var startedAt, finishedAt, leaseUntil sql.NullTime
	if err := scanner.Scan(
		&rec.job.ID,
		&rec.job.ProjectID,
		&rec.job.IssueID,
		&trigger,
		&requestedBy,
		&lifecycleEventID,
		&status,
		&terminalReason,
		&rec.job.ContextCutoffAt,
		&rec.job.MaxAttempts,
		&rec.job.ContextBudgetBytes,
		&rec.job.AttemptsUsed,
		&rec.job.PrepareFailures,
		&rec.job.EligibleAt,
		&noticeState,
		&rec.job.CreatedAt,
		&startedAt,
		&finishedAt,
		&rec.job.UpdatedAt,
		&claimOwner,
		&rec.claimEpoch,
		&leaseUntil,
	); err != nil {
		return issueAIJobRecord{}, err
	}
	rec.job.Trigger = IssueAIJobTrigger(trigger)
	rec.job.Status = IssueAIJobStatus(status)
	if requestedBy.Valid {
		v := requestedBy.String
		rec.job.RequestedBy = &v
	}
	if lifecycleEventID.Valid {
		v := int(lifecycleEventID.Int64)
		rec.job.LifecycleEventID = &v
	}
	if terminalReason.Valid {
		v := terminalReason.String
		rec.job.TerminalReason = &v
	}
	if noticeState.Valid {
		v := IssueAICompletionNoticeState(noticeState.String)
		rec.job.CompletionNoticeState = &v
	}
	rec.job.ContextCutoffAt = rec.job.ContextCutoffAt.UTC()
	rec.job.EligibleAt = rec.job.EligibleAt.UTC()
	rec.job.CreatedAt = rec.job.CreatedAt.UTC()
	rec.job.UpdatedAt = rec.job.UpdatedAt.UTC()
	if startedAt.Valid {
		t := startedAt.Time.UTC()
		rec.job.StartedAt = &t
	}
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		rec.job.FinishedAt = &t
	}
	if claimOwner.Valid {
		v := claimOwner.String
		rec.claimOwner = &v
	}
	if leaseUntil.Valid {
		t := leaseUntil.Time.UTC()
		rec.leaseUntil = &t
	}
	return rec, nil
}

func scanIssueAIContextSnapshot(scanner rowScanner) (IssueAIContextSnapshot, error) {
	var snap IssueAIContextSnapshot
	var manifest []byte
	if err := scanner.Scan(
		&snap.ID,
		&snap.JobID,
		&snap.ContextText,
		&snap.Digest,
		&manifest,
		&snap.ContextBytes,
		&snap.CreatedAt,
	); err != nil {
		return IssueAIContextSnapshot{}, err
	}
	snap.OmissionManifest = append(json.RawMessage(nil), manifest...)
	snap.CreatedAt = snap.CreatedAt.UTC()
	return snap, nil
}

func scanIssueAIAttemptRecord(scanner rowScanner) (issueAIAttemptRecord, error) {
	var rec issueAIAttemptRecord
	var status string
	var errorClass, errorMessage sql.NullString
	var httpStatus sql.NullInt64
	var messages, modelParams []byte
	var thinkingConfig, toolCalls sql.NullString
	var responseContent, responseReasoning, rawUsage sql.NullString
	var inputTokens, outputTokens, totalTokens, reasoningTokens, cacheReadTokens, cacheCreationTokens sql.NullInt64
	var providerRequestID, finishReason, parseError sql.NullString
	var finishedAt, nextRetryAt sql.NullTime
	if err := scanner.Scan(
		&rec.attempt.ID,
		&rec.attempt.JobID,
		&rec.attempt.Seq,
		&rec.claimEpoch,
		&status,
		&errorClass,
		&errorMessage,
		&httpStatus,
		&rec.attempt.SystemPrompt,
		&messages,
		&modelParams,
		&rec.attempt.Provider,
		&rec.attempt.Model,
		&thinkingConfig,
		&rec.attempt.BaseURL,
		&rec.attempt.Protocol,
		&rec.attempt.ConnectTimeoutSeconds,
		&rec.attempt.TotalTimeoutSeconds,
		&rec.attempt.MaxResponseBytes,
		&responseContent,
		&responseReasoning,
		&toolCalls,
		&rawUsage,
		&inputTokens,
		&outputTokens,
		&totalTokens,
		&reasoningTokens,
		&cacheReadTokens,
		&cacheCreationTokens,
		&providerRequestID,
		&finishReason,
		&parseError,
		&rec.attempt.EventsIncomplete,
		&rec.attempt.StartedAt,
		&finishedAt,
		&nextRetryAt,
	); err != nil {
		return issueAIAttemptRecord{}, err
	}
	rec.attempt.Status = IssueAIAttemptStatus(status)
	rec.attempt.ErrorClass = nullStringPtr(errorClass)
	rec.attempt.ErrorMessage = nullStringPtr(errorMessage)
	if httpStatus.Valid {
		v := int(httpStatus.Int64)
		rec.attempt.HTTPStatus = &v
	}
	rec.attempt.Messages = append(json.RawMessage(nil), messages...)
	rec.attempt.ModelParams = append(json.RawMessage(nil), modelParams...)
	if thinkingConfig.Valid {
		rec.attempt.ThinkingConfig = json.RawMessage(thinkingConfig.String)
	}
	rec.attempt.ResponseContent = nullStringPtr(responseContent)
	rec.attempt.ResponseReasoning = nullStringPtr(responseReasoning)
	if toolCalls.Valid {
		rec.attempt.ToolCalls = json.RawMessage(toolCalls.String)
	}
	rec.attempt.RawUsage = nullStringPtr(rawUsage)
	rec.attempt.InputTokens = nullInt64Ptr(inputTokens)
	rec.attempt.OutputTokens = nullInt64Ptr(outputTokens)
	rec.attempt.TotalTokens = nullInt64Ptr(totalTokens)
	rec.attempt.ReasoningTokens = nullInt64Ptr(reasoningTokens)
	rec.attempt.CacheReadTokens = nullInt64Ptr(cacheReadTokens)
	rec.attempt.CacheCreationTokens = nullInt64Ptr(cacheCreationTokens)
	rec.attempt.ProviderRequestID = nullStringPtr(providerRequestID)
	rec.attempt.FinishReason = nullStringPtr(finishReason)
	rec.attempt.ParseError = nullStringPtr(parseError)
	rec.attempt.StartedAt = rec.attempt.StartedAt.UTC()
	if finishedAt.Valid {
		t := finishedAt.Time.UTC()
		rec.attempt.FinishedAt = &t
	}
	if nextRetryAt.Valid {
		t := nextRetryAt.Time.UTC()
		rec.attempt.NextRetryAt = &t
	}
	return rec, nil
}

// --- Validation & DB error helpers ---

func validateIssueAIOwner(owner string) error {
	if owner == "" || strings.TrimSpace(owner) != owner || len(owner) > IssueAIMaxOwnerLength {
		return fmt.Errorf(
			"%w: owner must be non-empty, trimmed, and at most %d bytes",
			ErrIssueAIInvalidInput,
			IssueAIMaxOwnerLength,
		)
	}
	return validateIssueAIText(owner)
}

func validateSweepInput(input *SweepIssueAIJobsInput) error {
	if input.BatchSize <= 0 || input.BatchSize > math.MaxInt32 {
		return fmt.Errorf(
			"%w: batch_size must be between 1 and %d",
			ErrIssueAIInvalidInput,
			math.MaxInt32,
		)
	}
	if input.LeaseLostBackoff == nil && input.LeaseLostRetryDelay <= 0 {
		return fmt.Errorf(
			"%w: lease_lost_retry_delay or lease_lost_backoff is required",
			ErrIssueAIInvalidInput,
		)
	}
	if input.PrepareFailureBackoff == nil && input.PrepareFailureRetryDelay <= 0 {
		return fmt.Errorf(
			"%w: prepare_failure_retry_delay or prepare_failure_backoff is required",
			ErrIssueAIInvalidInput,
		)
	}
	return nil
}

func resolveSweepDelay(fn func(int) time.Duration, fallback time.Duration, count int) (time.Duration, error) {
	delay := fallback
	if fn != nil {
		delay = fn(count)
	}
	if delay <= 0 {
		return 0, fmt.Errorf("%w: sweep retry delay must be positive", ErrIssueAIInvalidInput)
	}
	return delay, nil
}

func validateIssueAIContextSnapshotInput(snap IssueAIContextSnapshotInput) error {
	if strings.TrimSpace(snap.ContextText) == "" ||
		strings.TrimSpace(snap.Digest) == "" ||
		snap.ContextBytes <= 0 || snap.ContextBytes > math.MaxInt32 {
		return fmt.Errorf(
			"%w: non-blank context_text, digest, and 32-bit positive context_bytes are required",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIText(snap.ContextText); err != nil {
		return err
	}
	if err := validateIssueAIText(snap.Digest); err != nil {
		return err
	}
	return validateIssueAIJSON(snap.OmissionManifest)
}

func validateIssueAIAttemptInvocationInput(inv IssueAIAttemptInvocationInput) error {
	if inv.Provider == "" || inv.Model == "" || inv.BaseURL == "" || inv.Protocol == "" {
		return fmt.Errorf(
			"%w: provider, model, base_url, and protocol are required",
			ErrIssueAIInvalidInput,
		)
	}
	if inv.ConnectTimeoutSeconds <= 0 || inv.ConnectTimeoutSeconds > math.MaxInt32 ||
		inv.TotalTimeoutSeconds <= 0 || inv.TotalTimeoutSeconds > math.MaxInt32 ||
		inv.MaxResponseBytes <= 0 || inv.MaxResponseBytes > math.MaxInt32 {
		return fmt.Errorf(
			"%w: connect_timeout_seconds, total_timeout_seconds, and max_response_bytes must be positive 32-bit integers",
			ErrIssueAIInvalidInput,
		)
	}
	for _, s := range []string{inv.SystemPrompt, inv.Provider, inv.Model, inv.BaseURL, inv.Protocol} {
		if err := validateIssueAIText(s); err != nil {
			return err
		}
	}
	if err := validateIssueAIJSON(inv.Messages); err != nil {
		return err
	}
	if err := validateIssueAIJSON(inv.ModelParams); err != nil {
		return err
	}
	if len(inv.ThinkingConfig) > 0 {
		if err := validateIssueAIJSON(inv.ThinkingConfig); err != nil {
			return err
		}
	}
	return nil
}

func validateCompleteIssueAIAttemptInput(input CompleteIssueAIAttemptInput) error {
	if input.JobID <= 0 || input.AttemptID <= 0 || input.ClaimEpoch <= 0 {
		return fmt.Errorf(
			"%w: job_id, attempt_id, and claim_epoch must be positive",
			ErrIssueAIInvalidInput,
		)
	}
	if err := validateIssueAIOwner(input.Owner); err != nil {
		return err
	}
	if input.HTTPStatus != nil && (*input.HTTPStatus < 100 || *input.HTTPStatus > 999) {
		return fmt.Errorf("%w: http_status must be between 100 and 999", ErrIssueAIInvalidInput)
	}
	for _, tok := range []*int64{
		input.InputTokens,
		input.OutputTokens,
		input.TotalTokens,
		input.ReasoningTokens,
		input.CacheReadTokens,
		input.CacheCreationTokens,
	} {
		if tok != nil && *tok < 0 {
			return fmt.Errorf("%w: token counts must be non-negative", ErrIssueAIInvalidInput)
		}
	}
	for _, textPtr := range []*string{
		input.ResponseContent,
		input.ResponseReasoning,
		input.RawUsage,
		input.ProviderRequestID,
		input.FinishReason,
		input.ParseError,
		input.ErrorMessage,
	} {
		if textPtr != nil {
			if err := validateIssueAIText(*textPtr); err != nil {
				return err
			}
		}
	}
	if input.ErrorMessage != nil && utf8.RuneCountInString(*input.ErrorMessage) > IssueAIMaxErrorMessageRunes {
		return fmt.Errorf(
			"%w: error_message exceeds %d characters",
			ErrIssueAIInvalidInput,
			IssueAIMaxErrorMessageRunes,
		)
	}
	if len(input.ToolCalls) > 0 {
		if err := validateIssueAIJSON(input.ToolCalls); err != nil {
			return err
		}
	}
	switch input.Kind {
	case IssueAICompleteSuccess:
		if err := validateIssueAIJSONObject(input.Projection); err != nil {
			return err
		}
	case IssueAICompleteRetryableFailure:
		if strings.TrimSpace(input.ErrorClass) == "" || strings.TrimSpace(input.TerminalReason) == "" {
			return fmt.Errorf(
				"%w: retryable failure requires error_class and fallback terminal_reason",
				ErrIssueAIInvalidInput,
			)
		}
		if input.RetryDelay < 0 {
			return fmt.Errorf("%w: retry_delay must be non-negative", ErrIssueAIInvalidInput)
		}
		if err := validateIssueAIText(input.ErrorClass); err != nil {
			return err
		}
		if err := validateIssueAIText(input.TerminalReason); err != nil {
			return err
		}
	case IssueAICompleteTerminalFailure:
		if strings.TrimSpace(input.ErrorClass) == "" || strings.TrimSpace(input.TerminalReason) == "" {
			return fmt.Errorf(
				"%w: terminal failure requires error_class and terminal_reason",
				ErrIssueAIInvalidInput,
			)
		}
		if err := validateIssueAIText(input.ErrorClass); err != nil {
			return err
		}
		if err := validateIssueAIText(input.TerminalReason); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unsupported completion kind %q", ErrIssueAIInvalidInput, input.Kind)
	}
	return nil
}

func validateIssueAIText(s string) error {
	if !utf8.ValidString(s) || strings.ContainsRune(s, '\x00') {
		return ErrIssueAIInvalidText
	}
	return nil
}

func validateIssueAIJSON(raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("%w: JSON value must be non-empty", ErrIssueAIInvalidInput)
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return ErrIssueAIInvalidText
	}
	if !json.Valid(raw) {
		return fmt.Errorf("%w: invalid JSON payload", ErrIssueAIInvalidInput)
	}
	if err := scanIssueAIJSONSafety(raw); err != nil {
		return err
	}
	return nil
}

func validateIssueAIJSONObject(raw json.RawMessage) error {
	if err := validateIssueAIJSON(raw); err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: projection must be a JSON object", ErrIssueAIInvalidInput)
	}
	return nil
}

// scanIssueAIJSONSafety validates an already-well-formed JSON document for
// cross-dialect PostgreSQL JSONB safety:
//   - rejects \u0000 escapes inside string literals (PG SQLSTATE 22P05)
//   - rejects unpaired UTF-16 surrogate escapes (lone high/low or reversed pair;
//     PG SQLSTATE 22P02), while accepting properly paired surrogates and escaped
//     backslashes (e.g. \\ud83d)
//   - rejects JSON number tokens whose base-10 exponent magnitude or integer/
//     fraction digit count exceeds IssueAIMaxJSONNumberExponent (PG SQLSTATE 22003)
func scanIssueAIJSONSafety(raw []byte) error {
	inString := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inString {
			if ch == '"' {
				inString = false
				continue
			}
			if ch != '\\' {
				continue
			}
			if i+1 >= len(raw) {
				return ErrIssueAIInvalidText
			}
			if raw[i+1] != 'u' {
				// Escaped character such as \\, \", \n, \/; skip it so \\ud83d
				// is treated as a literal backslash followed by plain text.
				i++
				continue
			}
			u1, ok := parseJSONHex4(raw, i+2)
			if !ok {
				return ErrIssueAIInvalidText
			}
			if u1 == 0 {
				return ErrIssueAIInvalidText
			}
			if u1 >= 0xD800 && u1 <= 0xDBFF {
				// High surrogate must be immediately followed by a low surrogate.
				if i+11 >= len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
					return ErrIssueAIInvalidText
				}
				u2, ok2 := parseJSONHex4(raw, i+8)
				if !ok2 || u2 < 0xDC00 || u2 > 0xDFFF {
					return ErrIssueAIInvalidText
				}
				i += 11
				continue
			}
			if u1 >= 0xDC00 && u1 <= 0xDFFF {
				// Unpaired low surrogate (including reversed surrogate pair).
				return ErrIssueAIInvalidText
			}
			i += 5
			continue
		}

		if ch == '"' {
			inString = true
			continue
		}
		if ch == '-' || (ch >= '0' && ch <= '9') {
			endIdx, numErr := validateJSONNumberToken(raw, i)
			if numErr != nil {
				return numErr
			}
			i = endIdx - 1
		}
	}
	return nil
}

func parseJSONHex4(raw []byte, start int) (uint16, bool) {
	if start+4 > len(raw) {
		return 0, false
	}
	var val uint16
	for k := 0; k < 4; k++ {
		c := raw[start+k]
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint16(c-'A') + 10
		default:
			return 0, false
		}
		val = (val << 4) | d
	}
	return val, true
}

func validateJSONNumberToken(raw []byte, start int) (int, error) {
	i := start
	if i < len(raw) && raw[i] == '-' {
		i++
	}
	intDigits := 0
	for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
		intDigits++
		i++
	}
	fracDigits := 0
	if i < len(raw) && raw[i] == '.' {
		i++
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			fracDigits++
			i++
		}
	}
	expVal := 0
	if i < len(raw) && (raw[i] == 'e' || raw[i] == 'E') {
		i++
		if i < len(raw) && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			if expVal <= IssueAIMaxJSONNumberExponent {
				expVal = expVal*10 + int(raw[i]-'0')
			}
			i++
		}
	}
	if expVal > IssueAIMaxJSONNumberExponent ||
		intDigits > IssueAIMaxJSONNumberExponent ||
		fracDigits > IssueAIMaxJSONNumberExponent {
		return i, ErrIssueAIInvalidText
	}
	return i, nil
}

func wrapIssueAIDeadlockErr(ctx context.Context, op string, jobID int, err error) error {
	if err == nil || errors.Is(err, ErrIssueAIRetryableDeadlock) {
		return err
	}
	if !isPostgresDeadlock(err) {
		return err
	}
	if jobID > 0 {
		slog.WarnContext(ctx, "issue AI write deadlocked on PostgreSQL",
			"operation", op, "job_id", jobID, "error", err)
	} else {
		slog.WarnContext(ctx, "issue AI write deadlocked on PostgreSQL",
			"operation", op, "error", err)
	}
	return fmt.Errorf("%w: %w", ErrIssueAIRetryableDeadlock, err)
}

func nullableNonEmptyStringPtr(s *string) any {
	if s == nil || *s == "" {
		return nil
	}
	return *s
}

func nullStringPtr(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

func nullInt64Ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func hashIssueAIOwner(owner string) int32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(owner))
	return int32(h.Sum32())
}

func isPostgresDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}
