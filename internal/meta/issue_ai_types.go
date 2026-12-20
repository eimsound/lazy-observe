package meta

import (
	"encoding/json"
	"errors"
	"time"
)

// IssueAIJobTrigger identifies how an Issue AI analysis job was created.
type IssueAIJobTrigger string

const (
	IssueAIJobTriggerAutomatic IssueAIJobTrigger = "automatic"
	IssueAIJobTriggerManual    IssueAIJobTrigger = "manual"
)

// AllIssueAIJobTriggers returns the canonical list of valid job triggers.
func AllIssueAIJobTriggers() []IssueAIJobTrigger {
	return []IssueAIJobTrigger{
		IssueAIJobTriggerAutomatic,
		IssueAIJobTriggerManual,
	}
}

// IssueAIJobStatus is the durable lifecycle state of an Issue AI analysis job.
type IssueAIJobStatus string

const (
	IssueAIJobStatusPending   IssueAIJobStatus = "pending"
	IssueAIJobStatusRunning   IssueAIJobStatus = "running"
	IssueAIJobStatusSucceeded IssueAIJobStatus = "succeeded"
	IssueAIJobStatusFailed    IssueAIJobStatus = "failed"
	IssueAIJobStatusCancelled IssueAIJobStatus = "cancelled"
)

// AllIssueAIJobStatuses returns the canonical list of valid job statuses.
func AllIssueAIJobStatuses() []IssueAIJobStatus {
	return []IssueAIJobStatus{
		IssueAIJobStatusPending,
		IssueAIJobStatusRunning,
		IssueAIJobStatusSucceeded,
		IssueAIJobStatusFailed,
		IssueAIJobStatusCancelled,
	}
}

// IsTerminal reports whether the job status is a final state.
func (s IssueAIJobStatus) IsTerminal() bool {
	return s == IssueAIJobStatusSucceeded || s == IssueAIJobStatusFailed || s == IssueAIJobStatusCancelled
}

// IssueAICompletionNoticeState tracks whether a succeeded automatic Issue AI
// job has a pending, enqueued, or skipped completion notification.
type IssueAICompletionNoticeState string

const (
	IssueAICompletionNoticePending  IssueAICompletionNoticeState = "pending"
	IssueAICompletionNoticeEnqueued IssueAICompletionNoticeState = "enqueued"
	IssueAICompletionNoticeSkipped  IssueAICompletionNoticeState = "skipped"
)

// AllIssueAICompletionNoticeStates returns the canonical list of valid
// completion notice states.
func AllIssueAICompletionNoticeStates() []IssueAICompletionNoticeState {
	return []IssueAICompletionNoticeState{
		IssueAICompletionNoticePending,
		IssueAICompletionNoticeEnqueued,
		IssueAICompletionNoticeSkipped,
	}
}

// IssueAIAttemptStatus is the durable outcome state of one model invocation
// attempt within an Issue AI analysis job.
type IssueAIAttemptStatus string

const (
	IssueAIAttemptStatusRunning   IssueAIAttemptStatus = "running"
	IssueAIAttemptStatusSucceeded IssueAIAttemptStatus = "succeeded"
	IssueAIAttemptStatusFailed    IssueAIAttemptStatus = "failed"
	IssueAIAttemptStatusLeaseLost IssueAIAttemptStatus = "lease_lost"
	IssueAIAttemptStatusCancelled IssueAIAttemptStatus = "cancelled"
)

// AllIssueAIAttemptStatuses returns the canonical list of valid attempt statuses.
func AllIssueAIAttemptStatuses() []IssueAIAttemptStatus {
	return []IssueAIAttemptStatus{
		IssueAIAttemptStatusRunning,
		IssueAIAttemptStatusSucceeded,
		IssueAIAttemptStatusFailed,
		IssueAIAttemptStatusLeaseLost,
		IssueAIAttemptStatusCancelled,
	}
}

// IssueAIAttemptEventKind distinguishes reasoning vs content stream chunks.
type IssueAIAttemptEventKind string

