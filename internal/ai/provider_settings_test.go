package ai

import (
	"reflect"
	"slices"
	"testing"
)

func TestProviderRegistry(t *testing.T) {
	names := SupportedProviders()
	if !slices.Equal(names, []string{"openai", "deepseek", "anthropic", "ollama"}) {
		t.Fatal(names)
	}
	names[0] = "mutated"
	all := AllProviderFieldSpecs()
	if len(all) != 4 {
		t.Fatal(all)
	}
	for _, tc := range []struct {
		name     string
		protocol Protocol
		url      string
	}{
		{"openai", ProtocolOpenAICompatible, "https://api.openai.com"},
		{"deepseek", ProtocolOpenAICompatible, "https://api.deepseek.com"},
		{"anthropic", ProtocolAnthropic, "https://api.anthropic.com"},
		{"ollama", ProtocolOllama, "http://127.0.0.1:11434"},
	} {
		p, ok := ProviderProtocol(tc.name)
		if !ok || p != tc.protocol || DefaultProviderBaseURL(tc.name) != tc.url {
			t.Errorf("provider %s: %s %v", tc.name, p, ok)
		}
		if tc.name == "deepseek" {
			continue
		}
		if all[tc.name] == nil || len(all[tc.name]) != 0 {
			t.Errorf("%s: %#v", tc.name, all)
		}
		settings, err := ValidateAndNormalizeProviderSettings(tc.name, nil)
		if err != nil || settings == nil || len(settings) != 0 {
			t.Fatal(settings, err)
		}
		if fields, err := ResolveProviderRequestFields(tc.name, nil); fields != nil || err != nil {
			t.Fatal(fields, err)
		}
		if _, err := ResolveProviderRequestFields(tc.name, map[string]any{"thinking.type": "enabled"}); err == nil {
			t.Fatal(tc.name)
		}
	}
	if _, ok := ProviderProtocol("unknown"); ok || DefaultProviderBaseURL("unknown") != "" {
		t.Fatal("unknown provider accepted")
	}
	if _, err := ValidateAndNormalizeProviderSettings("unknown", nil); err == nil {
		t.Fatal("unknown provider accepted")
	}
	specs := all["deepseek"]
	if len(specs) != 2 || specs[0].Key != "thinking.type" || specs[1].Key != "reasoning_effort" ||
		!slices.Equal(
			specs[0].Options,
			[]string{"enabled", "disabled"},
		) || !slices.Equal(specs[1].Options, []string{"low", "high", "max"}) {
		t.Fatal(specs)
	}
	for _, s := range specs {
		if s.Kind != "enum" || s.Description == "" || s.Default != DefaultProviderSettings("deepseek")[s.Key] {
			t.Fatal(s)
		}
	}
	specs[0].Options[0] = "changed"
	specs[1].Key = "changed"
	fresh := ProviderFieldSpecs(" DeepSeek ")
	if fresh[0].Options[0] != "enabled" || fresh[1].Key != "reasoning_effort" {
		t.Fatal(fresh)
	}
}

func TestProviderSettingsDeepSeek(t *testing.T) {
	defaults := DefaultProviderSettings("deepseek")
	defaults["thinking.type"] = "disabled"
	if got := DefaultProviderSettings(
		"deepseek",
	); !reflect.DeepEqual(
		got,
		map[string]any{"thinking.type": "enabled", "reasoning_effort": "high"},
	) {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		raw              map[string]any
		thinking, effort string
	}{
		{nil, "enabled", "high"},
		{map[string]any{"thinking.type": "disabled"}, "disabled", "high"},
		{map[string]any{"thinking.type": "disabled", "reasoning_effort": "max"}, "disabled", "max"},
		{map[string]any{"reasoning_effort": "low"}, "enabled", "low"},
	} {
		got, err := ValidateAndNormalizeProviderSettings(" DEEPSEEK ", tc.raw)
		if err != nil ||
			!reflect.DeepEqual(got, map[string]any{"thinking.type": tc.thinking, "reasoning_effort": tc.effort}) {
			t.Fatal(got, err)
		}
		got["thinking.type"] = "changed"
		fields, err := ResolveProviderRequestFields("deepseek", tc.raw)
		if err != nil ||
			!reflect.DeepEqual(
				fields,
				map[string]any{"thinking": map[string]any{"type": tc.thinking}, "reasoning_effort": tc.effort},
			) {
			t.Fatal(fields, err)
		}
	}
	for _, raw := range []map[string]any{
		{"stream": true}, {"thinking": map[string]any{"type": "enabled"}}, {"thinking.type": true}, {"thinking.type": "on"},
		{"reasoning_effort": nil}, {"reasoning_effort": 1}, {"thinking.type": "disabled", "reasoning_effort": "medium"},
	} {
		if _, err := ResolveProviderRequestFields("deepseek", raw); err == nil {
			t.Errorf("accepted %v", raw)
		}
	}
}
