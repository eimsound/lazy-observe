package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/eimsound/lazy-observe/internal/outbound"
)

func executionFailure(t *testing.T, err error, kind ExecuteErrorKind) *ExecuteError {
	t.Helper()
	var failure *ExecuteError
	if !errors.As(err, &failure) || !IsExecuteErrorKind(err, kind) || failure.Message == "" {
		t.Fatalf("want %s got %+v", kind, failure)
	}
	return failure
}

func TestExecuteHTTPError(t *testing.T) {
	inv := Invocation{Spec: testSpec(ProtocolOpenAICompatible, "")}
	for _, tc := range []struct {
		header   string
		min, max time.Duration
	}{
		{"42", 42 * time.Second, 42 * time.Second},
		{"0", 0, 0},
		{time.Now().Add(time.Minute).UTC().Format(http.TimeFormat), 50 * time.Second, time.Minute},
		{"-1", -1, -1}, {"9223372037", -1, -1}, {"18446744073709551616", -1, -1},
		{"Fri, 31 Dec 9999 23:59:59 GMT", -1, -1}, {"bad", -1, -1},
	} {
		const body = `{"id":"request","error":{"message":"slow down","type":"rate_limit","code":429}}`
		_, err := executeFixture(t, inv, 429, map[string]string{"Retry-After": tc.header}, body)
		e := executionFailure(t, err, ExecuteErrorHTTPError)
		if e.HTTPStatus != 429 || e.ProviderRequestID != "request" || e.ProviderCode != "429" ||
			e.ProviderMessage != "slow down" ||
			e.ProviderType != "rate_limit" ||
			e.BodyExcerpt != body {
			t.Fatalf("incorrect HTTP error: %#v", e)
		}
		if tc.min < 0 {
			if e.RetryAfter != nil {
				t.Errorf("accepted %s", tc.header)
			}
		} else if e.RetryAfter == nil || *e.RetryAfter < tc.min || *e.RetryAfter > tc.max {
			t.Errorf("incorrect Retry-After for %s: %v", tc.header, e.RetryAfter)
		}
	}
	_, err := executeFixture(t, inv, 503, nil, `{"error":"busy"}`)
	if e := executionFailure(t, err, ExecuteErrorHTTPError); e.ProviderMessage != "busy" {
		t.Fatal(e)
	}
}

func TestExecuteErrorRedaction(t *testing.T) {
	inv := Invocation{Spec: testSpec(ProtocolAnthropic, ""), APIKey: NewSecret(fixtureKey)}
	for _, form := range keyForms() {
		encoded, _ := json.Marshal(form)
		body := strings.ReplaceAll(`{"error":{"message":KEY,"type":KEY,"code":KEY}}`, "KEY", string(encoded))
		_, err := executeFixture(t, inv, 400, map[string]string{"Request-Id": form}, body)
		e := executionFailure(t, err, ExecuteErrorHTTPError)
		for _, field := range []string{e.ProviderRequestID, e.ProviderCode, e.ProviderType, e.ProviderMessage, e.Message, e.Error(), e.BodyExcerpt} {
			if strings.Contains(field, "private-value") || !strings.Contains(field, "[REDACTED]") {
				t.Errorf("unmasked %q", field)
			}
		}
		for _, prefix := range []string{strings.Repeat("a", 4080), strings.Repeat("b", 4093)} {
			for _, structured := range []bool{false, true} {
				body := prefix + form + strings.Repeat("!", 100)
				if structured {
					data, _ := json.Marshal(map[string]string{"message": body})
					body = string(data)
				}
				_, err := executeFixture(t, inv, 500, nil, body)
				e := executionFailure(t, err, ExecuteErrorHTTPError)
				for _, v := range []string{e.BodyExcerpt, e.ProviderMessage} {
					if len(v) > 4096 || len(v) < 4080 || !utf8.ValidString(v) || strings.Contains(v, "pri") ||
						strings.Contains(strings.ReplaceAll(v, "[REDACTED]", ""), "[") {
						t.Fatalf("invalid excerpt tail %q", v[max(0, len(v)-30):])
					}
				}
			}
		}
	}
	_, err := executeFixture(t, inv, 500, nil, strings.Repeat("文", 2000))
	e := executionFailure(t, err, ExecuteErrorHTTPError)
	if len(e.BodyExcerpt) != 4095 || !utf8.ValidString(e.BodyExcerpt) {
		t.Fatal("split rune")
	}
	_, err = executeFixture(
		t,
		inv,
		400,
		nil,
		`{"error":{"type":"https://example.org/path?token=internal","message":"Bearer internal"}}`,
	)
	e = executionFailure(t, err, ExecuteErrorHTTPError)
	if strings.Contains(e.ProviderType+e.ProviderMessage+e.BodyExcerpt, "internal") {
		t.Fatal("diagnostic contains token")
	}
	inv.APIKey = NewSecret("private-value")
	_, err = executeFixture(t, inv, 400, nil, `{"error":{"type":"https://example.org/pr%69vate-value"}}`)
	e = executionFailure(t, err, ExecuteErrorHTTPError)
	if strings.Contains(e.ProviderType+e.BodyExcerpt, "private-value") {
		t.Fatal("URL normalization restored a credential")
	}
}

