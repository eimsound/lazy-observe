package issueai

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/eimsound/lazy-observe/internal/meta"
)

const (
	// ContextSnapshotDigestAlgorithm names the deterministic digest algorithm
	// applied to the exact stored context_text bytes.
	ContextSnapshotDigestAlgorithm = "sha256"

	// ContextOmissionManifestVersion is the schema version of ContextOmissionManifest.
	ContextOmissionManifestVersion = 1

	// DefaultSnapshotVisibilityWait is the upper bound on waiting for freshly
	// ingested occurrences to become queryable before the first snapshot build
	// (PRD: "首次模型调用前最多等待五秒供索引可见").
	DefaultSnapshotVisibilityWait = 5 * time.Second

	// DefaultSnapshotVisibilityPollInterval is the polling cadence inside the
	// bounded index visibility wait (matching existing waitForEvidence).
	DefaultSnapshotVisibilityPollInterval = 200 * time.Millisecond

	// DefaultSnapshotMaxEvents bounds candidate error occurrences fetched up to
	// context_cutoff_at (PRD: "数量有界的近期 occurrence"; matches existing CollectContext).
	DefaultSnapshotMaxEvents = 100

	// DefaultSnapshotMaxOlderOccurrences bounds candidate older occurrences
	// after the latest occurrence (all remaining bounded events).
	DefaultSnapshotMaxOlderOccurrences = DefaultSnapshotMaxEvents - 1

	// DefaultSnapshotMaxStackFrames bounds innermost stack frames retained for
	// the latest occurrence's symbolicated stack trace.
	DefaultSnapshotMaxStackFrames = 50

	// DefaultSnapshotMaxOlderStackFrames bounds innermost stack frames retained
	// per older occurrence summary.
	DefaultSnapshotMaxOlderStackFrames = 5

	// DefaultSnapshotMaxTraceSpans bounds candidate spans retained from the
	// latest occurrence's exact trace.
	DefaultSnapshotMaxTraceSpans = 64

	// DefaultSnapshotMaxTraceLogs bounds candidate error/warn logs fetched for
	// the latest occurrence's trace_id (matches existing TraceLogs).
	DefaultSnapshotMaxTraceLogs = 30

	// DefaultSnapshotTraceLogWindow is the symmetric time window around the
	// latest occurrence timestamp for trace-ID logs, clamped at context_cutoff_at
	// (matches existing TraceLogs +/-2m).
	DefaultSnapshotTraceLogWindow = 2 * time.Minute

	// DefaultSnapshotMaxReleases bounds distinct release timeline entries
	// derived from cutoff-bounded occurrences (matches existing FormatReleases).
	DefaultSnapshotMaxReleases = 20

	// DefaultSnapshotMaxDistributionKeys bounds distinct distribution dimensions
	// (release, environment, tags, contexts; matches existing FormatDistributions).
	DefaultSnapshotMaxDistributionKeys = 20

	// DefaultSnapshotMaxDistributionValues bounds top values per distribution
	// dimension (matches existing topStringCounts).
	DefaultSnapshotMaxDistributionValues = 10

	// DefaultSnapshotMetricsHalfWindow is the symmetric time window around the
	// bounded first-seen anchor for related-service metrics, clamped at
	// context_cutoff_at (matches existing MetricsQuickCheck +/-30m).
	DefaultSnapshotMetricsHalfWindow = 30 * time.Minute

	// DefaultSnapshotMetricsStepSeconds is the query_range step in seconds for
	// related-service metrics (matches existing MetricsQuickCheck).
	DefaultSnapshotMetricsStepSeconds = 90

	// DefaultSnapshotMaxMetricPoints bounds downsampled points per metric series
	// (matches existing CompactMetricResponse).
	DefaultSnapshotMaxMetricPoints = 40

	// DefaultSnapshotMaxMetricSeriesPerQuery bounds candidate metric series per
	// metrics query so high-cardinality responses stay bounded.
	DefaultSnapshotMaxMetricSeriesPerQuery = 10

	// Field-level byte ceilings prevent hostile very long lines or fields from
	// bloating a single item or pushing the always-present issue identity past
	// the job's budget.
	MaxSnapshotFingerprintBytes  = 128
	MaxSnapshotTitleBytes        = 256
	MaxSnapshotShortFieldBytes   = 128
	MaxSnapshotFieldBytes        = 1024
	MaxSnapshotTraceLogLineBytes = 2048

	// minTruncatedItemBytes is the minimum remaining byte budget required to
	// keep a deterministically truncated prefix of the latest error stack item
	// rather than omitting it whole.
	minTruncatedItemBytes = 64

	// maxMetricUnixTimestampSeconds guards metric sample Unix timestamps against
	// extreme overflow values (well past year 2100).
	maxMetricUnixTimestampSeconds = 1e13

	// snapshotRootSpanParent is rendered as the parent identifier for root spans
	// that carry no CHILD_OF reference.
	snapshotRootSpanParent = "root"

	// snapshotSpanCutoffMargin is the fail-closed safety margin applied to Jaeger
	// span end times before comparing against context_cutoff_at. The Jaeger API
	// returns startTime and duration truncated to whole microseconds, so each
	// field can lose up to <1 us and the true nanosecond end can exceed the
	// reconstructed endTime (startTime + duration) by strictly less than 2 us.
	// Requiring endTime + 2us < cutoff guarantees no post-cutoff span leaks in.
	snapshotSpanCutoffMargin = 2 * time.Microsecond

	// snapshotMetricCutoffMargin is the fail-closed safety margin applied to
	// VictoriaMetrics sample timestamps before comparing against
	// context_cutoff_at. VictoriaMetrics floors ingested sample timestamps to
	// whole milliseconds, so a stored timestamp t stands for a real instant in
	// [t, t + 1 ms). Requiring t + 1 ms <= cutoff guarantees the real instant is
	// strictly before cutoff, and clamping query_range end to the latest whole
	// millisecond m with m + 1 ms <= cutoff prevents post-cutoff samples from
	// being fetched.
	snapshotMetricCutoffMargin = time.Millisecond

	// snapshotTraceHeaderItems is the single trace summary header line emitted
	// before trace span items in Category 2.
	snapshotTraceHeaderItems = 1

	// snapshotLatestOccurrenceCount is the single latest occurrence placed in
	// Category 1 and excluded from Category 3's older-occurrence candidate cap.
	snapshotLatestOccurrenceCount = 1

	// snapshotEventProjectedFields pins the exact VictoriaLogs fields read by
	// the snapshot builder so a future change to query.IssueEventsLogsQL cannot
	// silently widen the response; oversized responses are handled by the
	// deterministic limit-halving degradation sequence in fetchBoundedEvents.
	snapshotEventProjectedFields = "_time, timestamp, event_id, symbolicated_event, raw_event"
)