const (
	IssueAIAttemptEventKindReasoning IssueAIAttemptEventKind = "reasoning"
	IssueAIAttemptEventKindContent   IssueAIAttemptEventKind = "content"
)

// AllIssueAIAttemptEventKinds returns the canonical list of valid attempt event
// kinds.
func AllIssueAIAttemptEventKinds() []IssueAIAttemptEventKind {
	return []IssueAIAttemptEventKind{
		IssueAIAttemptEventKindReasoning,
		IssueAIAttemptEventKindContent,
	}
}

// AIAgentMode identifies whether a registered Issue AI agent runs embedded in
// the gateway process or as an external process.
type AIAgentMode string

const (
	AIAgentModeEmbedded AIAgentMode = "embedded"
	AIAgentModeExternal AIAgentMode = "external"
)

// AllAIAgentModes returns the canonical list of valid agent registration modes.
func AllAIAgentModes() []AIAgentMode {
	return []AIAgentMode{
		AIAgentModeEmbedded,
		AIAgentModeExternal,
	}
}

// Canonical Issue AI terminal reasons, error classes, and plan-defined limits
// (.agents/docs/plans/issue-ai-analysis.md, ADR 0019).
const (
	IssueAITerminalReasonAgentUnavailable   = "agent_unavailable"
	IssueAITerminalReasonContextUnavailable = "context_unavailable"
	IssueAITerminalReasonLeaseLost          = "lease_lost"
	IssueAITerminalReasonAIDisabled         = "ai_disabled"
	IssueAITerminalReasonUserCancelled      = "user_cancelled"
	IssueAITerminalReasonBudgetExhausted    = "budget_exhausted"

	IssueAIErrorClassConfigurationChanged = "configuration_changed"

	// IssueAIDailyLimitWindow is the 24-hour database-clock sliding window for
	// per-project automatic Issue AI daily limits (plan: "近 24 小时的自动任务数").
	IssueAIDailyLimitWindow = 24 * time.Hour

	// IssueAIPendingMaxWait is the 24-hour database-clock age limit on
	// eligible_at before a pending job is terminated as cancelled/agent_unavailable
	// (plan & ADR 0019 item 5).
	IssueAIPendingMaxWait = 24 * time.Hour

	// IssueAIMaxPrepareFailures is the plan/ADR 0019 limit of 10 context
	// preparation / pre-attempt lease failures before terminating as
	// failed/context_unavailable.
	IssueAIMaxPrepareFailures = 10

	// IssueAISQLiteMaxPerAgentConcurrency is the plan/ADR 0019 cap of 8
	// concurrent running jobs per Agent when the metadata dialect is SQLite.
	IssueAISQLiteMaxPerAgentConcurrency = 8

	// IssueAIMaxErrorMessageRunes matches the database CHECK constraint
	// length(error_message) <= 4096 on issue_ai_attempts.
	IssueAIMaxErrorMessageRunes = 4096

	// DefaultIssueAISweepBatchSize bounds each sweep batch inside Sweep and Claim.
	DefaultIssueAISweepBatchSize = 64

	// IssueAIMaxOwnerLength bounds claim_owner values.
	IssueAIMaxOwnerLength = 255

	// IssueAIMaxIdempotencyKeyBytes bounds manual request idempotency_key length
	// in bytes (1..255) so both SQLite and PostgreSQL B-tree indexes reject
	// oversized keys identically with ErrIssueAIInvalidInput.
	IssueAIMaxIdempotencyKeyBytes = 255

	// IssueAIMaxActorBytes bounds actor and updated_by identifiers in bytes
	// (at most 255) identically on both dialects.
	IssueAIMaxActorBytes = 255

	// IssueAIMaxJSONNumberExponent bounds the base-10 exponent magnitude and
	// integer/fraction digit counts of any JSON number token stored in JSONB
	// columns. PostgreSQL's jsonb numeric type rejects extreme exponents (such as
	// 1e200000 or 1e-20000) with SQLSTATE 22003 while SQLite accepts arbitrary
	// JSON text; capping at 1000 accepts all IEEE-754 float64 values and 64-bit
	// integers while rejecting extreme exponents identically on both dialects
	// with ErrIssueAIInvalidText.
	IssueAIMaxJSONNumberExponent = 1000
)

