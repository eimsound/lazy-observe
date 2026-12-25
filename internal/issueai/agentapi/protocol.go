// Package agentapi defines the shared contract for embedded and external Issue AI agents.
package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/meta"
)

const ProtocolVersion = "issue-ai-agent/v1"
const DefaultMaxResponseBytes int64 = 8 << 20

type Port interface {
	Register(context.Context, RegisterRequest) (RegisterResponse, error)
	Claim(context.Context, ClaimRequest) (ClaimResponse, error)
	StartAttempt(context.Context, StartAttemptRequest) (StartAttemptResponse, error)
	RenewLease(context.Context, RenewLeaseRequest) (RenewLeaseResponse, error)
	CompleteAttempt(context.Context, CompleteAttemptRequest) (CompleteAttemptResponse, error)
	Release(context.Context, ReleaseRequest) (ReleaseResponse, error)
}

type StartAttemptOutcome string

const (
	StartAttemptStarted                      StartAttemptOutcome = "started"
	StartAttemptReplayed                     StartAttemptOutcome = "replayed"
	StartAttemptRequeuedConfigurationChanged StartAttemptOutcome = "requeued_configuration_changed"
	StartAttemptPrepareFailed                StartAttemptOutcome = "prepare_failed"
	StartAttemptBudgetExhausted              StartAttemptOutcome = "budget_exhausted"
	StartAttemptCancelled                    StartAttemptOutcome = "cancelled"
	StartAttemptStaleEpoch                   StartAttemptOutcome = "stale_epoch"
	StartAttemptAIDisabled                   StartAttemptOutcome = "ai_disabled"
)

type RenewLeaseOutcome string

const (
	RenewLeaseRenewed    RenewLeaseOutcome = "renewed"
	RenewLeaseCancelled  RenewLeaseOutcome = "cancelled"
	RenewLeaseStaleEpoch RenewLeaseOutcome = "stale_epoch"
)

type CompleteAttemptOutcome string

const (
	CompleteAttemptSettled        CompleteAttemptOutcome = "settled"
	CompleteAttemptAlreadySettled CompleteAttemptOutcome = "already_settled"
	CompleteAttemptCancelled      CompleteAttemptOutcome = "cancelled"
	CompleteAttemptStaleEpoch     CompleteAttemptOutcome = "stale_epoch"
	CompleteAttemptAIDisabled     CompleteAttemptOutcome = "ai_disabled"
	CompleteAttemptRejected       CompleteAttemptOutcome = "rejected"
)

type ReleaseOutcome string

const (
	ReleaseReleased       ReleaseOutcome = "released"
	ReleaseAttemptStarted ReleaseOutcome = "attempt_started"
	ReleaseCancelled      ReleaseOutcome = "cancelled"
	ReleaseStaleEpoch     ReleaseOutcome = "stale_epoch"
)

type SettlementDisposition string

const (
	SettlementAccepted  SettlementDisposition = "accepted"
	SettlementRetryable SettlementDisposition = "retryable"
	SettlementRejected  SettlementDisposition = "rejected"
)

type PortErrorCode string

const (
	PortErrorProtocolMismatch PortErrorCode = "protocol_mismatch"
	PortErrorTransient        PortErrorCode = "transient"
	PortErrorInvalidRequest   PortErrorCode = "invalid_request"
	PortErrorUnauthorized     PortErrorCode = "unauthorized"
	PortErrorForbidden        PortErrorCode = "forbidden"
	PortErrorRejected         PortErrorCode = "rejected"
)

type PortError struct {
	Err                     error         `json:"-"`
	Code                    PortErrorCode `json:"code"`
	Message                 string        `json:"message"`
	Retryable               bool          `json:"retryable"`
	ExpectedProtocolVersion string        `json:"expected_protocol_version,omitempty"`
}

func (e *PortError) Unwrap() error { return e.Err }
func (e *PortError) Error() string { return string(e.Code) + ": " + e.Message }
func IsProtocolMismatch(err error) bool {
	e, ok := errors.AsType[*PortError](err)
	return ok && e.Code == PortErrorProtocolMismatch
}

func IsRetryable(err error) bool {
	e, ok := errors.AsType[*PortError](err)
	return ok && e.Retryable
}

