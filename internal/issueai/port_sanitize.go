package issueai

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/issueai/agentapi"
	"github.com/eimsound/lazy-observe/internal/meta"
	"github.com/eimsound/lazy-observe/internal/outbound"
)

var postgresDSN = regexp.MustCompile(`(?i)postgres(?:ql)?://[^\s"']+`)

func safeLogText(s string) string {
	s = postgresDSN.ReplaceAllString(cleanText(s), outbound.RedactedValue)
	return outbound.SanitizeText(s)
}

func cleanText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
}

// Preserve the original usage spelling, whitespace and duplicate keys. Replace
// only unsafe tokens. Tool arguments can also be opaque, non-JSON text.
func cleanJSONText(s string) string {
	s = cleanText(s)
	if !json.Valid([]byte(s)) {
		return s
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var out strings.Builder
	last := 0
	for {
		before := int(dec.InputOffset())
		tok, err := dec.Token()
		if err != nil {
			break
		}
		end := int(dec.InputOffset())
		var replacement string
		switch v := tok.(type) {
		case json.Number:
			if isSafeJSONNumber(string(v)) {
				continue
			}
			replacement = `"` + string(v) + `"`
		case string:
			// encoding/json decodes unpaired UTF-16 surrogates as U+FFFD.
			if !strings.ContainsAny(v, "\x00\uFFFD") {
				continue
			}
			encoded, _ := json.Marshal(cleanText(v))
			replacement = string(encoded)
		default:
			continue
		}
		start := before
		for start < end && strings.ContainsRune(" \r\n\t,:", rune(s[start])) {
			start++
		}
		out.WriteString(s[last:start])
		out.WriteString(replacement)
		last = end
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

func cleanResult(r agentapi.ProviderResult) agentapi.ProviderResult {
	r.Content = cleanText(r.Content)
	r.Reasoning = cleanText(r.Reasoning)
	r.RawUsage = cleanJSONText(r.RawUsage)
	r.ProviderRequestID = cleanText(r.ProviderRequestID)
	r.Model = cleanText(r.Model)
	r.FinishReason.Raw = cleanText(r.FinishReason.Raw)
	r.FinishReason.Category = cleanText(r.FinishReason.Category)
	r.ToolCalls = append([]ai.ToolCall(nil), r.ToolCalls...)
	for i, c := range r.ToolCalls {
		r.ToolCalls[i] = ai.ToolCall{
			ID:        cleanText(c.ID),
			Type:      cleanText(c.Type),
			Name:      cleanText(c.Name),
			Arguments: cleanJSONText(c.Arguments),
		}
	}
	return r
}

func cleanError(e agentapi.ProviderError) agentapi.ProviderError {
	e.Kind = ai.ExecuteErrorKind(cleanText(string(e.Kind)))
	e.ProviderCode = cleanText(e.ProviderCode)
	e.ProviderType = cleanText(e.ProviderType)
	e.ProviderMessage = cleanText(e.ProviderMessage)
	e.ProviderRequestID = cleanText(e.ProviderRequestID)
	e.BodyExcerpt = cleanText(e.BodyExcerpt)
	e.Message = cleanText(e.Message)
	return e
}

func errorSummary(s string) *string {
	count := 0
	for i := range s {
		if count == meta.IssueAIMaxErrorMessageRunes {
			return new(s[:i])
		}
		count++
	}
	return &s
}

func httpStatus(status int) *int {
	if status < 100 || status > 999 {
		return nil
	}
	return &status
}