var (
	// ErrIssueAIInvalidInput reports an invalid parameter passed to an Issue AI
	// storage operation.
	ErrIssueAIInvalidInput = errors.New("invalid issue AI input")

	// ErrIssueAIInvalidText reports text or JSON input containing NUL bytes,
	// JSON \u0000 escapes, unpaired UTF-16 surrogate escapes, out-of-range JSON
	// numbers, or invalid UTF-8, rejected identically on both SQLite and
	// PostgreSQL.
	ErrIssueAIInvalidText = errors.New(
		`issue AI text contains invalid UTF-8, NUL, unpaired surrogate, or out-of-range JSON number`,
	)

	// ErrIssueAIIdempotencyKeyConflict reports that a manual request reused an
	// existing (project_id, actor, idempotency_key) for a different issue
	// (mapped to HTTP 409 by the gateway).
	ErrIssueAIIdempotencyKeyConflict = errors.New("issue AI idempotency key already used for a different issue")

	// ErrIssueAIRetryableDeadlock reports a PostgreSQL deadlock (SQLSTATE 40P01)
	// on an Issue AI write operation; the transaction was rolled back and callers
	// may retry according to their retry policy.
	ErrIssueAIRetryableDeadlock = errors.New("issue AI write deadlocked on PostgreSQL (retryable)")

	// ErrIssueAIContextSnapshotMismatch reports that StartIssueAIAttempt received
	// a non-nil snapshot whose context_text or digest differs from the context
	// snapshot already stored for the job.
	ErrIssueAIContextSnapshotMismatch = errors.New("issue AI context snapshot does not match stored snapshot")
)

// IssueAIJob is the reader-safe durable state of an Issue AI analysis job.
// Internal fencing fields (claim_owner, claim_epoch, lease_until) are omitted
// so read APIs cannot leak coordination metadata (ADR 0019).
type IssueAIJob struct {
	ID                    int
	ProjectID             int
	IssueID               int
	Trigger               IssueAIJobTrigger
	RequestedBy           *string
	LifecycleEventID      *int
	Status                IssueAIJobStatus
	TerminalReason        *string
	ContextCutoffAt       time.Time
	MaxAttempts           int
	ContextBudgetBytes    int
	AttemptsUsed          int
	PrepareFailures       int
	EligibleAt            time.Time
	CompletionNoticeState *IssueAICompletionNoticeState
	CreatedAt             time.Time
	StartedAt             *time.Time
	FinishedAt            *time.Time
	UpdatedAt             time.Time
}

// IssueAIJobClaim pairs a claimed IssueAIJob with its internal fencing lease
// credentials returned by ClaimIssueAIJobs. ClaimOwner and ClaimEpoch are for
// Agent coordination and warning logs only, never for read APIs.
type IssueAIJobClaim struct {
	Job        IssueAIJob
	ClaimOwner string
	ClaimEpoch int64
	LeaseUntil time.Time
}

// IssueAIContextSnapshot is the immutable context snapshot stored for one job.
type IssueAIContextSnapshot struct {
	ID               int
	JobID            int
	ContextText      string
	Digest           string
	OmissionManifest json.RawMessage
	ContextBytes     int
	CreatedAt        time.Time
}

// IssueAIAttempt is the reader-safe invocation and outcome record of one model
// attempt. ClaimEpoch is intentionally omitted from this product DTO.
type IssueAIAttempt struct {
	ID                    int
	JobID                 int
	Seq                   int
	Status                IssueAIAttemptStatus
	ErrorClass            *string
	ErrorMessage          *string
	HTTPStatus            *int
	SystemPrompt          string
	Messages              json.RawMessage
	ModelParams           json.RawMessage
	Provider              string
	Model                 string
	ThinkingConfig        json.RawMessage
	BaseURL               string
	Protocol              string
	ConnectTimeoutSeconds int
	TotalTimeoutSeconds   int
	MaxResponseBytes      int
	ResponseContent       *string
	ResponseReasoning     *string
	ToolCalls             json.RawMessage
	RawUsage              *string
	InputTokens           *int64
	OutputTokens          *int64
	TotalTokens           *int64
	ReasoningTokens       *int64
	CacheReadTokens       *int64
	CacheCreationTokens   *int64
	ProviderRequestID     *string
	FinishReason          *string
	ParseError            *string
	EventsIncomplete      bool
	StartedAt             time.Time
	FinishedAt            *time.Time
	NextRetryAt           *time.Time
}

