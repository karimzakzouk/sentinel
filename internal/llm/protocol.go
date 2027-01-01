package llm

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// ProtocolAdapter translates between Sentinel's normalized ChatRequest/ChatResponse and a wire protocol
// (e.g. OpenAI Chat Completions, Anthropic Messages, or future plugins like AWS Bedrock / Gemini native).
type ProtocolAdapter interface {
	Name() string
	BuildRequest(req ChatRequest, apiKey string) (body []byte, headers map[string]string, err error)
	ParseResponse(raw []byte) (ChatResponse, error)
}

var (
	protocolMu sync.RWMutex
	protocols  = map[string]ProtocolAdapter{}
)

// RegisterProtocol registers a named ProtocolAdapter (safe for plugins to call at init or startup).
func RegisterProtocol(adapter ProtocolAdapter) {
	if adapter == nil || adapter.Name() == "" {
		return
	}
	protocolMu.Lock()
	protocols[strings.ToLower(adapter.Name())] = adapter
	protocolMu.Unlock()
}

// GetProtocol looks up a registered ProtocolAdapter by name.
func GetProtocol(name string) (ProtocolAdapter, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || key == "openai-compatible" {
		key = "openai"
	}
	protocolMu.RLock()
	a, ok := protocols[key]
	protocolMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown LLM protocol adapter %q", name)
	}
	return a, nil
}

func init() {
	RegisterProtocol(OpenAIProtocolAdapter{})
	RegisterProtocol(AnthropicProtocolAdapter{})
}

// OpenAIProtocolAdapter speaks the OpenAI Chat Completions wire protocol (used by OpenAI, Groq, OpenRouter, vLLM, etc.).
type OpenAIProtocolAdapter struct{}

func (OpenAIProtocolAdapter) Name() string { return "openai" }

func (OpenAIProtocolAdapter) BuildRequest(req ChatRequest, apiKey string) ([]byte, map[string]string, error) {
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		item := map[string]any{"role": string(m.Role), "content": m.Content}
		if m.ToolCallID != "" {
			item["tool_call_id"] = m.ToolCallID
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]any, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				tcs = append(tcs, map[string]any{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]any{
						"name":      tc.Name,
						"arguments": tc.Arguments,
					},
				})
			}
			item["tool_calls"] = tcs
		}
		msgs = append(msgs, item)
	}
	payload := map[string]any{"model": req.Model, "messages": msgs}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"parameters":  t.Parameters,
				},
			})
		}
		payload["tools"] = tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + apiKey,
	}
	return body, headers, nil
}

func (OpenAIProtocolAdapter) ParseResponse(raw []byte) (ChatResponse, error) {
	var parsed struct {
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, err
	}
	if len(parsed.Choices) == 0 {
		return ChatResponse{}, fmt.Errorf("empty choices in OpenAI response")
	}
	m := parsed.Choices[0].Message
	out := ChatResponse{
		Message: Message{Role: RoleAssistant, Content: m.Content},
		Usage: Usage{
			PromptTokens:       parsed.Usage.PromptTokens,
			CompletionTokens:   parsed.Usage.CompletionTokens,
			CachedPromptTokens: min(parsed.Usage.PromptTokensDetails.CachedTokens, parsed.Usage.PromptTokens),
		},
	}
	for _, tc := range m.ToolCalls {
		out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}
	return out, nil
}

// AnthropicProtocolAdapter speaks the Anthropic Messages wire protocol.
type AnthropicProtocolAdapter struct{}

func (AnthropicProtocolAdapter) Name() string { return "anthropic" }

func (AnthropicProtocolAdapter) BuildRequest(req ChatRequest, apiKey string) ([]byte, map[string]string, error) {
	var system string
	var msgs []map[string]any
	for _, m := range req.Messages {
		if m.Role == RoleSystem {
			system = m.Content
			continue
		}
		if m.Role == RoleTool {
			msgs = append(msgs, map[string]any{
				"role": "user",
				"content": []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     m.Content,
				}},
			})
			continue
		}
		msgs = append(msgs, map[string]any{"role": string(m.Role), "content": m.Content})
	}
	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = 4096
	}
	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTok,
		"messages":   msgs,
	}
	if system != "" {
		payload["system"] = system
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": t.Parameters,
			})
		}
		payload["tools"] = tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	headers := map[string]string{
		"Content-Type":      "application/json",
		"x-api-key":         apiKey,
		"anthropic-version": "2023-06-01",
	}
	return body, headers, nil
}

func (AnthropicProtocolAdapter) ParseResponse(raw []byte) (ChatResponse, error) {
	var parsed struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ChatResponse{}, err
	}
	out := ChatResponse{
		Message: Message{Role: RoleAssistant},
		Usage:   Usage{PromptTokens: parsed.Usage.InputTokens, CompletionTokens: parsed.Usage.OutputTokens},
	}
	var texts []string
	for _, blk := range parsed.Content {
		switch blk.Type {
		case "text":
			texts = append(texts, blk.Text)
		case "tool_use":
			out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
				ID:        blk.ID,
				Name:      blk.Name,
				Arguments: string(blk.Input),
			})
		}
	}
	out.Message.Content = strings.Join(texts, "\n")
	return out, nil
}