func IsAuthRejected(err error) bool {
	e, ok := errors.AsType[*PortError](err)
	return ok && (e.Code == PortErrorUnauthorized || e.Code == PortErrorForbidden)
}

func IsExplicitReject(err error) bool {
	e, ok := errors.AsType[*PortError](err)
	return ok && (e.Code == PortErrorInvalidRequest || e.Code == PortErrorRejected)
}

type RegisterRequest struct {
	ProtocolVersion string           `json:"protocol_version"`
	InstanceID      string           `json:"instance_id"`
	TokenID         *int             `json:"-"`
	Name            string           `json:"name"`
	Mode            meta.AIAgentMode `json:"mode"`
	Version         string           `json:"version"`
	Concurrency     int              `json:"concurrency"`
}

type RegisterResponse struct {
	ID              int              `json:"id"`
	InstanceID      string           `json:"instance_id"`
	Name            string           `json:"name"`
	Mode            meta.AIAgentMode `json:"mode"`
	Version         string           `json:"version"`
	ProtocolVersion string           `json:"protocol_version"`
	Concurrency     int              `json:"concurrency"`
	RegisteredAt    time.Time        `json:"registered_at"`
	LastHeartbeatAt time.Time        `json:"last_heartbeat_at"`
}

type ClaimRequest struct {
	ProtocolVersion string `json:"protocol_version"`
	Owner           string `json:"owner"`
	Limit           int    `json:"limit"`
}

type ClaimedJob struct {
	JobID      int       `json:"job_id"`
	ClaimEpoch int64     `json:"claim_epoch"`
	LeaseUntil time.Time `json:"lease_until"`
}

type ClaimResponse struct {
	LeaseDurationMS int64        `json:"lease_duration_ms"`
	AIDisabled      bool         `json:"ai_disabled"`
	Claims          []ClaimedJob `json:"claims"`
}

func (r ClaimResponse) LeaseDuration() time.Duration {
	return time.Duration(r.LeaseDurationMS) * time.Millisecond
}

type StartAttemptRequest struct {
	ProtocolVersion string `json:"protocol_version"`
	JobID           int    `json:"job_id"`
	Owner           string `json:"owner"`
	ClaimEpoch      int64  `json:"claim_epoch"`
}

type RenewLeaseRequest struct {
	ProtocolVersion string `json:"protocol_version"`
	JobID           int    `json:"job_id"`
	Owner           string `json:"owner"`
	ClaimEpoch      int64  `json:"claim_epoch"`
}

type CompleteAttemptRequest struct {
	ProtocolVersion string          `json:"protocol_version"`
	JobID           int             `json:"job_id"`
	Owner           string          `json:"owner"`
	ClaimEpoch      int64           `json:"claim_epoch"`
	AttemptID       int             `json:"attempt_id"`
	Result          *ProviderResult `json:"result,omitempty"`
	Error           *ProviderError  `json:"error,omitempty"`
}

type ReleaseRequest struct {
	ProtocolVersion string `json:"protocol_version"`
	JobID           int    `json:"job_id"`
	Owner           string `json:"owner"`
	ClaimEpoch      int64  `json:"claim_epoch"`
}

type StartAttemptResponse struct {
	Outcome        StartAttemptOutcome `json:"outcome"`
	AttemptID      int                 `json:"attempt_id,omitempty"`
	AttemptSeq     int                 `json:"attempt_seq,omitempty"`
	Invocation     *AttemptInvocation  `json:"invocation,omitempty"`
	RetryAfterMS   *int64              `json:"retry_after_ms,omitempty"`
	TerminalReason string              `json:"terminal_reason,omitempty"`
}

// WireSecret exposes plaintext only for the no-store HTTPS transport and executor.
// Keep the key behind a pointer even for fmt traversal through private fields.
type WireSecret struct{ value *wireSecretValue }
type wireSecretValue struct{ key string }

func NewWireSecret(key string) WireSecret {
	if key == "" {
		return WireSecret{}
	}
	return WireSecret{value: &wireSecretValue{key: key}}
}

func (s WireSecret) Empty() bool { return s.value == nil }
func (s WireSecret) Plaintext() string {
	if s.Empty() {
		return ""
	}
	return s.value.key
}