func TestExecuteStopsAtReadLimit(t *testing.T) {
	for _, tc := range []struct {
		status int
		bytes  int
		kind   ExecuteErrorKind
	}{
		{200, 33, ExecuteErrorResponseTooLarge},
		{503, 1 << 20, ExecuteErrorHTTPError},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, strings.Repeat("a", tc.bytes))
				w.(http.Flusher).Flush()
				<-release
			}))
			defer server.Close()
			defer close(release)
			s := testSpec(ProtocolOllama, server.URL)
			s.MaxResponseBytes = 32
			_, err := testExecutor().Execute(t.Context(), Invocation{Spec: s})
			e := executionFailure(t, err, tc.kind)
			if tc.status == 503 && len(e.BodyExcerpt) != 4096 {
				t.Fatal("wrong excerpt size")
			}
		})
	}
}

func TestExecuteBoundedResponses(t *testing.T) {
	inv := Invocation{Spec: testSpec(ProtocolOpenAICompatible, ""), APIKey: NewSecret("private")}
	const body = `{"choices":[{"message":{"content":"x"}}]}`
	for _, tc := range []struct {
		limit int64
		body  string
		kind  ExecuteErrorKind
	}{
		{int64(len(body)), body, ""},
		{int64(len(body)), body + " ", ExecuteErrorResponseTooLarge},
		{0, strings.Repeat(" ", 8<<20) + body, ExecuteErrorResponseTooLarge},
		{0, "", ExecuteErrorMalformedResponse},
		{0, "not JSON", ExecuteErrorMalformedResponse},
		{0, `{"choices":[]}`, ExecuteErrorMalformedResponse},
		{0, `{"choices":[{}]}`, ExecuteErrorMalformedResponse},
		{0, `{"choices":[{"message":{"content":{}}}]}`, ExecuteErrorMalformedResponse},
		{0, body + body, ExecuteErrorMalformedResponse},
	} {
		inv.Spec.MaxResponseBytes = tc.limit
		_, err := executeFixture(t, inv, 200, map[string]string{"X-Request-Id": "id-private"}, tc.body)
		if tc.kind == "" {
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		e := executionFailure(t, err, tc.kind)
		if e.HTTPStatus != 200 || e.ProviderRequestID != "id-[REDACTED]" {
			t.Fatal("lost response headers")
		}
	}
}

func TestExecutorPolicy(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	inv := Invocation{Spec: testSpec(ProtocolAnthropic, server.URL), APIKey: NewSecret(fixtureKey)}
	_, err := NewExecutor(ExecutorConfig{}).Execute(t.Context(), inv)
	executionFailure(t, err, ExecuteErrorOutboundBlocked)
	if !errors.Is(err, outbound.ErrBlockedAddress) || count.Load() != 0 {
		t.Fatalf("private address: %v", err)
	}
	_, err = testExecutor().Execute(t.Context(), inv)
	executionFailure(t, err, ExecuteErrorOutboundBlocked)
	if !errors.Is(err, outbound.ErrRedirectBlocked) || count.Load() != 1 {
		t.Fatalf("redirect: %v", err)
	}
	inv.Spec.Model = ""
	_, err = testExecutor().Execute(t.Context(), inv)
	executionFailure(t, err, ExecuteErrorInvalidInvocation)
	if count.Load() != 1 {
		t.Fatal("sent invalid invocation")
	}
}

func TestExecuteTimeouts(t *testing.T) {
	// A listening socket without a TLS peer leaves the handshake pending.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	inv := Invocation{Spec: testSpec(ProtocolOllama, "https://"+ln.Addr().String())}
	inv.Spec.ConnectTimeout = 100 * time.Millisecond
	_, err = testExecutor().Execute(t.Context(), inv)
	executionFailure(t, err, ExecuteErrorConnectTimeout)
	inv.Spec.ConnectTimeout, inv.Spec.TotalTimeout = time.Second, 100*time.Millisecond
	_, err = testExecutor().Execute(t.Context(), inv)
	executionFailure(t, err, ExecuteErrorTotalTimeout)
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	_, err = testExecutor().Execute(expired, inv)
	executionFailure(t, err, ExecuteErrorTotalTimeout)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = testExecutor().Execute(ctx, inv)
	executionFailure(t, err, ExecuteErrorCanceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("missing cancellation cause")
	}

	for _, tc := range []struct {
		name   string
		status int
		kind   ExecuteErrorKind
	}{
		{"headers", 0, ExecuteErrorTotalTimeout},
		{"body", 200, ExecuteErrorTotalTimeout},
		{"error body", 503, ExecuteErrorTotalTimeout},
		{"truncated", 200, ExecuteErrorNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.Header().Set("X-Request-ID", "id-private")
					w.Header().Set("Retry-After", "3")
					w.Header().Set("Content-Length", "100")
					w.WriteHeader(tc.status)
					io.WriteString(w, "partial")
					w.(http.Flusher).Flush()
				}
				if tc.kind != ExecuteErrorNetwork {
					<-release
				}
			}))
			defer server.Close()
			defer close(release)
			s := testSpec(ProtocolOllama, server.URL)
			s.ConnectTimeout, s.TotalTimeout = 100*time.Millisecond, 200*time.Millisecond
			_, err := testExecutor().Execute(t.Context(), Invocation{Spec: s, APIKey: NewSecret("private")})
			e := executionFailure(t, err, tc.kind)
			if tc.status == 503 && (e.RetryAfter == nil || *e.RetryAfter != 3*time.Second) {
				t.Error("lost Retry-After")
			}
			if e.HTTPStatus != tc.status || (tc.status != 0 && e.ProviderRequestID != "id-[REDACTED]") ||
				e.BodyExcerpt != "" {
				t.Fatalf("wrong partial response: %#v", e)
			}
		})
	}
}

