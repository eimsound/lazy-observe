package issueai

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

type AgentPortStore interface {
	GetAISettings(context.Context) (meta.AISettings, bool, error)
	GetIssueAIJob(context.Context, int) (meta.IssueAIJob, error)
	ListIssueAIAttempts(context.Context, int) ([]meta.IssueAIAttempt, error)
	ClaimIssueAIJobs(context.Context, meta.ClaimIssueAIJobsInput) (meta.ClaimIssueAIJobsResult, error)
	StartIssueAIAttempt(context.Context, meta.StartIssueAIAttemptInput) (meta.StartIssueAIAttemptResult, error)
	RecordIssueAIPrepareFailure(
		context.Context,
		meta.RecordIssueAIPrepareFailureInput,
	) (meta.RecordIssueAIPrepareFailureResult, error)
	RenewIssueAIJobLease(context.Context, meta.RenewIssueAIJobLeaseInput) (meta.RenewIssueAIJobLeaseResult, error)
	CompleteIssueAIAttempt(context.Context, meta.CompleteIssueAIAttemptInput) (meta.CompleteIssueAIAttemptResult, error)
	ReleaseIssueAIJob(context.Context, meta.ReleaseIssueAIJobInput) (meta.ReleaseIssueAIJobResult, error)
	SweepIssueAIJobs(context.Context, meta.SweepIssueAIJobsInput) (meta.SweepIssueAIJobsResult, error)
}

type AgentRegistration struct {
	InstanceID      string
	TokenID         *int
	Name            string
	Mode            meta.AIAgentMode
	Version         string
	ProtocolVersion string
	Concurrency     int
}

type RegisteredAgent struct {
	ID              int
	InstanceID      string
	TokenID         *int
	Name            string
	Mode            meta.AIAgentMode
	Version         string
	ProtocolVersion string
	Concurrency     int
	RegisteredAt    time.Time
	LastHeartbeatAt time.Time
}

type AgentRegistryStore interface {
	RegisterOrHeartbeatAIAgent(context.Context, AgentRegistration) (RegisteredAgent, error)
}

type SnapshotEnsurer interface {
	EnsureContextSnapshot(context.Context, meta.IssueAIJob, string, int64) (EnsureContextSnapshotResult, error)
}

type SecretDecryptor func(ciphertext string) (string, error)

var _ AgentPortStore = (*meta.Store)(nil)
var _ SnapshotEnsurer = (*ContextSnapshotBuilder)(nil)
var _ agentapi.Port = (*PlatformPort)(nil)

type PlatformPortConfig struct {
	Store               AgentPortStore
	Registry            AgentRegistryStore
	Snapshots           SnapshotEnsurer
	Decrypt             SecretDecryptor
	LeaseDuration       time.Duration
	PrepareTimeout      time.Duration
	IsSQLite            bool
	MaxInFlightPerOwner int
	SweepLimit          int
	Logger              *slog.Logger
	Metrics             *Metrics
}

type PlatformPort struct{ cfg PlatformPortConfig }

func NewPlatformPort(cfg PlatformPortConfig) (*PlatformPort, error) {
	if cfg.Store == nil || cfg.Snapshots == nil || cfg.Registry == nil {
		return nil, errors.New("issue AI store, registry and snapshot builder are required")
	}
	if cfg.LeaseDuration == 0 {
		cfg.LeaseDuration = 30 * time.Second
	}
	if cfg.LeaseDuration < time.Millisecond {
		return nil, errors.New("issue AI lease must be at least one millisecond")
	}
	if cfg.PrepareTimeout <= 0 || cfg.PrepareTimeout >= cfg.LeaseDuration {
		cfg.PrepareTimeout = min(20*time.Second, cfg.LeaseDuration/3*2)
	}
	if cfg.MaxInFlightPerOwner <= 0 {
		cfg.MaxInFlightPerOwner = 64
	}
	if cfg.IsSQLite {
		cfg.MaxInFlightPerOwner = min(cfg.MaxInFlightPerOwner, meta.IssueAISQLiteMaxPerAgentConcurrency)
	}
	if cfg.SweepLimit <= 0 {
		cfg.SweepLimit = meta.DefaultIssueAISweepBatchSize
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics(nil)
	}
	return &PlatformPort{cfg: cfg}, nil
}

func protocolMismatch() *agentapi.PortError {
	return &agentapi.PortError{
		Code:                    agentapi.PortErrorProtocolMismatch,
		Retryable:               true,
		Message:                 "unsupported Issue AI agent protocol",
		ExpectedProtocolVersion: agentapi.ProtocolVersion,
	}
}