// IssueAIAttemptEvent is one committed stream chunk of an attempt.
type IssueAIAttemptEvent struct {
	ID        int64
	AttemptID int
	Seq       int
	Kind      IssueAIAttemptEventKind
	Data      string
	CreatedAt time.Time
}

// CreateIssueAIJobOutcome distinguishes job creation, coalescing, idempotent
// replay, and policy refusals (which are not errors).
type CreateIssueAIJobOutcome string

const (
	IssueAICreateOutcomeCreated                 CreateIssueAIJobOutcome = "created"
	IssueAICreateOutcomeCoalesced               CreateIssueAIJobOutcome = "coalesced"
	IssueAICreateOutcomeIdempotentReplay        CreateIssueAIJobOutcome = "idempotent_replay"
	IssueAICreateOutcomeDisabled                CreateIssueAIJobOutcome = "ai_disabled"
	IssueAICreateOutcomeProjectDisabled         CreateIssueAIJobOutcome = "project_disabled"
	IssueAICreateOutcomeDailyLimitReached       CreateIssueAIJobOutcome = "daily_limit_reached"
	IssueAICreateOutcomeDuplicateLifecycleEvent CreateIssueAIJobOutcome = "duplicate_lifecycle_event"
)

type CreateAutomaticIssueAIJobInput struct {
	ProjectID        int
	IssueID          int
	LifecycleEventID int
}

type CreateManualIssueAIJobInput struct {
	ProjectID      int
	IssueID        int
	Actor          string
	IdempotencyKey string
}

type CreateIssueAIJobResult struct {
	Outcome   CreateIssueAIJobOutcome
	Job       IssueAIJob
	Coalesced bool
}

type SweepIssueAIJobsInput struct {
	// BatchSize bounds each sub-sweep (expired running jobs and stale pending
	// jobs). Must be positive (no silent default).
	BatchSize int
	// LeaseLostRetryDelay is used when an expired running job with a running
	// attempt still has budget remaining and LeaseLostBackoff is nil.
	LeaseLostRetryDelay time.Duration
	// PrepareFailureRetryDelay is used when an expired running job without an
	// attempt has prepare_failures < 10 and PrepareFailureBackoff is nil.
	PrepareFailureRetryDelay time.Duration
	// Optional per-job backoff callbacks; when set, they override the fixed
	// durations above so callers can supply jittered exponential backoff.
	LeaseLostBackoff      func(attemptsUsed int) time.Duration
	PrepareFailureBackoff func(prepareFailures int) time.Duration
}

type SweepIssueAIJobsResult struct {
	LeaseLostRequeued       int
	LeaseLostFailed         int
	PrepareExpiredRequeued  int
	PrepareExpiredFailed    int
	PendingExpiredCancelled int
}

type ClaimIssueAIJobsInput struct {
	Owner                    string
	Limit                    int
	LeaseDuration            time.Duration
	MaxInFlightPerOwner      int
	LeaseLostRetryDelay      time.Duration
	PrepareFailureRetryDelay time.Duration
	LeaseLostBackoff         func(attemptsUsed int) time.Duration
	PrepareFailureBackoff    func(prepareFailures int) time.Duration
	SweepLimit               int
}

type ClaimIssueAIJobsResult struct {
	Claims        []IssueAIJobClaim
	LeaseDuration time.Duration
	AIDisabled    bool
	Swept         SweepIssueAIJobsResult
}

type IssueAIContextSnapshotInput struct {
	ContextText      string
	Digest           string
	OmissionManifest json.RawMessage
	ContextBytes     int
}

type IssueAIFenceOutcome string

