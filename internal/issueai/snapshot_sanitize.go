package issueai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/eimsound/lazy-observe/internal/ai"
	"github.com/eimsound/lazy-observe/internal/meta"
)

const inlineTruncatedSuffix = "...[truncated]"

// sanitizeTelemetryText deterministically cleans untrusted telemetry text so
// it is safe for both SQLite and PostgreSQL storage, cannot open or close the
// <untrusted_telemetry> block, cannot forge "== SECTION ==" headers, and fits
// within maxBytes when maxBytes > 0.
//
// Rules applied in fixed order (chosen so earlier character removals cannot
// re-form delimiter tags or section headers):
//  1. Decode rune-by-rune: each invalid UTF-8 byte (including UTF-8-encoded
//     surrogates) is replaced with U+FFFD; NUL bytes (0x00) are dropped;
//     CRLF/CR are normalized to LF; C0 controls (other than \t and \n), DEL
//     (0x7F), C1 controls (0x80..0x9F), and zero-width format characters
//     (U+200B, U+200C, U+200D, U+FEFF) are dropped.
//  2. Neutralize any line whose trimmed prefix starts with "==" by replacing
//     the leading "==" with "\==" so telemetry cannot forge section headers.
//  3. In singleLine mode, flatten \n and \t to ASCII space.
//  4. Neutralize untrusted delimiter tags: escape "</" to "<\/" via
//     ai.EscapeDelimiter, and escape any opening or spaced closing untrusted
//     telemetry tag ("<" followed by optional Unicode whitespace, optional "/"
//     and optional Unicode whitespace, then case-insensitive
//     "untrusted_telemetry") by inserting "\" after "<". Both use the same
//     DelimitersEscaped counter and are idempotent.
//  5. If maxBytes > 0 and len(out) > maxBytes, clip on a UTF-8 rune boundary
//     with "...[truncated]".
//  6. Trim trailing Unicode whitespace (unicode.IsSpace) before measurement.
func sanitizeTelemetryText(s string, singleLine bool, maxBytes int, stats *ContextCleaningSummary) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			if stats != nil {
				stats.InvalidUTF8BytesReplaced++
			}
			i++
			continue
		}
		i += size
		switch {
		case r == 0:
			if stats != nil {
				stats.NULBytesRemoved++
			}
		case r == '\r':
			// Collapse CRLF into a single newline.
			if i < len(s) && s[i] == '\n' {
				i++
			}
			b.WriteByte('\n')
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isDroppedZeroWidthRune(r):
			if stats != nil {
				stats.ControlCharsRemoved++
			}
		default:
			b.WriteRune(r)
		}
	}

	out := neutralizeSectionHeaders(b.String(), stats)
	if singleLine {
		out = strings.NewReplacer("\n", " ", "\t", " ").Replace(out)
	}
	out = escapeUntrustedDelimiters(out, stats)
	if maxBytes > 0 && len(out) > maxBytes {
		out = clipUTF8Inline(out, maxBytes)
		if stats != nil {
			stats.LongFieldsClipped++
		}
	}
	return strings.TrimRightFunc(out, unicode.IsSpace)
}

func isDroppedZeroWidthRune(r rune) bool {
	switch r {
	case '\u200b', '\u200c', '\u200d', '\ufeff':
		return true
	default:
		return false
	}
}

// escapeUntrustedDelimiters neutralizes closing delimiter sequences ("</") and
// any case-insensitive opening or spaced-closing "<untrusted_telemetry" tag so
// telemetry can never open or close the untrusted wrapper block. Idempotent.
func escapeUntrustedDelimiters(s string, stats *ContextCleaningSummary) string {
	out := s
	if n := strings.Count(out, "</"); n > 0 {
		out = ai.EscapeDelimiter(out)
		if stats != nil {
			stats.DelimitersEscaped += n
		}
	}
	if !strings.ContainsRune(out, '<') {
		return out
	}

	var b strings.Builder
	escaped := 0
	last := 0
	for i := 0; i < len(out); i++ {
		if out[i] != '<' {
			continue
		}
		if matchesUntrustedTagAt(out, i+1) {
			if escaped == 0 {
				b.Grow(len(out) + 8)
			}
			b.WriteString(out[last : i+1])
			b.WriteByte('\\')
			last = i + 1
			escaped++
		}
	}
	if escaped == 0 {
		return out
	}
	b.WriteString(out[last:])
	if stats != nil {
		stats.DelimitersEscaped += escaped
	}
	return b.String()
}