func TestExecuteRedirectScrubsCause(t *testing.T) {
	for _, tc := range []struct{ key, location, quoted string }{
		{"simple-secret", "/next?key=simple-secret", "simple-secret"},
		{"quoted\u00a0\"\\secret", "/next?key=quoted\u00a0\"\\secret", `quoted\u00a0\"\\secret`},
		{"encoded+/secret", "/next?key=encoded%2B%2Fsecret", "encoded%2B%2Fsecret"},
	} {
		inv := Invocation{Spec: testSpec(ProtocolAnthropic, ""), APIKey: NewSecret(tc.key)}
		headers := map[string]string{"Location": tc.location, "X-Request-ID": tc.key}
		_, err := executeFixture(t, inv, 302, headers, "")
		e := executionFailure(t, err, ExecuteErrorOutboundBlocked)
		if e.HTTPStatus != 302 || e.ProviderRequestID != "[REDACTED]" {
			t.Error("lost status or unmasked request id")
		}
		for _, cause := range []error{e, e.Err} {
			if cause != nil && (strings.Contains(cause.Error(), tc.key) || strings.Contains(cause.Error(), tc.quoted)) {
				t.Error("redirect exposed credential")
			}
		}
	}
}

func TestExecuteTransportTimeoutPhase(t *testing.T) {
	for _, tc := range []struct {
		connected bool
		want      ExecuteErrorKind
	}{
		{false, ExecuteErrorConnectTimeout},
		{true, ExecuteErrorNetwork},
	} {
		err := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ETIMEDOUT}
		e := transportFailure(t.Context(), err, tc.connected, 0, "", newMask(Secret{}))
		executionFailure(t, e, tc.want)
	}
}

