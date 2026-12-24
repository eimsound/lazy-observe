package ai

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

type ExecuteResult struct {
	Content           string          `json:"content"`
	Reasoning         string          `json:"reasoning"`
	ToolCalls         []ToolCall      `json:"tool_calls,omitempty"`
	FinishReason      FinishReason    `json:"finish_reason"`
	RawUsage          string          `json:"raw_usage"`
	Usage             NormalizedUsage `json:"usage"`
	ProviderRequestID string          `json:"provider_request_id"`
	Model             string          `json:"model"`
	HTTPStatus        int             `json:"http_status"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // Decoded string or verbatim JSON.
}

type FinishReason struct {
	Category string `json:"category"`
	Raw      string `json:"raw"`
}

// NormalizedUsage includes only dimensions explicitly reported by the provider.
type NormalizedUsage struct {
	InputTokens         *int64 `json:"input_tokens"`
	OutputTokens        *int64 `json:"output_tokens"`
	TotalTokens         *int64 `json:"total_tokens"`
	ReasoningTokens     *int64 `json:"reasoning_tokens"`
	CacheReadTokens     *int64 `json:"cache_read_tokens"`
	CacheCreationTokens *int64 `json:"cache_creation_tokens"`
}

func (r *ExecuteResult) redact(mask maskFunc) {
	r.Content = mask(r.Content)
	r.Reasoning = mask(r.Reasoning)
	r.FinishReason.Raw = mask(r.FinishReason.Raw)
	r.ProviderRequestID = mask(r.ProviderRequestID)
	r.Model = mask(r.Model)
	for i := range r.ToolCalls {
		call := &r.ToolCalls[i]
		call.ID = mask(call.ID)
		call.Type = mask(call.Type)
		call.Name = mask(call.Name)
		call.Arguments = mask(call.Arguments)
	}
}

func rawText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var text string
		_ = json.Unmarshal(raw, &text)
		return text
	}
	return string(raw)
}

// Optional metadata may vary across compatible providers.
func stringField(raw json.RawMessage) string {
	var value string
	if len(raw) > 0 && raw[0] == '"' {
		_ = json.Unmarshal(raw, &value)
	}
	return value
}

type providerMessage struct {
	Content          string          `json:"content"`
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	Reasoning        json.RawMessage `json:"reasoning"`
	Thinking         json.RawMessage `json:"thinking"`
	ToolCalls        []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func (r *ExecuteResult) message(m *providerMessage) {
	r.Content = m.Content
	for _, call := range m.ToolCalls {
		r.ToolCalls = append(
			r.ToolCalls,
			ToolCall{
				ID:        call.ID,
				Type:      call.Type,
				Name:      call.Function.Name,
				Arguments: rawText(call.Function.Arguments),
			},
		)
	}
}

func decodeResult(p Protocol, data []byte, mask maskFunc) (ExecuteResult, error) {
	var r ExecuteResult
	var err error
	switch p {
	case ProtocolOpenAICompatible:
		err = r.openAI(data, mask)
	case ProtocolAnthropic:
		err = r.anthropic(data, mask)
	case ProtocolOllama:
		err = r.ollama(data, mask)
	}
	switch r.FinishReason.Raw {
	case "stop", "end_turn", "stop_sequence":
		r.FinishReason.Category = "stop"
	case "length", "max_tokens", "model_context_window_exceeded":
		r.FinishReason.Category = "length"
	case "content_filter", "refusal":
		r.FinishReason.Category = "content_filter"
	case "tool_calls", "function_call", "tool_use":
		r.FinishReason.Category = "tool_calls"
	default:
		r.FinishReason.Category = "unknown"
	}
	return r, err
}

func (r *ExecuteResult) openAI(data []byte, mask maskFunc) error {
	var response struct {
		ID      json.RawMessage `json:"id"`
		Model   json.RawMessage `json:"model"`
		Choices []struct {
			Message      *providerMessage `json:"message"`
			FinishReason string           `json:"finish_reason"`
		} `json:"choices"`
		Usage json.RawMessage `json:"usage"`
	}
	err := json.Unmarshal(data, &response)
	r.ProviderRequestID, r.Model = stringField(response.ID), stringField(response.Model)
	if err != nil {
		return err
	}
	if len(response.Choices) == 0 || response.Choices[0].Message == nil {
		return errors.New("missing OpenAI choice message")
	}
	choice := response.Choices[0]
	r.message(choice.Message)
	r.Reasoning = stringField(choice.Message.ReasoningContent)
	if r.Reasoning == "" {
		r.Reasoning = stringField(choice.Message.Reasoning)
	}
	r.FinishReason.Raw = choice.FinishReason
	r.readUsage(response.Usage, mask)
	return nil
}

func (r *ExecuteResult) anthropic(data []byte, mask maskFunc) error {
	var response struct {
		ID         json.RawMessage `json:"id"`
		Model      json.RawMessage `json:"model"`
		StopReason string          `json:"stop_reason"`
		Content    []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking json.RawMessage `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
		Usage json.RawMessage `json:"usage"`
	}
	err := json.Unmarshal(data, &response)
	r.ProviderRequestID, r.Model = stringField(response.ID), stringField(response.Model)
	if err != nil {
		return err
	}
	if response.Content == nil {
		return errors.New("missing Anthropic content")
	}
	var content, reasoning strings.Builder
	for _, block := range response.Content {
		switch block.Type {
		case "text":
			content.WriteString(block.Text)
		case "thinking":
			reasoning.WriteString(stringField(block.Thinking))
		case "tool_use":
			r.ToolCalls = append(
				r.ToolCalls,
				ToolCall{ID: block.ID, Type: block.Type, Name: block.Name, Arguments: rawText(block.Input)},
			)
		}
	}
	r.Content, r.Reasoning = content.String(), reasoning.String()
	r.FinishReason.Raw = response.StopReason
	r.readUsage(response.Usage, mask)
	return nil
}