func invalidRequest() *agentapi.PortError {
	return &agentapi.PortError{Code: agentapi.PortErrorInvalidRequest, Message: "invalid Issue AI agent request"}
}

func invalidStoreInput(err error) bool {
	return errors.Is(err, meta.ErrIssueAIInvalidInput) || errors.Is(err, meta.ErrIssueAIInvalidText)
}

func (p *PlatformPort) portError(
	ctx context.Context,
	operation string,
	jobID, attemptID int,
	owner string,
	epoch int64,
	err error,
) *agentapi.PortError {
	e := &agentapi.PortError{
		Err: err, Code: agentapi.PortErrorTransient, Retryable: true,
		Message: "Issue AI platform temporarily unavailable",
	}
	if invalidStoreInput(err) {
		e.Code, e.Retryable, e.Message = agentapi.PortErrorRejected, false, "Issue AI request rejected"
	}
	p.logFailure(ctx, operation, jobID, attemptID, owner, epoch, e.Code, err)
	return e
}

func (p *PlatformPort) logFailure(
	ctx context.Context,
	operation string,
	jobID, attemptID int,
	owner string,
	epoch int64,
	code agentapi.PortErrorCode,
	err error,
) {
	logger := p.cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.WarnContext(ctx, "issue AI agent operation failed",
		"operation", operation, "job_id", jobID, "attempt_id", attemptID,
		"owner", safeLogText(owner), "claim_epoch", epoch, "code", code, "error", safeLogText(err.Error()))
}

func validFence(jobID int, owner string, epoch int64) bool {
	return jobID > 0 && epoch > 0 && owner != "" && len(owner) <= meta.IssueAIMaxOwnerLength &&
		strings.TrimSpace(owner) == owner && cleanText(owner) == owner
}

func (p *PlatformPort) warn(
	ctx context.Context,
	operation string,
	jobID, attemptID int,
	owner string,
	epoch int64,
	outcome string,
) {
	p.cfg.Logger.WarnContext(
		ctx,
		"issue AI agent operation refused",
		"operation",
		operation,
		"job_id",
		jobID,
		"attempt_id",
		attemptID,
		"owner",
		safeLogText(owner),
		"claim_epoch",
		epoch,
		"outcome",
		outcome,
	)
	p.cfg.Metrics.conflict(ctx, outcome)
}

func (p *PlatformPort) Register(ctx context.Context, r agentapi.RegisterRequest) (agentapi.RegisterResponse, error) {
	if r.ProtocolVersion != agentapi.ProtocolVersion {
		return agentapi.RegisterResponse{}, protocolMismatch()
	}
	if strings.TrimSpace(r.InstanceID) == "" || strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Version) == "" ||
		r.Concurrency < 1 ||
		(r.Mode != meta.AIAgentModeEmbedded && r.Mode != meta.AIAgentModeExternal) ||
		(r.Mode == meta.AIAgentModeEmbedded && r.TokenID != nil) {
		return agentapi.RegisterResponse{}, invalidRequest()
	}
	a, err := p.cfg.Registry.RegisterOrHeartbeatAIAgent(
		ctx,
		AgentRegistration{
			InstanceID:      r.InstanceID,
			TokenID:         r.TokenID,
			Name:            r.Name,
			Mode:            r.Mode,
			Version:         r.Version,
			ProtocolVersion: r.ProtocolVersion,
			Concurrency:     r.Concurrency,
		},
	)
	if err != nil {
		return agentapi.RegisterResponse{}, p.portError(ctx, "register", 0, 0, r.InstanceID, 0, err)
	}
	return agentapi.RegisterResponse{
		ID:              a.ID,
		InstanceID:      a.InstanceID,
		Name:            a.Name,
		Mode:            a.Mode,
		Version:         a.Version,
		ProtocolVersion: a.ProtocolVersion,
		Concurrency:     a.Concurrency,
		RegisteredAt:    a.RegisteredAt,
		LastHeartbeatAt: a.LastHeartbeatAt,
	}, nil
}

