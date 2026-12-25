package issueai

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
)

func (p *PlatformPort) StartAttempt(
	ctx context.Context,
	r agentapi.StartAttemptRequest,
) (agentapi.StartAttemptResponse, error) {
	if r.ProtocolVersion != agentapi.ProtocolVersion {
		return agentapi.StartAttemptResponse{}, protocolMismatch()
	}
	if !validFence(r.JobID, r.Owner, r.ClaimEpoch) {
		return agentapi.StartAttemptResponse{}, invalidRequest()
	}
	refused := func(outcome agentapi.StartAttemptOutcome) (agentapi.StartAttemptResponse, error) {
		p.warn(ctx, "start", r.JobID, 0, r.Owner, r.ClaimEpoch, string(outcome))
		return agentapi.StartAttemptResponse{Outcome: outcome}, nil
	}
	failed := func(err error) (agentapi.StartAttemptResponse, error) {
		return agentapi.StartAttemptResponse{}, p.portError(ctx, "start", r.JobID, 0, r.Owner, r.ClaimEpoch, err)
	}
	store := p.cfg.Store
	job, err := store.GetIssueAIJob(ctx, r.JobID)
	if meta.IsNotFound(err) {
		return refused(agentapi.StartAttemptStaleEpoch)
	}
	if err != nil {
		return failed(err)
	}
	if job.Status == meta.IssueAIJobStatusCancelled {
		return refused(agentapi.StartAttemptCancelled)
	}
	if job.Status != meta.IssueAIJobStatusRunning {
		return refused(agentapi.StartAttemptStaleEpoch)
	}

	snapCtx, cancel := context.WithTimeout(ctx, p.cfg.PrepareTimeout)
	snap, err := p.cfg.Snapshots.EnsureContextSnapshot(snapCtx, job, r.Owner, r.ClaimEpoch)
	expired := errors.Is(snapCtx.Err(), context.DeadlineExceeded)
	cancel()
	logSnapshotFailure := func(delay time.Duration) {
		var stage string
		if unavailable, ok := errors.AsType[*ContextUnavailableError](err); ok && unavailable != nil {
			stage = safeLogText(unavailable.Stage)
		}
		p.cfg.Logger.WarnContext(ctx, "issue AI context snapshot failed",
			"job_id", r.JobID, "owner", safeLogText(r.Owner), "claim_epoch", r.ClaimEpoch,
			"prepare_failures", job.PrepareFailures, "stage", stage, "expired", expired,
			"retry_delay", delay, "error", safeLogText(err.Error()))
	}
	switch {
	case errors.Is(err, ErrContextTargetNotFound):
		logSnapshotFailure(0)
		return refused(agentapi.StartAttemptStaleEpoch)
	case errors.Is(err, meta.ErrIssueAIRetryableDeadlock):
		logSnapshotFailure(0)
		return failed(err)
	case ctx.Err() != nil:
		if err != nil {
			logSnapshotFailure(0)
		}
		return failed(ctx.Err())
	case err == nil && snap.Outcome != meta.IssueAIFenceOutcomeOK:
		return refused(agentapi.StartAttemptOutcome(snap.Outcome))
	case err != nil && (errors.Is(err, ErrContextUnavailable) || expired):
		delay := infrastructureBackoff(job.PrepareFailures + 1)
		logSnapshotFailure(delay)
		res, recordErr := store.RecordIssueAIPrepareFailure(ctx, meta.RecordIssueAIPrepareFailureInput{
			JobID: r.JobID, Owner: r.Owner, ClaimEpoch: r.ClaimEpoch, RetryDelay: delay})
		if recordErr != nil {
			return failed(recordErr)
		}
		switch res.Outcome {
		case meta.IssueAIPrepareFailureRequeued:
			return agentapi.StartAttemptResponse{
				Outcome:      agentapi.StartAttemptPrepareFailed,
				RetryAfterMS: new(delay.Milliseconds()),
			}, nil
		case meta.IssueAIPrepareFailureTerminated:
			return agentapi.StartAttemptResponse{
				Outcome:        agentapi.StartAttemptPrepareFailed,
				TerminalReason: meta.IssueAITerminalReasonContextUnavailable,
			}, nil
		case meta.IssueAIPrepareFailureAttemptAlreadyStarted:
		// A concurrent start already committed the snapshot and invocation.
		default:
			return refused(agentapi.StartAttemptOutcome(res.Outcome))
		}
	case err != nil:
		logSnapshotFailure(0)
		return failed(err)
	}

	settings, ok, err := store.GetAISettings(ctx)
	if meta.IsNotFound(err) {
		return refused(agentapi.StartAttemptAIDisabled)
	}
	if err != nil {
		return failed(err)
	}
	if !ok || !settings.Enabled {
		return refused(agentapi.StartAttemptAIDisabled)
	}
	settings.Provider = strings.ToLower(strings.TrimSpace(settings.Provider))
	settings.BaseURL = canonicalAIBaseURL(settings.Provider, settings.BaseURL)
	prior, err := store.ListIssueAIAttempts(ctx, r.JobID)
	if err != nil {
		return failed(err)
	}
	input, configErr := invocationInput(settings, snap.Snapshot.ContextText, prior)
	started, err := store.StartIssueAIAttempt(
		ctx,
		meta.StartIssueAIAttemptInput{JobID: r.JobID, Owner: r.Owner, ClaimEpoch: r.ClaimEpoch,
			Invocation: input, BudgetExhaustedReason: meta.IssueAITerminalReasonBudgetExhausted},
	)
	if err != nil {
		return failed(err)
	}
	a := started.Attempt
	switch started.Outcome {
	case meta.IssueAIStartAttemptStarted, meta.IssueAIStartAttemptReplayed:
		provider := strings.ToLower(strings.TrimSpace(a.Provider))
		if settings.Provider != provider || settings.BaseURL != canonicalAIBaseURL(provider, a.BaseURL) {
			return p.failStart(ctx, r, a, meta.IssueAIErrorClassConfigurationChanged)
		}
		if started.Outcome == meta.IssueAIStartAttemptStarted && configErr != nil {
			return p.failStart(ctx, r, a, "invalid_invocation")
		}
	default:
		return refused(agentapi.StartAttemptOutcome(started.Outcome))
	}
	inv, err := storedInvocation(a)
	if err != nil {
		return p.failStart(ctx, r, a, "invalid_stored_invocation")
	}
	var key string
	if settings.APIKeyCiphertext != "" {
		if p.cfg.Decrypt == nil {
			return p.failStart(ctx, r, a, "missing_decryptor")
		}
		key, err = p.cfg.Decrypt(settings.APIKeyCiphertext)
	}
	if err != nil {
		return p.failStart(ctx, r, a, "decryption_failed")
	}
	if strings.TrimSpace(key) == "" && settings.Provider != "ollama" {
		return p.failStart(ctx, r, a, "missing_key")
	}
	inv.APIKey = agentapi.NewWireSecret(key)
	return agentapi.StartAttemptResponse{
		Outcome:    agentapi.StartAttemptOutcome(started.Outcome),
		AttemptID:  a.ID,
		AttemptSeq: a.Seq,
		Invocation: &inv,
	}, nil
}