// ContextCategory identifies one evidence category in canonical priority order
// (PRD: "上下文按稳定顺序确定性裁剪且不调用额外模型：Issue 标识与最新错误/符号化栈、
// 准确 Trace/spans/trace-ID logs、较旧 occurrence、发布/部署/标签分布、相关服务指标").
type ContextCategory string

const (
	ContextCategoryIssueAndLatestError ContextCategory = "issue_and_latest_error"
	ContextCategoryTraceAndLogs        ContextCategory = "trace_and_logs"
	ContextCategoryOlderOccurrences    ContextCategory = "older_occurrences"
	ContextCategoryDistributions       ContextCategory = "distributions"
	ContextCategoryRelatedMetrics      ContextCategory = "related_metrics"
)

// AllContextCategories returns the single source of truth for evidence
// categories in priority order. Later tasks (B10 read API, B12 UI) consume
// this canonical list rather than duplicating category names.
func AllContextCategories() []ContextCategory {
	return []ContextCategory{
		ContextCategoryIssueAndLatestError,
		ContextCategoryTraceAndLogs,
		ContextCategoryOlderOccurrences,
		ContextCategoryDistributions,
		ContextCategoryRelatedMetrics,
	}
}

// SectionTitle returns the trusted constant section header emitted inside
// <untrusted_telemetry>. Headers come strictly from constants, never telemetry.
func (c ContextCategory) SectionTitle() string {
	switch c {
	case ContextCategoryIssueAndLatestError:
		return "ISSUE AND LATEST ERROR"
	case ContextCategoryTraceAndLogs:
		return "EXACT TRACE AND TRACE LOGS"
	case ContextCategoryOlderOccurrences:
		return "OLDER OCCURRENCES"
	case ContextCategoryDistributions:
		return "RELEASE, DEPLOYMENT AND TAG DISTRIBUTIONS"
	case ContextCategoryRelatedMetrics:
		return "RELATED SERVICE METRICS"
	default:
		return string(c)
	}
}