const (
	IssueAIFenceOutcomeOK         IssueAIFenceOutcome = "ok"
	IssueAIFenceOutcomeCancelled  IssueAIFenceOutcome = "cancelled"
	IssueAIFenceOutcomeStaleEpoch IssueAIFenceOutcome = "stale_epoch"
	IssueAIFenceOutcomeAIDisabled IssueAIFenceOutcome = "ai_disabled"
)

type SaveIssueAIContextSnapshotInput struct {
	JobID      int
	Owner      string
	ClaimEpoch int64
	Snapshot   IssueAIContextSnapshotInput
}

type SaveIssueAIContextSnapshotResult struct {
	Outcome  IssueAIFenceOutcome
	Snapshot IssueAIContextSnapshot
	Created  bool
	Job      IssueAIJob
}

type IssueAIAttemptInvocationInput struct {
	SystemPrompt          string
	Messages              json.RawMessage
	ModelParams           json.RawMessage
	Provider              string
	Model                 string
	ThinkingConfig        json.RawMessage
	BaseURL               string
	Protocol              string
	ConnectTimeoutSeconds int
	TotalTimeoutSeconds   int
	MaxResponseBytes      int
}

type IssueAIStartAttemptOutcome string

const (
	IssueAIStartAttemptStarted         IssueAIStartAttemptOutcome = "started"
	IssueAIStartAttemptReplayed        IssueAIStartAttemptOutcome = "replayed"
	IssueAIStartAttemptBudgetExhausted IssueAIStartAttemptOutcome = "budget_exhausted"
	IssueAIStartAttemptCancelled       IssueAIStartAttemptOutcome = "cancelled"
	IssueAIStartAttemptStaleEpoch      IssueAIStartAttemptOutcome = "stale_epoch"
	IssueAIStartAttemptAIDisabled      IssueAIStartAttemptOutcome = "ai_disabled"
)

type StartIssueAIAttemptInput struct {
	JobID                 int
	Owner                 string
	ClaimEpoch            int64
	Snapshot              *IssueAIContextSnapshotInput
	Invocation            IssueAIAttemptInvocationInput
	BudgetExhaustedReason string
}

type StartIssueAIAttemptResult struct {
	Outcome  IssueAIStartAttemptOutcome
	Job      IssueAIJob
	Attempt  IssueAIAttempt
	Snapshot *IssueAIContextSnapshot
}

type IssueAIPrepareFailureOutcome string

const (
	IssueAIPrepareFailureRequeued              IssueAIPrepareFailureOutcome = "requeued"
	IssueAIPrepareFailureTerminated            IssueAIPrepareFailureOutcome = "terminated"
	IssueAIPrepareFailureCancelled             IssueAIPrepareFailureOutcome = "cancelled"
	IssueAIPrepareFailureStaleEpoch            IssueAIPrepareFailureOutcome = "stale_epoch"
	IssueAIPrepareFailureAttemptAlreadyStarted IssueAIPrepareFailureOutcome = "attempt_already_started"
)

type RecordIssueAIPrepareFailureInput struct {
	JobID      int
	Owner      string
	ClaimEpoch int64
	RetryDelay time.Duration
}

type RecordIssueAIPrepareFailureResult struct {
	Outcome IssueAIPrepareFailureOutcome
	Job     IssueAIJob
}

type IssueAIAttemptEventInput struct {
	Seq  int
	Kind IssueAIAttemptEventKind
	Data string
}

type IssueAIAppendEventsOutcome string

const (
	IssueAIAppendEventsOK             IssueAIAppendEventsOutcome = "ok"
	IssueAIAppendEventsCancelled      IssueAIAppendEventsOutcome = "cancelled"
	IssueAIAppendEventsStaleEpoch     IssueAIAppendEventsOutcome = "stale_epoch"
	IssueAIAppendEventsAttemptSettled IssueAIAppendEventsOutcome = "attempt_settled"
)

type AppendIssueAIAttemptEventsInput struct {
	JobID      int
	AttemptID  int
	Owner      string
	ClaimEpoch int64
	Events     []IssueAIAttemptEventInput
}

