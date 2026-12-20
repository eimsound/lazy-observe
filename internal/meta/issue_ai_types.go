package meta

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