func (s WireSecret) MarshalJSON() ([]byte, error) { return json.Marshal(s.Plaintext()) }
func (s *WireSecret) UnmarshalJSON(data []byte) error {
	var key string
	if err := json.Unmarshal(data, &key); err != nil {
		return err
	}
	*s = NewWireSecret(key)
	return nil
}

func (WireSecret) String() string                 { return "[REDACTED]" }
func (s WireSecret) GoString() string             { return s.String() }
func (s WireSecret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }
func (s WireSecret) LogValue() slog.Value         { return slog.StringValue(s.String()) }

// slog's JSON handler otherwise falls back to the plaintext wire representation.
func (AttemptInvocation) LogValue() slog.Value      { return slog.StringValue("[REDACTED]") }
func (r StartAttemptResponse) LogValue() slog.Value { return slog.StringValue(string(r.Outcome)) }

type AttemptInvocation struct {
	Protocol         ai.Protocol    `json:"protocol"`
	BaseURL          string         `json:"base_url"`
	Model            string         `json:"model"`
	System           string         `json:"system"`
	Messages         []ai.Message   `json:"messages"`
	Temperature      *float64       `json:"temperature,omitempty"`
	TopP             *float64       `json:"top_p,omitempty"`
	MaxOutputTokens  *int           `json:"max_output_tokens,omitempty"`
	ConnectTimeoutMS int64          `json:"connect_timeout_ms"`
	TotalTimeoutMS   int64          `json:"total_timeout_ms"`
	MaxResponseBytes int64          `json:"max_response_bytes"`
	ProviderFields   map[string]any `json:"provider_fields,omitempty"`
	APIKey           WireSecret     `json:"api_key,omitempty"`
}

func (a AttemptInvocation) ToAIInvocation() ai.Invocation {
	return ai.Invocation{APIKey: ai.NewSecret(a.APIKey.Plaintext()), Spec: ai.InvocationSpec{
		Protocol:        a.Protocol,
		BaseURL:         a.BaseURL,
		Model:           a.Model,
		System:          a.System,
		Messages:        a.Messages,
		Temperature:     a.Temperature,
		TopP:            a.TopP,
		MaxOutputTokens: a.MaxOutputTokens,
		ConnectTimeout: time.Duration(
			a.ConnectTimeoutMS,
		) * time.Millisecond,
		TotalTimeout:     time.Duration(a.TotalTimeoutMS) * time.Millisecond,
		MaxResponseBytes: a.MaxResponseBytes,
		ProviderFields:   a.ProviderFields,
	}}
}

type RenewLeaseResponse struct {
	Outcome         RenewLeaseOutcome `json:"outcome"`
	LeaseDurationMS int64             `json:"lease_duration_ms"`
	RemainingMS     int64             `json:"remaining_ms"`
	LeaseUntil      *time.Time        `json:"lease_until,omitempty"`
}

type ReleaseResponse struct {
	Outcome ReleaseOutcome `json:"outcome"`
}

type ProviderResult = ai.ExecuteResult
type ProviderError struct {
	Kind              ai.ExecuteErrorKind `json:"kind"`
	HTTPStatus        int                 `json:"http_status,omitempty"`
	RetryAfterMS      *int64              `json:"retry_after_ms,omitempty"`
	ProviderCode      string              `json:"provider_code,omitempty"`
	ProviderType      string              `json:"provider_type,omitempty"`
	ProviderMessage   string              `json:"provider_message,omitempty"`
	ProviderRequestID string              `json:"provider_request_id,omitempty"`
	BodyExcerpt       string              `json:"body_excerpt,omitempty"`
	Message           string              `json:"message"`
}

type CompleteAttemptResponse struct {
	ProtocolVersion string                    `json:"protocol_version,omitempty"`
	Outcome         CompleteAttemptOutcome    `json:"outcome"`
	Disposition     SettlementDisposition     `json:"disposition"`
	JobStatus       meta.IssueAIJobStatus     `json:"job_status,omitempty"`
	AttemptStatus   meta.IssueAIAttemptStatus `json:"attempt_status,omitempty"`
	ErrorClass      string                    `json:"error_class,omitempty"`
	TerminalReason  string                    `json:"terminal_reason,omitempty"`
	Published       bool                      `json:"published"`
	Requeued        bool                      `json:"requeued"`
	NextRetryAt     *time.Time                `json:"next_retry_at,omitempty"`
	Message         string                    `json:"message,omitempty"`
}
