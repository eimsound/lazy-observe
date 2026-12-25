package agentapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAgentPortClientURL(t *testing.T) {
	for _, tc := range []struct {
		raw          string
		allow, valid bool
	}{
		{"http://example.com", false, false}, {"http://example.com", true, true}, {"https://example.com/base/", false, true},
		{"http://LOCALHOST", false, true}, {"http://127.1.2.3", false, true}, {"http://[::1]:9000", false, true},
		{"http://localhost.invalid", false, false}, {"https://user:pass@x", true, false}, {"https://x/?secret", true, false},
		{"https://x#", true, false}, {"ftp://localhost", true, false}, {"https:///x", true, false}, {"", false, false},
	} {
		_, err := NewClient(
			ClientConfig{PlatformURL: tc.raw, AllowInsecureHTTP: tc.allow, Token: NewWireSecret("loa_test")},
		)
		if (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestAgentPortClientErrors(t *testing.T) {
	const secret = "loa_secret"
	var redirected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base/api/ai/agent-port/claim" {
			redirected.Store(true)
			return
		}
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("missing bearer or wrong method")
		}
		var req ClaimRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		w.Header().Set("Location", "/leak")
		if req.Limit == 402 {
			w.Header().Set("Content-Length", "100") // Truncated error body.
		}
		w.WriteHeader(req.Limit)
		if req.Limit == 409 {
			fmt.Fprint(w, `{"code":"protocol_mismatch","expected_protocol_version":"next","retryable":true}`)
			return
		}
		fmt.Fprint(w, secret)
	}))
	defer server.Close()
	client, err := NewClient(ClientConfig{PlatformURL: server.URL + "/base/", Token: NewWireSecret(secret)})
	if err != nil {
		t.Fatal(err)
	}
	for status, code := range map[int]PortErrorCode{
		200: PortErrorTransient, 307: PortErrorRejected, 400: PortErrorInvalidRequest,
		401: PortErrorUnauthorized, 402: PortErrorTransient, 403: PortErrorForbidden,
		408: PortErrorTransient, 409: PortErrorProtocolMismatch, 422: PortErrorRejected,
		429: PortErrorTransient, 502: PortErrorTransient,
	} {
		_, err := client.Claim(t.Context(), ClaimRequest{Limit: status})
		e, ok := errors.AsType[*PortError](err)
		if !ok || e.Code != code || e.Retryable != (status == 409 || code == PortErrorTransient) ||
			status == 409 && e.ExpectedProtocolVersion != "next" ||
			strings.Contains(err.Error(), secret) {
			t.Error(status, err)
		}
	}
	if redirected.Load() {
		t.Fatal("followed redirect")
	}
	server.Close()
	_, err = client.Claim(t.Context(), ClaimRequest{})
	if !IsRetryable(err) || strings.Contains(err.Error(), server.URL) ||
		strings.Contains(fmt.Sprintf("%#v", client), secret) {
		t.Fatal("unsafe transport failure")
	}
}