// matchesUntrustedTagAt reports whether s[pos:] begins with optional Unicode
// whitespace, an optional "/" followed by optional Unicode whitespace, and the
// ASCII case-insensitive UntrustedTelemetryTag name.
func matchesUntrustedTagAt(s string, pos int) bool {
	i := skipUnicodeSpaces(s, pos)
	if i < len(s) && s[i] == '/' {
		i = skipUnicodeSpaces(s, i+1)
	}
	tagLen := len(UntrustedTelemetryTag)
	if i+tagLen > len(s) {
		return false
	}
	if !strings.EqualFold(s[i:i+tagLen], UntrustedTelemetryTag) {
		return false
	}
	return true
}

func skipUnicodeSpaces(s string, pos int) int {
	for pos < len(s) {
		r, size := utf8.DecodeRuneInString(s[pos:])
		if !unicode.IsSpace(r) {
			break
		}
		pos += size
	}
	return pos
}

// cleanRawJSONWireBytes removes literal 0x00 bytes and replaces raw invalid
// UTF-8 byte sequences (including raw UTF-8-encoded surrogates) with U+FFFD
// before json.Unmarshal so hostile telemetry remains parseable and cleaning
// counts remain accurate. Clean valid-UTF-8 inputs take a zero-allocation fast
// path.
func cleanRawJSONWireBytes(raw []byte, stats *ContextCleaningSummary) []byte {
	if bytes.IndexByte(raw, 0) < 0 && utf8.Valid(raw) {
		return raw
	}
	out := make([]byte, 0, len(raw))
	nulRemoved := 0
	invalidReplaced := 0
	for i := 0; i < len(raw); {
		if raw[i] == 0 {
			nulRemoved++
			i++
			continue
		}
		r, size := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && size == 1 {
			out = utf8.AppendRune(out, utf8.RuneError)
			invalidReplaced++
			i++
			continue
		}
		out = append(out, raw[i:i+size]...)
		i += size
	}
	if stats != nil {
		stats.NULBytesRemoved += nulRemoved
		stats.InvalidUTF8BytesReplaced += invalidReplaced
	}
	return out
}

// neutralizeSectionHeaders prevents telemetry lines from starting with "=="
// (with optional leading spaces/tabs) so untrusted text cannot visually forge
// trusted "== <CATEGORY> ==" boundaries.
func neutralizeSectionHeaders(s string, stats *ContextCleaningSummary) string {
	if !strings.Contains(s, "==") {
		return s
	}
	lines := strings.Split(s, "\n")
	changed := false
	for idx, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "==") {
			leadLen := len(line) - len(trimmed)
			lines[idx] = line[:leadLen] + `\==` + trimmed[2:]
			changed = true
			if stats != nil {
				stats.SectionHeadersEscaped++
			}
		}
	}
	if !changed {
		return s
	}
	return strings.Join(lines, "\n")
}

// clipUTF8Inline clips value to at most maxBytes on a UTF-8 rune boundary,
// appending "...[truncated]" when truncated.
func clipUTF8Inline(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	if maxBytes <= len(inlineTruncatedSuffix) {
		return inlineTruncatedSuffix[:maxBytes]
	}
	limit := maxBytes - len(inlineTruncatedSuffix)
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return strings.TrimRightFunc(value[:limit], unicode.IsSpace) + inlineTruncatedSuffix
}

// clipUTF8Block clips a multi-line block on a UTF-8 rune boundary using
// ai.ClipUTF8 ("\n...[truncated]"), guaranteeing len(result) <= maxBytes and no
// trailing Unicode whitespace.
func clipUTF8Block(value string, maxBytes int) string {
	clipped := ai.ClipUTF8(value, maxBytes)
	return strings.TrimRightFunc(clipped, unicode.IsSpace)
}

