package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"time"

	"github.com/eimsound/lazy-observe/internal/outbound"
)

type ExecutorConfig struct {
	Outbound  outbound.Policy
	UserAgent string
}

type Executor struct {
	cfg      ExecutorConfig
	resolver outbound.Resolver
}

func NewExecutor(cfg ExecutorConfig) *Executor {
	cfg.Outbound = cfg.Outbound.Clone()
	return &Executor{cfg: cfg}
}

func (s InvocationSpec) payload() (string, map[string]any) {
	model := strings.TrimSpace(s.Model)
	fields := map[string]any{"model": model, "stream": false}
	maps.Copy(fields, s.ProviderFields)
	maxTokens := ResolveMaxOutputTokens(s.Protocol, s.MaxOutputTokens)

	if s.Protocol == ProtocolAnthropic {
		fields["messages"] = s.Messages
		if s.System != "" {
			fields["system"] = s.System
		}
		fields["max_tokens"] = maxTokens
		s.addSampling(fields)
		return "/v1/messages", fields
	}
	fields["messages"] = withSystem(ChatRequest{System: s.System, Messages: s.Messages})
	if s.Protocol == ProtocolOllama {
		options := map[string]any{}
		extra, _ := fields["options"].(map[string]any)
		maps.Copy(options, extra)
		s.addSampling(options)
		if maxTokens != nil {
			options["num_predict"] = maxTokens
		}
		if len(options) > 0 {
			fields["options"] = options
		}
		return "/api/chat", fields
	}
	tokenField := "max_tokens"
	if isOpenAIReasoningModel(model) {
		tokenField = "max_completion_tokens"
	} else {
		s.addSampling(fields)
	}
	if maxTokens != nil {
		fields[tokenField] = maxTokens
	}
	return "/v1/chat/completions", fields
}

func (s InvocationSpec) addSampling(fields map[string]any) {
	if s.Temperature != nil {
		fields["temperature"] = s.Temperature
	}
	if s.TopP != nil {
		fields["top_p"] = s.TopP
	}
}

func (inv Invocation) request(ctx context.Context, agent string) (*http.Request, error) {
	for _, c := range inv.APIKey.plaintext() {
		if (c < ' ' && c != '\t') || c == 0x7f {
			return nil, errors.New("invalid provider API key")
		}
	}
	s := inv.Spec
	path, fields := s.payload()
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, errors.New("cannot encode provider request")
	}
	endpoint := appendEndpoint(strings.TrimSpace(s.BaseURL), path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid provider endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if agent != "" {
		req.Header.Set("User-Agent", agent)
	}
	if s.Protocol == ProtocolAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
		if !inv.APIKey.Empty() {
			req.Header.Set("x-api-key", inv.APIKey.plaintext())
		}
	} else if !inv.APIKey.Empty() {
		req.Header.Set("Authorization", "Bearer "+inv.APIKey.plaintext())
	}
	return req, nil
}

// Execute sends a single non-streaming request. It neither retries nor
// interprets the application-level content. An earlier caller context deadline
// also reports ExecuteErrorTotalTimeout when it expires before TotalTimeout.
func (e *Executor) Execute(ctx context.Context, inv Invocation) (ExecuteResult, error) {
	mask := newMask(inv.APIKey)
	if err := inv.Spec.Validate(); err != nil {
		kind := ExecuteErrorInvalidInvocation
		if errors.Is(err, outbound.ErrBlockedAddress) {
			kind = ExecuteErrorOutboundBlocked
		}
		return ExecuteResult{}, &ExecuteError{Kind: kind, Message: mask(err.Error()), Err: err}
	}
	req, err := inv.request(ctx, e.cfg.UserAgent)
	if err != nil {
		return ExecuteResult{}, &ExecuteError{Kind: ExecuteErrorInvalidInvocation, Message: mask(err.Error()), Err: err}
	}
	data, status, id, failure := e.exchange(req, inv.Spec, mask)
	if failure != nil {
		return ExecuteResult{}, failure
	}
	result, err := decodeResult(inv.Spec.Protocol, data, mask)
	result.ProviderRequestID = firstID(id, result.ProviderRequestID)
	if err != nil {
		return ExecuteResult{}, &ExecuteError{
			Kind:              ExecuteErrorMalformedResponse,
			HTTPStatus:        status,
			ProviderRequestID: mask(result.ProviderRequestID),
			Message:           mask("malformed provider response"),
			Err:               err,
		}
	}
	result.HTTPStatus = status
	result.redact(mask)
	return result, nil
}

func firstID(ids ...string) string {
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			return id
		}
	}
	return ""
}

var errConnectTimeout = errors.New("provider connection timed out")

// exchange ends the HTTP budget before local decoding. A fresh transport
// prevents replays on reused connections and never consults environment proxies.
func (e *Executor) exchange(req *http.Request, s InvocationSpec, mask maskFunc) ([]byte, int, string, *ExecuteError) {
	total, stop := context.WithTimeout(req.Context(), s.TotalTimeout)
	defer stop()
	ctx, cancel := context.WithCancelCause(total)
	defer cancel(nil)

	// DNS, all candidate IPs and the TLS handshake share one budget. GotConn
	// disarms the shorter deadline before any request/response I/O.
	timer := time.AfterFunc(s.ConnectTimeout, func() { cancel(errConnectTimeout) })
	defer timer.Stop()
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		connected.Store(true)
		timer.Stop()
	}}
	dialer := outbound.NewDialer(e.cfg.Outbound)
	dialer.Resolver = e.resolver
	dialer.Dialer.Timeout = s.ConnectTimeout
	transport := &http.Transport{
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: s.ConnectTimeout,
		DialContext: func(_ context.Context, network, address string) (net.Conn, error) {
			// Transport detaches its dial context from request cancellation. This
			// dial belongs exclusively to this request, including DNS resolution.
			return dialer.DialContext(ctx, network, address)
		},
	}
	defer transport.CloseIdleConnections()
	client := http.Client{
		Transport:     &safeOutboundRoundTripper{policy: e.cfg.Outbound, base: transport},
		CheckRedirect: outbound.RejectRedirects,
	}
	resp, err := client.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	var status int
	var id string
	if resp != nil {
		defer resp.Body.Close()
		status = resp.StatusCode
		id = firstID(
			resp.Header.Get("X-Request-ID"),
			resp.Header.Get("Request-ID"),
			resp.Header.Get("Anthropic-Request-ID"),
		)
	}
	if err != nil {
		return nil, 0, "", transportFailure(ctx, err, connected.Load(), status, id, mask)
	}

	success := status >= 200 && status < 300
	limit := s.MaxResponseBytes
	if limit == 0 {
		limit = defaultMaxResponseBytes
	}
	readLimit := limit + 1
	if !success {
		readLimit = 1 << 20
	}
	// Drain to EOF only inside the budget. Oversized responses are closed
	// immediately instead of consuming unbounded data for connection reuse.
	data, err := io.ReadAll(io.LimitReader(resp.Body, readLimit))
	if success && int64(len(data)) > limit {
		return nil, 0, "", &ExecuteError{
			Kind:              ExecuteErrorResponseTooLarge,
			HTTPStatus:        status,
			ProviderRequestID: mask(id),
			Message:           mask("provider response exceeds size limit"),
		}
	}
	if err != nil {
		failure := transportFailure(ctx, err, connected.Load(), status, id, mask)
		if !success {
			failure.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), time.Now())
		}
		return nil, 0, "", failure
	}
	if !success {
		return nil, 0, "", httpFailure(resp, data, id, mask)
	}
	return data, status, id, nil
}
