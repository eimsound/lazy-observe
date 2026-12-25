package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/eimsound/lazy-observe/internal/issueai"
	"github.com/eimsound/lazy-observe/internal/meta"
)

const issueAIAnalysisKind = "issue_ai_analysis"

type IssueAICompletionMetrics interface {
	RecordCompletionNotice(context.Context, string)
}

// ProcessPendingIssueAICompletionNotices plans one bounded page. A failed job
// stays pending until a later sweep, without delaying other jobs in this page.
func (s *Service) ProcessPendingIssueAICompletionNotices(ctx context.Context, metrics IssueAICompletionMetrics) error {
	record := func(outcome string) {
		if metrics != nil {
			metrics.RecordCompletionNotice(ctx, outcome)
		}
	}
	jobs, err := s.store.ListPendingIssueAICompletionNotices(ctx, 64)
	if err != nil {
		record("error")
		return err
	}
	var errs []error
	for _, job := range jobs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		result, err := s.processIssueAICompletionNotice(ctx, job)
		if err != nil {
			slog.WarnContext(
				ctx,
				"process issue AI completion notice",
				"job_id",
				job.ID,
				"project_id",
				job.ProjectID,
				"error",
				err,
			)
			record("error")
			errs = append(errs, fmt.Errorf("issue AI completion notice for job %d: %w", job.ID, err))
			continue
		}
		if result.State != nil {
			outcome := string(*result.State)
			if !result.Transitioned {
				outcome = "already_" + outcome
			}
			record(outcome)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) processIssueAICompletionNotice(
	ctx context.Context,
	job meta.IssueAIJob,
) (meta.IssueAICompletionNoticeTransitionResult, error) {
	entries, err := s.planIssueAICompletionNotice(ctx, job)
	if err != nil {
		return meta.IssueAICompletionNoticeTransitionResult{}, err
	}
	var result meta.IssueAICompletionNoticeTransitionResult
	if len(entries) == 0 {
		result, err = s.store.MarkIssueAICompletionNoticeSkipped(ctx, job.ID)
	} else {
		// A crash between these writes replays the same job/channel keys.
		if err := s.enqueueOutboxEntries(ctx, entries); err != nil {
			return result, err
		}
		result, err = s.store.MarkIssueAICompletionNoticeEnqueued(ctx, job.ID)
	}
	if meta.IsNotFound(err) {
		// The issue or project was deleted after the sweep listed this job.
		return meta.IssueAICompletionNoticeTransitionResult{}, nil
	}
	return result, err
}

func (s *Service) planIssueAICompletionNotice(
	ctx context.Context,
	job meta.IssueAIJob,
) ([]meta.NotificationOutboxEnqueue, error) {
	cfg, proj, err := s.store.ProjectAlertPolicy(ctx, job.ProjectID)
	if meta.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The automatic publish transaction already captured the independent opt-in.
	channelIDs := enabledPlatformChannels(cfg)
	if len(channelIDs) == 0 {
		return nil, nil
	}
	issue, err := s.store.GetIssue(ctx, job.ProjectID, job.IssueID)
	if meta.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// The issue projection may already belong to a newer manual refresh.
	attempts, err := s.store.ListIssueAIAttempts(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	summary := ""
	for _, attempt := range attempts {
		if attempt.Status != meta.IssueAIAttemptStatusSucceeded || attempt.ResponseContent == nil {
			continue
		}
		if analysis, err := issueai.ParseAnalysis(*attempt.ResponseContent); err == nil {
			summary = singleLine(analysis.Summary, maxNotificationAISummaryRunes)
		}
		break
	}
	if summary == "" {
		slog.WarnContext(
			ctx,
			"skip issue AI completion notice without valid successful analysis",
			"job_id",
			job.ID,
			"project_id",
			job.ProjectID,
		)
		return nil, nil
	}
	now := s.now().UTC()
	groupKey := platformGroupKey(issueAIAnalysisKind)
	policy, err := s.platformPolicy(ctx, proj.Slug, now, nil, nil, groupKey)
	if err != nil {
		return nil, err
	}
	labels := platformLabels(proj.Slug, issueAIAnalysisKind)
	labels["issue_id"] = strconv.Itoa(job.IssueID)
	if issue.Level != "" {
		labels["level"] = issue.Level
	}
	a := Alert{
		Status:      "firing",
		Labels:      labels,
		Annotations: map[string]string{"ai_summary": summary},
		Transient:   true,
		Fingerprint: Fingerprint(labels),
	}
	if job.FinishedAt != nil {
		a.StartsAt = *job.FinishedAt
	}
	plan := PlanNotifications(PlanConfig{
		ProjectSlug: proj.Slug, ProjectID: job.ProjectID, RuleName: issueAIAnalysisKind, GroupKey: groupKey,
		StormThreshold: 0, Now: now,
	}, policy, []AlertCandidate{{Alert: a, DueOverride: true}})
	return BuildIssueAICompletionOutboxEntries(job.ProjectID, job.ID, channelIDs, plan.Notifications)
}

// BuildIssueAICompletionOutboxEntries keys delivery by the immutable job and
// channel, independent of the sweep time or subsequent issue updates.
func BuildIssueAICompletionOutboxEntries(
	projectID, jobID int,
	channelIDs []int,
	notifications []Notification,
) ([]meta.NotificationOutboxEnqueue, error) {
	var entries []meta.NotificationOutboxEnqueue
	for _, n := range notifications {
		payload, err := json.Marshal(n)
		if err != nil {
			return nil, err
		}
		for _, id := range channelIDs {
			entries = append(entries, meta.NotificationOutboxEnqueue{
				ProjectID:      projectID,
				ChannelID:      id,
				Payload:        payload,
				IdempotencyKey: fmt.Sprintf("issue-ai-completed:%d:%d", jobID, id),
			})
		}
	}
	return entries, nil
}