func (r *ExecuteResult) ollama(data []byte, mask maskFunc) error {
	type counts struct {
		Prompt json.RawMessage `json:"prompt_eval_count,omitempty"`
		Eval   json.RawMessage `json:"eval_count,omitempty"`
	}
	var response struct {
		counts
		ID         json.RawMessage  `json:"id"`
		Model      json.RawMessage  `json:"model"`
		Message    *providerMessage `json:"message"`
		DoneReason string           `json:"done_reason"`
	}
	err := json.Unmarshal(data, &response)
	r.ProviderRequestID, r.Model = stringField(response.ID), stringField(response.Model)
	if err != nil {
		return err
	}
	if response.Message == nil {
		return errors.New("missing Ollama message")
	}
	r.message(response.Message)
	r.Reasoning = stringField(response.Message.Thinking)
	r.FinishReason.Raw = response.DoneReason
	if response.Prompt != nil || response.Eval != nil {
		raw, _ := json.Marshal(response.counts)
		r.RawUsage = mask(string(raw))
		r.Usage.InputTokens = tokenCount(response.Prompt)
		r.Usage.OutputTokens = tokenCount(response.Eval)
	}
	return nil
}

func usageFields(raw json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if len(raw) > 0 && raw[0] == '{' {
		_ = json.Unmarshal(raw, &fields)
	}
	return fields
}

func (r *ExecuteResult) readUsage(raw json.RawMessage, mask maskFunc) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	r.RawUsage = mask(string(raw))
	u := usageFields(raw)
	prompt := usageFields(u["prompt_tokens_details"])
	completion := usageFields(u["completion_tokens_details"])
	r.Usage = NormalizedUsage{
		InputTokens:     firstCount(u["prompt_tokens"], u["input_tokens"]),
		OutputTokens:    firstCount(u["completion_tokens"], u["output_tokens"]),
		TotalTokens:     tokenCount(u["total_tokens"]),
		ReasoningTokens: firstCount(completion["reasoning_tokens"], u["reasoning_tokens"]),
		CacheReadTokens: firstCount(
			prompt["cached_tokens"],
			u["prompt_cache_hit_tokens"],
			u["cache_read_input_tokens"],
			u["cache_read_tokens"],
		),
		CacheCreationTokens: firstCount(u["cache_creation_input_tokens"], u["cache_creation_tokens"]),
	}
}

func firstCount(values ...json.RawMessage) *int64 {
	for _, raw := range values {
		if n := tokenCount(raw); n != nil {
			return n
		}
	}
	return nil
}

// tokenCount receives a complete JSON value. Shift the decimal point exactly,
// without rounding through float64 or allocating in proportion to an exponent.
func tokenCount(raw json.RawMessage) *int64 {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return nil
	}
	number, negative := strings.CutPrefix(string(raw), "-")
	mantissa, exponent := number, ""
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		mantissa, exponent = number[:i], number[i+1:]
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return new(int64)
	}
	if negative {
		return nil
	}
	var shift int64
	if exponent != "" {
		var err error
		shift, err = strconv.ParseInt(exponent, 10, 32)
		if err != nil {
			return nil
		}
	}
	width := int64(len(digits)-len(fraction)) + shift
	digits = strings.TrimRight(digits, "0")
	if width < int64(len(digits)) || width > 19 {
		return nil
	}
	value, err := strconv.ParseInt(digits+strings.Repeat("0", int(width)-len(digits)), 10, 64)
	if err != nil {
		return nil
	}
	return &value
}