// ContextOmissionReason is the closed enumeration explaining why a category's
// evidence was partially omitted, fully omitted, or unavailable.
type ContextOmissionReason string

const (
	ContextOmissionReasonNone              ContextOmissionReason = "none"
	ContextOmissionReasonBudgetExhausted   ContextOmissionReason = "budget_exhausted"
	ContextOmissionReasonSourceUnavailable ContextOmissionReason = "source_unavailable"
	ContextOmissionReasonNoTrace           ContextOmissionReason = "no_trace"
	ContextOmissionReasonNoData            ContextOmissionReason = "no_data"
	ContextOmissionReasonNotApplicable     ContextOmissionReason = "not_applicable"
)

// AllContextOmissionReasons returns the canonical closed enumeration of
// omission reasons for B10 and B12.
func AllContextOmissionReasons() []ContextOmissionReason {
	return []ContextOmissionReason{
		ContextOmissionReasonNone,
		ContextOmissionReasonBudgetExhausted,
		ContextOmissionReasonSourceUnavailable,
		ContextOmissionReasonNoTrace,
		ContextOmissionReasonNoData,
		ContextOmissionReasonNotApplicable,
	}
}

// ContextSourceName identifies an upstream telemetry sub-source when reporting
// source_unavailable in the omission manifest.
type ContextSourceName string

const (
	ContextSourceTrace              ContextSourceName = "trace"
	ContextSourceTraceLogs          ContextSourceName = "trace_logs"
	ContextSourceMetricsErrorRate   ContextSourceName = "metrics_error_rate"
	ContextSourceMetricsRequestRate ContextSourceName = "metrics_request_rate"
)

// AllContextSourceNames returns the canonical closed list of optional
// enrichment sub-source identifiers.
func AllContextSourceNames() []ContextSourceName {
	return []ContextSourceName{
		ContextSourceTrace,
		ContextSourceTraceLogs,
		ContextSourceMetricsErrorRate,
		ContextSourceMetricsRequestRate,
	}
}

// ContextCleaningSummary records deterministic sanitization counts applied to
// untrusted telemetry before persisting the snapshot.
type ContextCleaningSummary struct {
	NULBytesRemoved          int `json:"nul_bytes_removed"`
	InvalidUTF8BytesReplaced int `json:"invalid_utf8_bytes_replaced"`
	ControlCharsRemoved      int `json:"control_chars_removed"`
	DelimitersEscaped        int `json:"delimiters_escaped"`
	SectionHeadersEscaped    int `json:"section_headers_escaped"`
	LongFieldsClipped        int `json:"long_fields_clipped"`
}

// ContextCategoryManifest records candidate, included, and omitted items and
// bytes for one evidence category in the omission manifest, along with the
// effective fetch cap (CandidateLimit) that bounded candidate collection.
//
// Invariants:
//   - CandidateItems == IncludedItems + OmittedItems
//   - CandidateBytes == IncludedBytes + OmittedBytes
//   - TruncatedItems <= IncludedItems
type ContextCategoryManifest struct {
	Category           ContextCategory       `json:"category"`
	CandidateLimit     int                   `json:"candidate_limit"`
	CandidateItems     int                   `json:"candidate_items"`
	IncludedItems      int                   `json:"included_items"`
	OmittedItems       int                   `json:"omitted_items"`
	TruncatedItems     int                   `json:"truncated_items"`
	CandidateBytes     int                   `json:"candidate_bytes"`
	IncludedBytes      int                   `json:"included_bytes"`
	OmittedBytes       int                   `json:"omitted_bytes"`
	Reason             ContextOmissionReason `json:"reason"`
	UnavailableSources []ContextSourceName   `json:"unavailable_sources,omitempty"`
}

// ContextOmissionManifest is the versioned, deterministic public manifest
// stored in issue_ai_context_snapshots.omission_manifest.
//
// Invariants:
//   - IncludedBytes == sum(c.IncludedBytes for c in Categories)
//   - IncludedBytes + OverheadBytes == TotalBytes == len(context_text)
//   - TotalBytes <= BudgetBytes
//   - Categories lists all categories in AllContextCategories() order.
type ContextOmissionManifest struct {
	Version         int                       `json:"version"`
	DigestAlgorithm string                    `json:"digest_algorithm"`
	CutoffAt        string                    `json:"cutoff_at"`
	BudgetBytes     int                       `json:"budget_bytes"`
	TotalBytes      int                       `json:"total_bytes"`
	IncludedBytes   int                       `json:"included_bytes"`
	OverheadBytes   int                       `json:"overhead_bytes"`
	Categories      []ContextCategoryManifest `json:"categories"`
	Cleaning        ContextCleaningSummary    `json:"cleaning"`
}

