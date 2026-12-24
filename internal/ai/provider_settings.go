package ai

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ProviderFieldSpec describes a public, allowlisted setting. Dotted keys
// identify a nested request property, but stay flat in the settings API.
type ProviderFieldSpec struct {
	Key         string   `json:"key"`
	Kind        string   `json:"kind"`
	Options     []string `json:"options"`
	Default     any      `json:"default"`
	Description string   `json:"description"`
}

type providerDefinition struct {
	name     string
	protocol Protocol
	baseURL  string
	fields   []ProviderFieldSpec
}

var providers = []providerDefinition{
	{name: "openai", protocol: ProtocolOpenAICompatible, baseURL: "https://api.openai.com"},
	{
		name:     "deepseek",
		protocol: ProtocolOpenAICompatible,
		baseURL:  "https://api.deepseek.com",
		fields: []ProviderFieldSpec{
			{Key: "thinking.type", Kind: "enum", Options: []string{"enabled", "disabled"}, Default: "enabled",
				Description: "Enable or disable DeepSeek thinking for Issue AI."},
			{Key: "reasoning_effort", Kind: "enum", Options: []string{"low", "high", "max"}, Default: "high",
				Description: "Reasoning effort is saved even when thinking is disabled."},
		},
	},
	{name: "anthropic", protocol: ProtocolAnthropic, baseURL: "https://api.anthropic.com"},
	{name: "ollama", protocol: ProtocolOllama, baseURL: "http://127.0.0.1:11434"},
}

func lookupProvider(name string) (providerDefinition, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, p := range providers {
		if p.name == name {
			return p, true
		}
	}
	return providerDefinition{}, false
}

func SupportedProviders() []string {
	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.name
	}
	return names
}

func ProviderProtocol(provider string) (Protocol, bool) {
	p, ok := lookupProvider(provider)
	return p.protocol, ok
}

func DefaultProviderBaseURL(provider string) string {
	p, _ := lookupProvider(provider)
	return p.baseURL
}

func ProviderFieldSpecs(provider string) []ProviderFieldSpec {
	p, _ := lookupProvider(provider)
	specs := make([]ProviderFieldSpec, len(p.fields))
	for i, f := range p.fields {
		f.Options = slices.Clone(f.Options)
		specs[i] = f
	}
	return specs
}

func AllProviderFieldSpecs() map[string][]ProviderFieldSpec {
	all := make(map[string][]ProviderFieldSpec, len(providers))
	for _, p := range providers {
		all[p.name] = ProviderFieldSpecs(p.name)
	}
	return all
}

func DefaultProviderSettings(provider string) map[string]any {
	p, _ := lookupProvider(provider)
	settings := make(map[string]any, len(p.fields))
	for _, f := range p.fields {
		settings[f.Key] = f.Default
	}
	return settings
}

func ValidateAndNormalizeProviderSettings(provider string, raw map[string]any) (map[string]any, error) {
	p, ok := lookupProvider(provider)
	if !ok {
		return nil, errors.New("unsupported AI provider")
	}
	settings := DefaultProviderSettings(provider)
	for key := range raw {
		if _, declared := settings[key]; !declared {
			return nil, errors.New("unknown provider setting")
		}
	}
	for _, f := range p.fields {
		if value, set := raw[f.Key]; set {
			v, ok := value.(string)
			if !ok || !slices.Contains(f.Options, v) {
				return nil, fmt.Errorf("invalid provider setting %s", f.Key)
			}
			settings[f.Key] = v
		}
	}
	return settings, nil
}

func ResolveProviderRequestFields(provider string, settings map[string]any) (map[string]any, error) {
	normalized, err := ValidateAndNormalizeProviderSettings(provider, settings)
	if err != nil || len(normalized) == 0 {
		return nil, err
	}
	fields := make(map[string]any, len(normalized))
	for key, value := range normalized {
		if parent, child, nested := strings.Cut(key, "."); nested {
			obj, _ := fields[parent].(map[string]any)
			if obj == nil {
				obj = map[string]any{}
				fields[parent] = obj
			}
			obj[child] = value
		} else {
			fields[key] = value
		}
	}
	return fields, nil
}