func TestExecuteErrorDiagnostics(t *testing.T) {
	inv := Invocation{Spec: testSpec(ProtocolOpenAICompatible, ""), APIKey: NewSecret("abc;SECRETTAIL")}
	for _, tc := range []struct{ body, kind string }{
		{`{"id":5,"message":"slow","type":"rate","code":"wait"}`, "rate"},
		{`{"message":"slow","type":5,"code":"wait"}`, ""},
		{`{"error":null,"message":"slow","type":"rate","code":"wait"}`, "rate"},
		{`{"error":{"message":"slow","type":7,"code":"wait"}}`, ""},
	} {
		_, err := executeFixture(t, inv, 429, nil, tc.body)
		e := executionFailure(t, err, ExecuteErrorHTTPError)
		if e.ProviderCode != "wait" || e.ProviderMessage != "slow" || e.ProviderType != tc.kind {
			t.Errorf("lost diagnostics: %#v", e)
		}
	}
	_, err := executeFixture(t, inv, 401, nil, `{"message":"api_key=abc;SECRETTAIL Bearer abc;SECRETTAIL"}`)
	e := executionFailure(t, err, ExecuteErrorHTTPError)
	if strings.Contains(e.ProviderMessage+e.BodyExcerpt+e.Error(), "SECRETTAIL") {
		t.Fatal("sanitizer split credential before masking")
	}
}

func TestExecuteInvalidKey(t *testing.T) {
	for _, key := range []string{"a\rb", "a\nb", "a\x00b", "a\x1fb", "a\x7fb", "a\n", "\rb"} {
		inv := Invocation{Spec: testSpec(ProtocolOllama, "http://127.0.0.1:1"), APIKey: NewSecret(key)}
		_, err := testExecutor().Execute(t.Context(), inv)
		if !IsExecuteErrorKind(err, ExecuteErrorInvalidInvocation) {
			t.Errorf("invalid header key got %v", err)
		}
	}
}

type fixedResolver []netip.Addr

func (addresses fixedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return addresses, nil
}

func TestExecutorRejectsResolvedTarget(t *testing.T) {
	for _, tc := range []struct {
		addresses fixedResolver
		want      error
	}{
		{fixedResolver{netip.MustParseAddr("10.0.0.1")}, outbound.ErrBlockedAddress},
		{fixedResolver{}, outbound.ErrInvalidTarget},
	} {
		e := NewExecutor(ExecutorConfig{})
		e.resolver = tc.addresses
		_, err := e.Execute(t.Context(), Invocation{Spec: testSpec(ProtocolOllama, "https://model.invalid")})
		executionFailure(t, err, ExecuteErrorOutboundBlocked)
		if !errors.Is(err, tc.want) {
			t.Fatalf("want %v, got %v", tc.want, err)
		}
	}
}
