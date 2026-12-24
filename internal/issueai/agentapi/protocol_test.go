package agentapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestWireSecret(t *testing.T) {
	const key = "secret-must-not-log"
	secret := NewWireSecret(key)
	inv := AttemptInvocation{APIKey: secret}
	resp := StartAttemptResponse{Invocation: &inv}
	for _, v := range []any{secret, inv, &inv, resp, &resp, struct{ private WireSecret }{secret}} {
		var b bytes.Buffer
		fmt.Fprintf(&b, "%v %+v %#v", v, v, v)
		slog.New(slog.NewJSONHandler(&b, nil)).Info("test", "value", v)
		slog.New(slog.NewTextHandler(&b, nil)).Info("test", "value", v)
		if strings.Contains(b.String(), key) {
			t.Fatal("credential in logs")
		}
	}
	data, err := json.Marshal(resp)
	var got StartAttemptResponse
	if err != nil || json.Unmarshal(data, &got) != nil || got.Invocation.APIKey.Plaintext() != key ||
		got.Invocation.ToAIInvocation().APIKey.Empty() {
		t.Fatal("wire round trip")
	}
	if s, _ := secret.MarshalText(); string(s) != "[REDACTED]" || secret.LogValue().String() != "[REDACTED]" {
		t.Fatal("unmasked secret")
	}
	var req RegisterRequest
	if json.Unmarshal([]byte(`{"token_id":2,"TokenID":3}`), &req) != nil || req.TokenID != nil {
		t.Fatal("forged token")
	}
}

func TestAuthRejected(t *testing.T) {
	for _, code := range []PortErrorCode{PortErrorUnauthorized, PortErrorForbidden} {
		err := fmt.Errorf("wrapped: %w", &PortError{Code: code})
		if !IsAuthRejected(err) || IsRetryable(err) || IsExplicitReject(err) {
			t.Fatal(code)
		}
	}
	if IsAuthRejected(&PortError{Code: PortErrorProtocolMismatch}) {
		t.Fatal("mismatch treated as auth failure")
	}
}