func (p *PlatformPort) failStart(
	ctx context.Context,
	r agentapi.StartAttemptRequest,
	a meta.IssueAIAttempt,
	reason string,
) (agentapi.StartAttemptResponse, error) {
	in := meta.CompleteIssueAIAttemptInput{
		JobID:        r.JobID,
		AttemptID:    a.ID,
		Owner:        r.Owner,
		ClaimEpoch:   r.ClaimEpoch,
		Kind:         meta.IssueAICompleteTerminalFailure,
		ErrorClass:   "configuration_error",
		ErrorMessage: new("AI provider configuration is invalid"),
	}
	if reason == meta.IssueAIErrorClassConfigurationChanged {
		in.Kind = meta.IssueAICompleteRetryableFailure
		in.ErrorClass = meta.IssueAIErrorClassConfigurationChanged
		in.ErrorMessage = new("AI provider or base URL changed before replayed attempt could start")
	} else {
		p.cfg.Logger.WarnContext(
			ctx,
			"issue AI provider configuration invalid",
			"job_id",
			r.JobID,
			"attempt_id",
			a.ID,
			"owner",
			safeLogText(r.Owner),
			"claim_epoch",
			r.ClaimEpoch,
			"reason",
			reason,
		)
	}
	in.TerminalReason = in.ErrorClass
	settled, err := p.settle(ctx, "start", in)
	if err != nil {
		return agentapi.StartAttemptResponse{}, err
	}
	out := agentapi.StartAttemptResponse{AttemptID: a.ID, AttemptSeq: a.Seq, TerminalReason: settled.TerminalReason}
	switch settled.Outcome {
	case agentapi.CompleteAttemptSettled, agentapi.CompleteAttemptAlreadySettled:
		out.Outcome = agentapi.StartAttemptPrepareFailed
		if settled.ErrorClass == meta.IssueAIErrorClassConfigurationChanged {
			out.Outcome = agentapi.StartAttemptBudgetExhausted
			if settled.Requeued {
				out.Outcome = agentapi.StartAttemptRequeuedConfigurationChanged
			}
		} else if settled.ErrorClass != "configuration_error" {
			out.Outcome = agentapi.StartAttemptStaleEpoch
			p.warn(ctx, "start", r.JobID, a.ID, r.Owner, r.ClaimEpoch, string(out.Outcome))
		}
	default:
		out.Outcome = agentapi.StartAttemptOutcome(settled.Outcome)
	}
	return out, nil
}
