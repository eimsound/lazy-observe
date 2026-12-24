package ai

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eimsound/lazy-observe/internal/outbound"
)

type ExecuteErrorKind string

const (
	ExecuteErrorInvalidInvocation ExecuteErrorKind = "invalid_invocation"
	ExecuteErrorOutboundBlocked   ExecuteErrorKind = "outbound_blocked"
	ExecuteErrorConnectTimeout    ExecuteErrorKind = "connect_timeout"
	ExecuteErrorTotalTimeout      ExecuteErrorKind = "total_timeout"
	ExecuteErrorCanceled          ExecuteErrorKind = "canceled"
	ExecuteErrorNetwork           ExecuteErrorKind = "network"
	ExecuteErrorHTTPError         ExecuteErrorKind = "http_error"
	ExecuteErrorResponseTooLarge  ExecuteErrorKind = "response_too_large"
	ExecuteErrorMalformedResponse ExecuteErrorKind = "malformed_response"
)

// ExecuteError carries provider facts without deciding whether to retry.
type ExecuteError struct {
	Kind              ExecuteErrorKind `json:"kind"`
	HTTPStatus        int              `json:"http_status,omitempty"`
	RetryAfter        *time.Duration   `json:"retry_after,omitempty"`
	ProviderCode      string           `json:"provider_code,omitempty"`
	ProviderType      string           `json:"provider_type,omitempty"`
	ProviderMessage   string           `json:"provider_message,omitempty"`
	ProviderRequestID string           `json:"provider_request_id,omitempty"`
	BodyExcerpt       string           `json:"body_excerpt,omitempty"`
	Message           string           `json:"message"`
	Err               error            `json:"-"`
}

func (e *ExecuteError) Error() string { return e.Message }
func (e *ExecuteError) Unwrap() error { return e.Err }

func IsExecuteErrorKind(err error, kind ExecuteErrorKind) bool {
	var target *ExecuteError
	return errors.As(err, &target) && target.Kind == kind
}

func transportFailure(
	ctx context.Context,
	err error,
	connected bool,
	status int,
	id string,
	mask maskFunc,
) *ExecuteError {
	kind, message := ExecuteErrorNetwork, "provider request failed"
	var netErr net.Error
	switch {
	case errors.Is(err, outbound.ErrInvalidTarget):
		kind, message = ExecuteErrorOutboundBlocked, mask.diagnostic(err.Error())
	case errors.Is(err, outbound.ErrBlockedAddress), errors.Is(err, outbound.ErrRedirectBlocked):
		kind, message = ExecuteErrorOutboundBlocked, outbound.SanitizeError(err)
	case errors.Is(context.Cause(ctx), errConnectTimeout):
		kind, message = ExecuteErrorConnectTimeout, errConnectTimeout.Error()
		err = context.DeadlineExceeded
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		kind, message = ExecuteErrorTotalTimeout, "provider request timed out"
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
		kind, message = ExecuteErrorCanceled, "provider request canceled"
	case !connected && errors.As(err, &netErr) && netErr.Timeout():
		kind, message = ExecuteErrorConnectTimeout, errConnectTimeout.Error()
	}
	// A malformed status line or redirect URL can echo the key inside url.Error.
	// Keep inspectable causes unless their text contains the credential.
	if cause := err.Error(); mask(cause) != cause {
		err = nil
	}
	return &ExecuteError{Kind: kind, HTTPStatus: status, ProviderRequestID: mask(id), Message: mask(message), Err: err}
}

func retryAfter(value string, now time.Time) *time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		if seconds > math.MaxInt64/uint64(time.Second) {
			return nil
		}
		return new(time.Duration(seconds) * time.Second)
	}
	at, err := http.ParseTime(value)
	if err != nil || at.Before(now) || at.After(now.Add(math.MaxInt64)) {
		return nil
	}
	return new(at.Sub(now))
}

func httpFailure(resp *http.Response, data []byte, id string, mask maskFunc) *ExecuteError {
	type details struct {
		Code    json.RawMessage `json:"code"`
		Type    json.RawMessage `json:"type"`
		Message json.RawMessage `json:"message"`
	}
	var envelope struct {
		details
		Error json.RawMessage `json:"error"`
		ID    json.RawMessage `json:"id"`
	}
	var d details
	if json.Unmarshal(data, &envelope) == nil {
		id = firstID(id, stringField(envelope.ID))
		d = envelope.details
		if raw := envelope.Error; len(raw) > 0 {
			switch raw[0] {
			case '"':
				d.Message = raw
			case '{':
				// Keep top-level fields the nested object omits.
				_ = json.Unmarshal(raw, &d)
			}
		}
	}
	excerpt := mask.diagnostic(string(data))
	msg := mask.diagnostic(stringField(d.Message))
	if msg == "" {
		msg = excerpt
	}
	summary := msg
	if summary == "" {
		summary = http.StatusText(resp.StatusCode)
	}
	return &ExecuteError{
		Kind:              ExecuteErrorHTTPError,
		HTTPStatus:        resp.StatusCode,
		RetryAfter:        retryAfter(resp.Header.Get("Retry-After"), time.Now()),
		ProviderCode:      mask.diagnostic(rawText(d.Code)),
		ProviderType:      mask.diagnostic(stringField(d.Type)),
		ProviderMessage:   msg,
		ProviderRequestID: mask(id),
		BodyExcerpt:       excerpt,
		Message:           mask("provider: " + summary),
	}
}

type maskFunc func(string) string

func newMask(key Secret) maskFunc {
	if key.Empty() {
		return func(s string) string { return s }
	}
	raw := key.plaintext()
	quoted := strconv.Quote(raw)
	var buf strings.Builder
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(raw)
	plain := buf.String()[1 : buf.Len()-2] // Drop quotes and Encoder's newline.
	html, path := jsonStringBody(raw), url.PathEscape(raw)
	forms := []string{
		raw, url.QueryEscape(raw), path, quoted[1 : len(quoted)-1],
		jsonStringBody(path), // Path escaping can leave an HTML-sensitive ampersand.
		html, strings.ReplaceAll(html, "/", `\/`), plain, strings.ReplaceAll(plain, "/", `\/`),
		jsonStringBody(html), // Preserve matching of an already quoted Go string in a JSON field.
	}
	sort.Slice(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) })
	var pairs []string
	seen := make(map[string]bool)
	for _, v := range forms {
		if seen[v] {
			continue
		}
		seen[v] = true
		pairs = append(pairs, v, outbound.RedactedValue)
	}
	return strings.NewReplacer(pairs...).Replace
}

func jsonStringBody(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded[1 : len(encoded)-1])
}

// Mask before URL normalization can split a key, and again afterwards in
// case normalization decoded it. Never cut a rune or a redaction marker.
func (mask maskFunc) diagnostic(value string) string {
	text := strings.ToValidUTF8(mask(outbound.SanitizeText(mask(value))), "�")
	const limit = 4 << 10
	if len(text) <= limit {
		return text
	}
	end := limit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	i := strings.LastIndexByte(text[:end], '[')
	if i >= 0 && i+len(outbound.RedactedValue) > end && strings.HasPrefix(text[i:], outbound.RedactedValue) {
		end = i
	}
	return text[:end]
}
