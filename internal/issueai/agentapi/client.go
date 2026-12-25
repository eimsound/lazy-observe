package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/eimsound/lazy-observe/internal/meta"
)

// MaxHTTPBodyBytes allows room for both provider output and reasoning plus JSON framing.
const MaxHTTPBodyBytes = 20 << 20

type ClientConfig struct {
	PlatformURL       string
	Token             WireSecret `json:"-"`
	AllowInsecureHTTP bool
}

type client struct {
	base  string
	token WireSecret
	http  *http.Client
}

// NewClient binds the agent port to a single trusted platform origin.
func NewClient(cfg ClientConfig) (Port, error) {
	raw := strings.TrimSpace(cfg.PlatformURL)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("invalid platform URL: expected HTTP(S) without credentials, query or fragment")
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme != "https" && !cfg.AllowInsecureHTTP && !strings.EqualFold(u.Hostname(), "localhost") &&
		!ip.IsLoopback() {
		return nil, errors.New("non-loopback platform URL requires HTTPS unless --allow-insecure-http is set")
	}
	token := cfg.Token.Plaintext()
	if !strings.HasPrefix(token, meta.AIAgentTokenPrefix) || len(token) <= len(meta.AIAgentTokenPrefix) ||
		strings.IndexFunc(token, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return nil, errors.New("expected a non-empty loa_ agent token")
	}
	return &client{
		base:  strings.TrimRight(u.String(), "/") + "/api/ai/agent-port/",
		token: cfg.Token,
		http: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func transient() *PortError {
	return &PortError{Code: PortErrorTransient, Message: "agent port unavailable", Retryable: true}
}

func post[Response any](ctx context.Context, c *client, op string, body any) (Response, error) {
	var out Response
	data, err := json.Marshal(body)
	if err != nil || len(data) > MaxHTTPBodyBytes {
		return out, &PortError{Code: PortErrorInvalidRequest, Message: "invalid agent request"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+op, bytes.NewReader(data))
	if err != nil {
		return out, &PortError{Code: PortErrorInvalidRequest, Message: "invalid agent request"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token.Plaintext())
	resp, err := c.http.Do(req)
	if err != nil {
		return out, transient()
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxHTTPBodyBytes+1))
	if err != nil || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests {
		return out, transient()
	}
	if resp.StatusCode != http.StatusOK {
		return out, c.responseError(resp.StatusCode, raw)
	}
	if len(raw) > MaxHTTPBodyBytes || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) ||
		json.Unmarshal(raw, &out) != nil {
		var zero Response
		return zero, transient()
	}
	return out, nil
}

func (c *client) responseError(status int, raw []byte) *PortError {
	// Authentication failures can originate upstream of the JSON port.
	switch status {
	case http.StatusUnauthorized:
		return &PortError{Code: PortErrorUnauthorized, Message: "agent authentication failed"}
	case http.StatusForbidden:
		return &PortError{Code: PortErrorForbidden, Message: "agent access denied"}
	}
	// Accept only the code corresponding to the HTTP status. Never propagate
	// arbitrary proxy responses or a reflected bearer token.
	var wire PortError
	if len(raw) <= MaxHTTPBodyBytes && json.Unmarshal(raw, &wire) == nil {
		wire.Message = strings.ReplaceAll(wire.Message, c.token.Plaintext(), "[REDACTED]")
		wire.ExpectedProtocolVersion = strings.ReplaceAll(
			wire.ExpectedProtocolVersion,
			c.token.Plaintext(),
			"[REDACTED]",
		)
		switch {
		case status == http.StatusConflict && wire.Code == PortErrorProtocolMismatch,
			status >= 500 && wire.Code == PortErrorTransient:
			wire.Retryable = true
			return &wire
		case status == http.StatusBadRequest && wire.Code == PortErrorInvalidRequest,
			status == http.StatusUnprocessableEntity && wire.Code == PortErrorRejected:
			wire.Retryable = false
			return &wire
		}
	}
	if status >= 500 {
		return transient()
	}
	if status == http.StatusBadRequest {
		return &PortError{Code: PortErrorInvalidRequest, Message: "invalid agent request"}
	}
	return &PortError{Code: PortErrorRejected, Message: "agent request rejected"}
}

func (c *client) Register(ctx context.Context, r RegisterRequest) (RegisterResponse, error) {
	return post[RegisterResponse](ctx, c, "register", r)
}

func (c *client) Claim(ctx context.Context, r ClaimRequest) (ClaimResponse, error) {
	return post[ClaimResponse](ctx, c, "claim", r)
}

func (c *client) StartAttempt(ctx context.Context, r StartAttemptRequest) (StartAttemptResponse, error) {
	return post[StartAttemptResponse](ctx, c, "start-attempt", r)
}

func (c *client) RenewLease(ctx context.Context, r RenewLeaseRequest) (RenewLeaseResponse, error) {
	return post[RenewLeaseResponse](ctx, c, "renew-lease", r)
}

func (c *client) CompleteAttempt(ctx context.Context, r CompleteAttemptRequest) (CompleteAttemptResponse, error) {
	return post[CompleteAttemptResponse](ctx, c, "complete-attempt", r)
}

func (c *client) Release(ctx context.Context, r ReleaseRequest) (ReleaseResponse, error) {
	return post[ReleaseResponse](ctx, c, "release", r)
}
