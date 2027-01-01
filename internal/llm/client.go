package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Message struct {
	Role       Role       `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
}

type Usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	EstimatedUSD     float64 `json:"estimated_usd"`
}

type ChatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []ToolDef `json:"tools,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
}

type ChatResponse struct {
	Message Message `json:"message"`
	Usage   Usage   `json:"usage"`
}

type Provider interface {
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
}

type BudgetTracker struct {
	mu            sync.Mutex
	maxTokens     int
	maxUSD        float64
	usedTokens    int
	usedUSD       float64
	priceInPer1M  float64
	priceOutPer1M float64
}

func NewBudgetTracker(maxTokens int, maxUSD float64) *BudgetTracker {
	return &BudgetTracker{
		maxTokens:     maxTokens,
		maxUSD:        maxUSD,
		priceInPer1M:  3.0,
		priceOutPer1M: 15.0,
	}
}

func (b *BudgetTracker) Check() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.maxTokens > 0 && b.usedTokens >= b.maxTokens {
		return fmt.Errorf("llm token budget exceeded (%d/%d)", b.usedTokens, b.maxTokens)
	}
	if b.maxUSD > 0 && b.usedUSD >= b.maxUSD {
		return fmt.Errorf("llm cost budget exceeded ($%.4f/$%.4f)", b.usedUSD, b.maxUSD)
	}
	return nil
}

func (b *BudgetTracker) Record(u Usage) Usage {
	if b == nil {
		return u
	}
	cost := (float64(u.PromptTokens)/1e6)*b.priceInPer1M + (float64(u.CompletionTokens)/1e6)*b.priceOutPer1M
	u.EstimatedUSD = cost
	b.mu.Lock()
	b.usedTokens += u.PromptTokens + u.CompletionTokens
	b.usedUSD += cost
	b.mu.Unlock()
	return u
}

func (b *BudgetTracker) Totals() (tokens int, usd float64) {
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.usedTokens, b.usedUSD
}

type HTTPClient struct {
	provider   string
	baseURL    string
	apiKey     string
	model      string
	httpClient *http.Client
	maxRetries int
	baseDelay  time.Duration
	budget     *BudgetTracker
}

func NewHTTPClient(cfg config.LLMConfig, budget *BudgetTracker) *HTTPClient {
	prov := strings.ToLower(cfg.Provider)
	if prov == "" {
		prov = "openai"
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		if prov == "anthropic" {
			baseURL = "https://api.anthropic.com"
		} else {
			baseURL = "https://api.openai.com"
		}
	}
	apiKey := ""
	if cfg.APIKeyEnv != "" {
		apiKey = os.Getenv(cfg.APIKeyEnv)
	}
	return &HTTPClient{
		provider:   prov,
		baseURL:    baseURL,
		apiKey:     apiKey,
		model:      cfg.Model,
		httpClient: &http.Client{Timeout: 90 * time.Second},
		maxRetries: 4,
		baseDelay:  200 * time.Millisecond,
		budget:     budget,
	}
}

func (c *HTTPClient) Budget() *BudgetTracker { return c.budget }

func (c *HTTPClient) WithRetryConfig(maxRetries int, baseDelay time.Duration) *HTTPClient {
	c.maxRetries = maxRetries
	c.baseDelay = baseDelay
	return c
}

func (c *HTTPClient) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if err := c.budget.Check(); err != nil {
		return ChatResponse{}, err
	}
	if req.Model == "" {
		req.Model = c.model
	}

	var (
		endpoint string
		body     []byte
		headers  map[string]string
		err      error
	)
	if c.provider == "anthropic" {
		endpoint = c.baseURL + "/v1/messages"
		body, err = buildAnthropicBody(req)
		headers = map[string]string{
			"Content-Type":      "application/json",
			"x-api-key":         c.apiKey,
			"anthropic-version": "2023-06-01",
		}
	} else {
		if strings.HasSuffix(c.baseURL, "/v1") {
			endpoint = c.baseURL + "/chat/completions"
		} else {
			endpoint = c.baseURL + "/v1/chat/completions"
		}
		body, err = buildOpenAIBody(req)
		headers = map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + c.apiKey,
		}
	}
	if err != nil {
		return ChatResponse{}, err
	}

	var lastErr error
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return ChatResponse{}, err
		}
		for k, v := range headers {
			httpReq.Header.Set(k, v)
		}
		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			lastErr = err
		} else {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			_ = resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var parsed ChatResponse
				if c.provider == "anthropic" {
					parsed, err = parseAnthropicResp(raw)
				} else {
					parsed, err = parseOpenAIResp(raw)
				}
				if err != nil {
					return ChatResponse{}, err
				}
				parsed.Usage = c.budget.Record(parsed.Usage)
				return parsed, nil
			} else if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				lastErr = fmt.Errorf("llm HTTP %d: %s", resp.StatusCode, string(raw))
				if strings.EqualFold(resp.Header.Get("X-Should-Retry"), "false") {
					return ChatResponse{}, lastErr
				}
				delay := c.baseDelay << attempt
				if ra := resp.Header.Get("Retry-After"); ra != "" {
					if secs, convErr := strconv.Atoi(ra); convErr == nil && secs > 0 {
						if secs > 60 {
							return ChatResponse{}, lastErr
						}
						delay = time.Duration(secs) * time.Second
					}
				}
				select {
				case <-ctx.Done():
					return ChatResponse{}, ctx.Err()
				case <-time.After(delay):
					continue
				}
			} else {
				return ChatResponse{}, fmt.Errorf("llm HTTP %d: %s", resp.StatusCode, string(raw))
			}
		}

		if attempt < c.maxRetries {
			select {
			case <-ctx.Done():
				return ChatResponse{}, ctx.Err()
			case <-time.After(c.baseDelay << attempt):
			}
		}
	}
	return ChatResponse{}, fmt.Errorf("llm request failed after %d retries: %w", c.maxRetries, lastErr)
}

func buildOpenAIBody(req ChatRequest) ([]byte, error) {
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
	return json.Marshal(payload)
}

func parseOpenAIResp(raw []byte) (ChatResponse, error) {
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
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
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
		Usage:   Usage{PromptTokens: parsed.Usage.PromptTokens, CompletionTokens: parsed.Usage.CompletionTokens},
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

func buildAnthropicBody(req ChatRequest) ([]byte, error) {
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
	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": 4096,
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
	return json.Marshal(payload)
}

func parseAnthropicResp(raw []byte) (ChatResponse, error) {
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
