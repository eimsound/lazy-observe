package ai

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/eimsound/lazy-observe/internal/outbound"
)

// Protocol identifies the wire format independently of the provider name.
type Protocol string

const (
	ProtocolOpenAICompatible Protocol = "openai_compatible"
	ProtocolAnthropic        Protocol = "anthropic"
	ProtocolOllama           Protocol = "ollama"

	DefaultAnthropicMaxTokens = 16384
	defaultMaxResponseBytes   = 8 << 20
)

func (p Protocol) Valid() bool {
	return p == ProtocolOpenAICompatible || p == ProtocolAnthropic || p == ProtocolOllama
}

// ResolveMaxOutputTokens returns a detached value suitable for recording the request.
func ResolveMaxOutputTokens(p Protocol, configured *int) *int {
	if configured != nil {
		return new(*configured)
	}
	if p == ProtocolAnthropic {
		return new(DefaultAnthropicMaxTokens)
	}
	return nil
}

// Secret keeps the plaintext behind a pointer even when fmt traverses an
// unexported field and cannot call String or GoString. The zero value is empty.
type Secret struct{ value *secretValue }
type secretValue struct{ key string }

func NewSecret(key string) Secret {
	// Preserve invalid header bytes at the edges so Execute can reject them.
	key = strings.Trim(key, " \t")
	if key == "" {
		return Secret{}
	}
	return Secret{value: &secretValue{key: key}}
}

func (s Secret) Empty() bool { return s.value == nil }
func (s Secret) plaintext() string {
	if s.Empty() {
		return ""
	}
	return s.value.key
}
func (Secret) String() string                 { return outbound.RedactedValue }
func (s Secret) GoString() string             { return s.String() }
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }
func (s Secret) LogValue() slog.Value         { return slog.StringValue(s.String()) }

type Invocation struct {
	Spec   InvocationSpec
	APIKey Secret `json:"-"`
}

// InvocationSpec is the persistable part of a single provider call. The caller
// supplies the resolved endpoint and only public, provider-approved extra fields.
type InvocationSpec struct {
	Protocol         Protocol       `json:"protocol"`
	BaseURL          string         `json:"base_url"`
	Model            string         `json:"model"`
	System           string         `json:"system"`
	Messages         []Message      `json:"messages"`
	Temperature      *float64       `json:"temperature,omitempty"`
	TopP             *float64       `json:"top_p,omitempty"`
	MaxOutputTokens  *int           `json:"max_output_tokens,omitempty"`
	ConnectTimeout   time.Duration  `json:"connect_timeout"`
	TotalTimeout     time.Duration  `json:"total_timeout"`
	MaxResponseBytes int64          `json:"max_response_bytes"` // Zero selects 8 MiB.
	ProviderFields   map[string]any `json:"provider_fields,omitempty"`
}

// Validate does not mutate the spec. Execute trims outer whitespace on BaseURL
// and Model only. Prompt text is preserved. Both timeouts must be positive.
// Private endpoints are subject to the executor's own policy at execution.
func (s InvocationSpec) Validate() error {
	if !s.Protocol.Valid() {
		return errors.New("invalid provider protocol")
	}
	if strings.TrimSpace(s.Model) == "" {
		return errors.New("model is required")
	}
	u, err := outbound.ValidateURL(s.BaseURL, outbound.Policy{AllowPrivate: true})
	if err != nil {
		return err
	}
	if u.User != nil || strings.ContainsAny(s.BaseURL, "?#") {
		return errors.New("provider base URL cannot contain userinfo, query or fragment")
	}
	if s.ConnectTimeout <= 0 || s.TotalTimeout <= 0 {
		return errors.New("timeouts must be positive")
	}
	if s.MaxResponseBytes < 0 || s.MaxResponseBytes == math.MaxInt64 {
		return errors.New("invalid response size limit")
	}
	if s.MaxOutputTokens != nil && *s.MaxOutputTokens <= 0 {
		return errors.New("output token limit must be positive")
	}
	for _, v := range []*float64{s.Temperature, s.TopP} {
		if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0)) {
			return errors.New("sampling parameters must be finite")
		}
	}
	for key, value := range s.ProviderFields {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "model",
			"messages",
			"system",
			"stream",
			"max_tokens",
			"max_completion_tokens",
			"temperature",
			"top_p",
			"num_predict":
			return errors.New("reserved provider field")
		case "options":
			if s.Protocol != ProtocolOllama {
				continue
			}
			options, ok := value.(map[string]any)
			if key != "options" || !ok {
				return errors.New("options for Ollama must be a map[string]any")
			}
			for k := range options {
				switch strings.ToLower(strings.TrimSpace(k)) {
				case "temperature", "top_p", "num_predict":
					return errors.New("reserved Ollama option")
				}
			}
		}
	}
	if _, err := json.Marshal(s.ProviderFields); err != nil {
		return errors.New("provider fields must be JSON encodable")
	}
	return nil
}