// decodeJSONMapWithNumbers decodes a JSON object while preserving arbitrary
// JSON numbers via json.Decoder.UseNumber so out-of-range numbers do not fail
// decoding or lose determinism. It rejects null, non-object JSON, and trailing
// tokens.
func decodeJSONMapWithNumbers(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, fmt.Errorf("expected JSON object, got null")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing token in JSON object")
	}
	return out, nil
}

// sanitizeJSONValue recursively cleans a decoded JSON value for deterministic
// canonical serialization: strings and map keys are sanitized, and extreme
// JSON numbers beyond meta.IssueAIMaxJSONNumberExponent are stringified.
func sanitizeJSONValue(v any, stats *ContextCleaningSummary) any {
	switch val := v.(type) {
	case nil:
		return nil
	case bool:
		return val
	case string:
		return sanitizeTelemetryText(val, true, MaxSnapshotFieldBytes, stats)
	case json.Number:
		numText := sanitizeTelemetryText(val.String(), true, MaxSnapshotShortFieldBytes, stats)
		if isSafeJSONNumber(numText) {
			return json.Number(numText)
		}
		return numText
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return "non_finite"
		}
		if val == 0 {
			val = 0 // normalize -0 to 0
		}
		return json.Number(strconv.FormatFloat(val, 'g', 6, 64))
	case []any:
		out := make([]any, 0, len(val))
		for _, elem := range val {
			out = append(out, sanitizeJSONValue(elem, stats))
		}
		return out
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(val))
		for _, k := range keys {
			cleanKey := sanitizeTelemetryText(k, true, MaxSnapshotShortFieldBytes, stats)
			if cleanKey == "" {
				continue
			}
			out[cleanKey] = sanitizeJSONValue(val[k], stats)
		}
		return out
	default:
		return sanitizeTelemetryText(fmt.Sprint(val), true, MaxSnapshotFieldBytes, stats)
	}
}

// isSafeJSONNumber verifies that a JSON number token satisfies the cross-dialect
// PostgreSQL JSONB exponent and digit limits enforced by internal/meta.
func isSafeJSONNumber(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '-' {
		i++
		if i >= len(s) {
			return false
		}
	}
	intDigits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		intDigits++
		i++
	}
	if intDigits == 0 {
		return false
	}
	fracDigits := 0
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			fracDigits++
			i++
		}
		if fracDigits == 0 {
			return false
		}
	}
	expVal := 0
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			if expVal <= meta.IssueAIMaxJSONNumberExponent {
				expVal = expVal*10 + int(s[i]-'0')
			}
			i++
		}
		if expDigits == 0 {
			return false
		}
	}
	if i != len(s) {
		return false
	}
	return intDigits <= meta.IssueAIMaxJSONNumberExponent &&
		fracDigits <= meta.IssueAIMaxJSONNumberExponent &&
		expVal <= meta.IssueAIMaxJSONNumberExponent
}

// marshalCanonicalJSON encodes v deterministically without HTML escaping
// (<, >, &) and ensures any untrusted delimiter sequence inside serialized JSON
// strings is neutralized without breaking JSON validity.
func marshalCanonicalJSON(v any, stats *ContextCleaningSummary) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	out := strings.TrimRightFunc(buf.String(), unicode.IsSpace)
	if n := strings.Count(out, "</"); n > 0 {
		out = ai.EscapeDelimiter(out)
		if stats != nil {
			stats.DelimitersEscaped += n
		}
	}
	if strings.ContainsRune(out, '<') {
		var escapedBuf strings.Builder
		escaped := 0
		last := 0
		for i := 0; i < len(out); i++ {
			if out[i] == '<' && matchesUntrustedTagAt(out, i+1) {
				if escaped == 0 {
					escapedBuf.Grow(len(out) + 16)
				}
				escapedBuf.WriteString(out[last:i])
				escapedBuf.WriteString(`\u003c`)
				last = i + 1
				escaped++
			}
		}
		if escaped > 0 {
			escapedBuf.WriteString(out[last:])
			out = escapedBuf.String()
			if stats != nil {
				stats.DelimitersEscaped += escaped
			}
		}
	}
	return out, nil
}