func (p *PlatformPort) Claim(ctx context.Context, r agentapi.ClaimRequest) (agentapi.ClaimResponse, error) {
	if r.ProtocolVersion != agentapi.ProtocolVersion {
		return agentapi.ClaimResponse{}, protocolMismatch()
	}
	if strings.TrimSpace(r.Owner) == "" || r.Limit <= 0 {
		return agentapi.ClaimResponse{}, invalidRequest()
	}
	c := p.cfg
	res, err := c.Store.ClaimIssueAIJobs(ctx, meta.ClaimIssueAIJobsInput{
		Owner:                 r.Owner,
		Limit:                 min(r.Limit, c.MaxInFlightPerOwner),
		LeaseDuration:         c.LeaseDuration,
		MaxInFlightPerOwner:   c.MaxInFlightPerOwner,
		SweepLimit:            c.SweepLimit,
		LeaseLostBackoff:      infrastructureBackoff,
		PrepareFailureBackoff: infrastructureBackoff,
	})
	if err != nil {
		return agentapi.ClaimResponse{}, p.portError(ctx, "claim", 0, 0, r.Owner, 0, err)
	}
	c.Metrics.swept(ctx, "claim", res.Swept)
	if res.AIDisabled {
		c.Metrics.conflict(ctx, "ai_disabled")
	}
	claims := make([]agentapi.ClaimedJob, len(res.Claims))
	for i, v := range res.Claims {
		claims[i] = agentapi.ClaimedJob{JobID: v.Job.ID, ClaimEpoch: v.ClaimEpoch, LeaseUntil: v.LeaseUntil}
	}
	return agentapi.ClaimResponse{
		AIDisabled:      res.AIDisabled,
		Claims:          claims,
		LeaseDurationMS: c.LeaseDuration.Milliseconds(),
	}, nil
}

func (p *PlatformPort) RenewLease(
	ctx context.Context,
	r agentapi.RenewLeaseRequest,
) (agentapi.RenewLeaseResponse, error) {
	if r.ProtocolVersion != agentapi.ProtocolVersion {
		return agentapi.RenewLeaseResponse{}, protocolMismatch()
	}
	if !validFence(r.JobID, r.Owner, r.ClaimEpoch) {
		return agentapi.RenewLeaseResponse{}, invalidRequest()
	}
	res, err := p.cfg.Store.RenewIssueAIJobLease(
		ctx,
		meta.RenewIssueAIJobLeaseInput{
			JobID:         r.JobID,
			Owner:         r.Owner,
			ClaimEpoch:    r.ClaimEpoch,
			LeaseDuration: p.cfg.LeaseDuration,
		},
	)
	if err != nil {
		return agentapi.RenewLeaseResponse{}, p.portError(ctx, "renew", r.JobID, 0, r.Owner, r.ClaimEpoch, err)
	}
	out := agentapi.RenewLeaseResponse{
		Outcome:         agentapi.RenewLeaseOutcome(res.Outcome),
		LeaseDurationMS: p.cfg.LeaseDuration.Milliseconds(),
		RemainingMS:     res.Remaining.Milliseconds(),
	}
	if res.Outcome != meta.IssueAIRenewOutcomeRenewed {
		p.warn(ctx, "renew", r.JobID, 0, r.Owner, r.ClaimEpoch, string(res.Outcome))
	} else {
		out.LeaseUntil = &res.LeaseUntil
	}
	return out, nil
}

func (p *PlatformPort) Release(ctx context.Context, r agentapi.ReleaseRequest) (agentapi.ReleaseResponse, error) {
	if r.ProtocolVersion != agentapi.ProtocolVersion {
		return agentapi.ReleaseResponse{}, protocolMismatch()
	}
	if !validFence(r.JobID, r.Owner, r.ClaimEpoch) {
		return agentapi.ReleaseResponse{}, invalidRequest()
	}
	res, err := p.cfg.Store.ReleaseIssueAIJob(
		ctx,
		meta.ReleaseIssueAIJobInput{JobID: r.JobID, Owner: r.Owner, ClaimEpoch: r.ClaimEpoch},
	)
	if err != nil {
		return agentapi.ReleaseResponse{}, p.portError(ctx, "release", r.JobID, 0, r.Owner, r.ClaimEpoch, err)
	}
	if res.Outcome != meta.IssueAIReleaseOutcomeReleased {
		p.warn(ctx, "release", r.JobID, 0, r.Owner, r.ClaimEpoch, string(res.Outcome))
	}
	return agentapi.ReleaseResponse{Outcome: agentapi.ReleaseOutcome(res.Outcome)}, nil
}