// ComputeContextDigest computes the deterministic SHA-256 hex digest of the
// exact stored context_text bytes.
func ComputeContextDigest(contextText string) string {
	sum := sha256.Sum256([]byte(contextText))
	return hex.EncodeToString(sum[:])
}

// ParseContextOmissionManifest unmarshals a persisted omission_manifest JSON
// document into the canonical typed manifest struct.
func ParseContextOmissionManifest(raw json.RawMessage) (ContextOmissionManifest, error) {
	if len(raw) == 0 {
		return ContextOmissionManifest{}, fmt.Errorf("%w: omission manifest is empty", meta.ErrIssueAIInvalidInput)
	}
	var manifest ContextOmissionManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return ContextOmissionManifest{}, fmt.Errorf("parse omission manifest: %w", err)
	}
	return manifest, nil
}

// ValidateContextOmissionManifest checks the version, public vocabulary and
// evidence accounting before a stored manifest is exposed to readers.
func ValidateContextOmissionManifest(m ContextOmissionManifest) error {
	if m.Version != ContextOmissionManifestVersion || m.DigestAlgorithm != ContextSnapshotDigestAlgorithm {
		return fmt.Errorf("%w: unsupported omission manifest version or digest", meta.ErrIssueAIInvalidInput)
	}
	clean := m.Cleaning
	if min(m.BudgetBytes, m.TotalBytes, m.IncludedBytes, m.OverheadBytes,
		clean.NULBytesRemoved, clean.InvalidUTF8BytesReplaced, clean.ControlCharsRemoved,
		clean.DelimitersEscaped, clean.SectionHeadersEscaped, clean.LongFieldsClipped) < 0 {
		return fmt.Errorf("%w: negative omission manifest count", meta.ErrIssueAIInvalidInput)
	}
	if len(m.Categories) == 0 {
		return fmt.Errorf("%w: empty omission manifest categories", meta.ErrIssueAIInvalidInput)
	}
	if m.TotalBytes > m.BudgetBytes || m.TotalBytes-m.OverheadBytes != m.IncludedBytes {
		return fmt.Errorf("%w: inconsistent omission manifest byte totals", meta.ErrIssueAIInvalidInput)
	}
	remaining := m.IncludedBytes
	seen := make(map[ContextCategory]bool)
	for i, c := range m.Categories {
		if seen[c.Category] {
			return fmt.Errorf("%w: duplicate category at index %d", meta.ErrIssueAIInvalidInput, i)
		}
		seen[c.Category] = true
		if !slices.Contains(AllContextCategories(), c.Category) ||
			!slices.Contains(AllContextOmissionReasons(), c.Reason) {
			return fmt.Errorf("%w: unknown category or reason at index %d", meta.ErrIssueAIInvalidInput, i)
		}
		for j, source := range c.UnavailableSources {
			if slices.Contains(c.UnavailableSources[:j], source) {
				return fmt.Errorf("%w: duplicate source at category index %d", meta.ErrIssueAIInvalidInput, i)
			}
			if !slices.Contains(AllContextSourceNames(), source) {
				return fmt.Errorf("%w: unknown source at category index %d", meta.ErrIssueAIInvalidInput, i)
			}
		}
		if min(c.CandidateLimit, c.CandidateItems, c.IncludedItems, c.OmittedItems, c.TruncatedItems,
			c.CandidateBytes, c.IncludedBytes, c.OmittedBytes) < 0 ||
			c.CandidateItems-c.IncludedItems != c.OmittedItems ||
			c.CandidateBytes-c.IncludedBytes != c.OmittedBytes || c.IncludedBytes > remaining || c.TruncatedItems > c.IncludedItems {
			return fmt.Errorf("%w: inconsistent counts at category index %d", meta.ErrIssueAIInvalidInput, i)
		}
		remaining -= c.IncludedBytes
	}
	if remaining != 0 {
		return fmt.Errorf("%w: inconsistent category byte sum", meta.ErrIssueAIInvalidInput)
	}
	return nil
}