type AppendIssueAIAttemptEventsResult struct {
	Outcome    IssueAIAppendEventsOutcome
	Inserted   int
	Duplicates int
}

type IssueAIRenewOutcome string

const (
	IssueAIRenewOutcomeRenewed    IssueAIRenewOutcome = "renewed"
	IssueAIRenewOutcomeCancelled  IssueAIRenewOutcome = "cancelled"
	IssueAIRenewOutcomeStaleEpoch IssueAIRenewOutcome = "stale_epoch"
)

type RenewIssueAIJobLeaseInput struct {
	JobID         int
	Owner         string
	ClaimEpoch    int64
	LeaseDuration time.Duration
}

type RenewIssueAIJobLeaseResult struct {
	Outcome       IssueAIRenewOutcome
	LeaseDuration time.Duration
	Remaining     time.Duration
	LeaseUntil    time.Time
}

type IssueAICompleteKind string

const (
	IssueAICompleteSuccess          IssueAICompleteKind = "success"
	IssueAICompleteRetryableFailure IssueAICompleteKind = "retryable_failure"
	IssueAICompleteTerminalFailure  IssueAICompleteKind = "terminal_failure"
)

type IssueAICompleteOutcome string

const (
	IssueAICompleteOutcomeSettled        IssueAICompleteOutcome = "settled"
	IssueAICompleteOutcomeAlreadySettled IssueAICompleteOutcome = "already_settled"
	IssueAICompleteOutcomeCancelled      IssueAICompleteOutcome = "cancelled"
	IssueAICompleteOutcomeStaleEpoch     IssueAICompleteOutcome = "stale_epoch"
	IssueAICompleteOutcomeAIDisabled     IssueAICompleteOutcome = "ai_disabled"
)

type CompleteIssueAIAttemptInput struct {
	JobID               int
	AttemptID           int
	Owner               string
	ClaimEpoch          int64
	Kind                IssueAICompleteKind
	HTTPStatus          *int
	ResponseContent     *string
	ResponseReasoning   *string
	ToolCalls           json.RawMessage
	RawUsage            *string
	InputTokens         *int64
	OutputTokens        *int64
	TotalTokens         *int64
	ReasoningTokens     *int64
	CacheReadTokens     *int64
	CacheCreationTokens *int64
	ProviderRequestID   *string
	FinishReason        *string
	ParseError          *string
	EventsIncomplete    bool
	// Projection is the validated JSON object written to issues.ai_analysis on
	// IssueAICompleteSuccess.
	Projection json.RawMessage
	// ErrorClass, ErrorMessage, RetryDelay, and TerminalReason apply to failure
	// settlements.
	ErrorClass     string
	ErrorMessage   *string
	RetryDelay     time.Duration
	TerminalReason string
}

type CompleteIssueAIAttemptResult struct {
	Outcome                 IssueAICompleteOutcome
	Job                     IssueAIJob
	Attempt                 IssueAIAttempt
	Published               bool
	Requeued                bool
	CompletionNoticePending bool
}

type IssueAIReleaseOutcome string

const (
	IssueAIReleaseOutcomeReleased       IssueAIReleaseOutcome = "released"
	IssueAIReleaseOutcomeAttemptStarted IssueAIReleaseOutcome = "attempt_started"
	IssueAIReleaseOutcomeCancelled      IssueAIReleaseOutcome = "cancelled"
	IssueAIReleaseOutcomeStaleEpoch     IssueAIReleaseOutcome = "stale_epoch"
)

type ReleaseIssueAIJobInput struct {
	JobID      int
	Owner      string
	ClaimEpoch int64
}

type ReleaseIssueAIJobResult struct {
	Outcome IssueAIReleaseOutcome
	Job     IssueAIJob
}

type CancelIssueAIJobResult struct {
	Cancelled         bool
	CancelledAttempts int64
	Job               IssueAIJob
}

type CancelAllIssueAIJobsResult struct {
	CancelledJobs     int64
	CancelledAttempts int64
}

type IssueAICompletionNoticeTransitionResult struct {
	Transitioned         bool
	AlreadyInTargetState bool
	State                *IssueAICompletionNoticeState
}