func (p *PlatformPort) CompleteAttempt(
	ctx context.Context,
	r agentapi.CompleteAttemptRequest,
) (agentapi.CompleteAttemptResponse, error) {
	if r.ProtocolVersion != agentapi.ProtocolVersion {
		return agentapi.CompleteAttemptResponse{}, protocolMismatch()
	}
	if !validFence(r.JobID, r.Owner, r.ClaimEpoch) || r.AttemptID <= 0 || (r.Result == nil) == (r.Error == nil) {
		e := invalidRequest()
		p.logFailure(ctx, "complete", r.JobID, r.AttemptID, r.Owner, r.ClaimEpoch, e.Code, e)
		return agentapi.CompleteAttemptResponse{}, e
	}
	job, err := p.cfg.Store.GetIssueAIJob(ctx, r.JobID)
	if meta.IsNotFound(err) {
		p.warn(ctx, "complete", r.JobID, r.AttemptID, r.Owner, r.ClaimEpoch, "stale_epoch")
		p.cfg.Metrics.settlement(ctx, "stale_epoch", "")
		return agentapi.CompleteAttemptResponse{
			ProtocolVersion: agentapi.ProtocolVersion,
			Outcome:         agentapi.CompleteAttemptStaleEpoch,
			Disposition:     agentapi.SettlementAccepted,
		}, nil
	}
	if err != nil {
		return agentapi.CompleteAttemptResponse{}, p.portError(
			ctx,
			"complete",
			r.JobID,
			r.AttemptID,
			r.Owner,
			r.ClaimEpoch,
			err,
		)
	}
	var in meta.CompleteIssueAIAttemptInput
	if r.Error != nil {
		in = classifyError(*r.Error, job.AttemptsUsed)
	} else {
		in = classifyResult(*r.Result, job.AttemptsUsed)
	}
	in.JobID, in.AttemptID, in.Owner, in.ClaimEpoch = r.JobID, r.AttemptID, r.Owner, r.ClaimEpoch
	return p.settle(ctx, "complete", in)
}

func (p *PlatformPort) settle(
	ctx context.Context,
	operation string,
	in meta.CompleteIssueAIAttemptInput,
) (agentapi.CompleteAttemptResponse, error) {
	res, err := p.cfg.Store.CompleteIssueAIAttempt(ctx, in)
	rejected := operation == "complete" && invalidStoreInput(err)
	if rejected {
		p.logFailure(ctx, operation, in.JobID, in.AttemptID, in.Owner, in.ClaimEpoch, agentapi.PortErrorRejected, err)
		// Validation precedes fencing. Resubmit only the identity and fixed failure
		// so the store can still report a lost lease, cancellation, or replay.
		res, err = p.cfg.Store.CompleteIssueAIAttempt(ctx, meta.CompleteIssueAIAttemptInput{
			JobID: in.JobID, AttemptID: in.AttemptID, Owner: in.Owner, ClaimEpoch: in.ClaimEpoch,
			Kind: meta.IssueAICompleteTerminalFailure, ErrorClass: "invalid_submission",
			TerminalReason: "invalid_submission", ErrorMessage: new("agent submitted unstoreable attempt result"),
		})
	}
	if err != nil {
		e := p.portError(ctx, operation, in.JobID, in.AttemptID, in.Owner, in.ClaimEpoch, err)
		p.cfg.Metrics.settlement(ctx, string(e.Code), "")
		return agentapi.CompleteAttemptResponse{}, e
	}
	out := agentapi.CompleteAttemptResponse{
		ProtocolVersion: agentapi.ProtocolVersion,
		Outcome:         agentapi.CompleteAttemptOutcome(res.Outcome), Disposition: agentapi.SettlementAccepted,
		JobStatus: res.Job.Status, AttemptStatus: res.Attempt.Status, Published: res.Published,
		Requeued: res.Requeued, NextRetryAt: res.Attempt.NextRetryAt,
	}
	if res.Attempt.ErrorClass != nil {
		out.ErrorClass = *res.Attempt.ErrorClass
	}
	if res.Job.TerminalReason != nil {
		out.TerminalReason = *res.Job.TerminalReason
	}
	if res.Attempt.ErrorMessage != nil {
		out.Message = *res.Attempt.ErrorMessage
	}
	switch res.Outcome {
	case meta.IssueAICompleteOutcomeAlreadySettled:
		if rejected {
			p.warn(ctx, operation, in.JobID, in.AttemptID, in.Owner, in.ClaimEpoch, string(res.Outcome))
		}
		out.Published = res.Attempt.Status == meta.IssueAIAttemptStatusSucceeded
		out.Requeued = res.Attempt.NextRetryAt != nil
	case meta.IssueAICompleteOutcomeSettled:
		if rejected {
			out.Outcome = agentapi.CompleteAttemptRejected
			out.Disposition = agentapi.SettlementRejected
		}
		if res.CompletionNoticePending {
			p.cfg.Metrics.RecordCompletionNotice(ctx, "pending")
		}
	default:
		p.warn(ctx, operation, in.JobID, in.AttemptID, in.Owner, in.ClaimEpoch, string(res.Outcome))
	}
	p.cfg.Metrics.settlement(ctx, string(out.Outcome), out.ErrorClass)
	return out, nil
}
