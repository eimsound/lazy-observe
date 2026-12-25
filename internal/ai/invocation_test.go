package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSecret(t *testing.T) {
	const key = "private-value"
	secret := NewSecret(key)
	if secret.Empty() || !(Secret{}).Empty() || !NewSecret(" ").Empty() {
		t.Fatal("incorrect emptiness")
	}
	nested := struct {
		Key    Secret
		hidden Secret
	}{secret, secret}
	var log bytes.Buffer
	slog.New(slog.NewTextHandler(&log, nil)).Info("test", "key", secret, "nested", nested)
	data, err := json.Marshal(nested)
	if err != nil {
		t.Fatal(err)
	}
	txt, err := secret.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	values := []string{log.String(), string(data), string(txt), secret.String(), secret.GoString()}
	for _, v := range []any{secret, nested} {
		values = append(values, fmt.Sprintf("%v %+v %#v", v, v, v))
	}
	for _, v := range values {
		if strings.Contains(v, key) || !strings.Contains(v, "[REDACTED]") {
			t.Errorf("unsafe format: %q", v)
		}
	}
}

func testSpec(p Protocol, base string) InvocationSpec {
	return InvocationSpec{
		Protocol:       p,
		BaseURL:        base,
		Model:          "test",
		ConnectTimeout: time.Second,
		TotalTimeout:   3 * time.Second,
		System:         "instructions",
		Messages:       []Message{{Role: "user", Content: "question"}},
	}
}

func TestInvocationSpec(t *testing.T) {
	for _, p := range []Protocol{ProtocolOpenAICompatible, ProtocolAnthropic, ProtocolOllama} {
		spec := testSpec(p, " http://localhost:11434/ ")
		if err := spec.Validate(); err != nil || !p.Valid() {
			t.Fatalf("%s: %v", p, err)
		}
		maxTokens := 1234
		got := ResolveMaxOutputTokens(p, &maxTokens)
		if got == nil || got == &maxTokens || *got != 1234 {
			t.Fatal("configured token limit not copied")
		}
		fallback := ResolveMaxOutputTokens(p, nil)
		if p == ProtocolAnthropic {
			if fallback == nil || *fallback != 16384 {
				t.Fatal("missing Anthropic default")
			}
		} else if fallback != nil {
			t.Fatal("unexpected max token default")
		}
		fields := []string{
			"model",
			"messages",
			"stream",
			"Stream",
			"max_tokens",
			"max_completion_tokens",
			"temperature",
			"top_p",
		}
		if p == ProtocolAnthropic {
			fields = append(fields, "system")
		}
		for _, field := range fields {
			spec.ProviderFields = map[string]any{field: nil}
			if spec.Validate() == nil {
				t.Errorf("%s allowed %s", p, field)
			}
		}
	}
	for name, change := range map[string]func(*InvocationSpec){
		"protocol": func(s *InvocationSpec) { s.Protocol = "other" },
		"model":    func(s *InvocationSpec) { s.Model = " " },
		"base":     func(s *InvocationSpec) { s.BaseURL = "" },
		"port":     func(s *InvocationSpec) { s.BaseURL = "http://host:010" },
		"userinfo": func(s *InvocationSpec) { s.BaseURL = "http://user:password@host" },
		"query":    func(s *InvocationSpec) { s.BaseURL = "http://host?token=key" },
		"fragment": func(s *InvocationSpec) { s.BaseURL = "https://host/path#fragment" },
		"scheme":   func(s *InvocationSpec) { s.BaseURL = "file:///tmp" },
		"connect":  func(s *InvocationSpec) { s.ConnectTimeout = 0 },
		"total":    func(s *InvocationSpec) { s.TotalTimeout = -1 },
		"limit":    func(s *InvocationSpec) { s.MaxResponseBytes = -1 },
		"tokens":   func(s *InvocationSpec) { s.MaxOutputTokens = new(int) },
		"temp":     func(s *InvocationSpec) { s.Temperature = new(math.NaN()) },
		"p":        func(s *InvocationSpec) { s.TopP = new(math.Inf(1)) },
		"options": func(s *InvocationSpec) {
			s.ProviderFields = map[string]any{"options": map[string]any{"num_predict": 1}}
		},
		"non-map options": func(s *InvocationSpec) { s.ProviderFields = map[string]any{"options": true} },
		"temperature option": func(s *InvocationSpec) {
			s.ProviderFields = map[string]any{"options": map[string]any{"temperature": 0}}
		},
		"top_p option": func(s *InvocationSpec) { s.ProviderFields = map[string]any{"options": map[string]any{"top_p": 1}} },
		"json":         func(s *InvocationSpec) { s.ProviderFields = map[string]any{"x": math.NaN()} },
	} {
		s := testSpec(ProtocolOllama, "http://localhost")
		change(&s)
		if s.Validate() == nil {
			t.Errorf("accepted invalid %s", name)
		}
	}
}
