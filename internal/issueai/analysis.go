// Package issueai implements Issue AI analysis and durable task execution.
package issueai

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/eimsound/lazy-observe/internal/ai"
)

const UntrustedTelemetryTag = "untrusted_telemetry"
const DefaultMaxErrorLine = 4 << 20

// Cause is one structured root-cause hypothesis returned by the LLM.
type Cause struct {
	Cause      string `json:"cause"`
	Confidence string `json:"confidence"`
	Evidence   string `json:"evidence"`
}

// Analysis is the strict JSON analysis contract persisted on an issue.
type Analysis struct {
	Summary          string   `json:"summary"`
	ProbableCauses   []Cause  `json:"probable_causes"`
	SuggestedActions []string `json:"suggested_actions"`
}

// ParseAnalysis extracts and validates a strict Analysis JSON object from raw
// model text.
func ParseAnalysis(raw string) (Analysis, error) {
	return ai.DecodeStrictJSONObject(raw, ValidateAnalysis)
}

// ValidateAnalysis normalizes and enforces field and length limits on Analysis.
func ValidateAnalysis(result Analysis) (Analysis, error) {
	result.Summary = strings.TrimSpace(result.Summary)
	if result.Summary == "" || utf8.RuneCountInString(result.Summary) > 150 || len(result.ProbableCauses) == 0 ||
		len(result.ProbableCauses) > 5 ||
		len(result.SuggestedActions) == 0 ||
		len(result.SuggestedActions) > 8 {
		return Analysis{}, errors.New("no valid issue AI analysis JSON object")
	}
	for j := range result.ProbableCauses {
		cause := &result.ProbableCauses[j]
		cause.Cause = strings.TrimSpace(cause.Cause)
		cause.Confidence = strings.TrimSpace(cause.Confidence)
		cause.Evidence = strings.TrimSpace(cause.Evidence)
		if cause.Cause == "" || utf8.RuneCountInString(cause.Cause) > 300 || cause.Evidence == "" ||
			utf8.RuneCountInString(cause.Evidence) > 500 ||
			(cause.Confidence != "high" && cause.Confidence != "medium" && cause.Confidence != "low") {
			return Analysis{}, errors.New("invalid probable cause")
		}
	}
	for j := range result.SuggestedActions {
		result.SuggestedActions[j] = strings.TrimSpace(result.SuggestedActions[j])
		if result.SuggestedActions[j] == "" || utf8.RuneCountInString(result.SuggestedActions[j]) > 500 {
			return Analysis{}, errors.New("invalid suggested action")
		}
	}
	return result, nil
}
