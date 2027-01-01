package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
)

// ModelCapabilities holds runtime-discovered metadata for an LLM endpoint's model.
type ModelCapabilities struct {
	ModelID           string  `json:"model_id"`
	ContextWindow     int     `json:"context_window,omitempty"`
	SupportsTools     *bool   `json:"supports_tools,omitempty"`
	PromptPricePer1M  float64 `json:"prompt_price_per_1m,omitempty"`
	ComplPricePer1M   float64 `json:"completion_price_per_1m,omitempty"`
	PricingDiscovered bool    `json:"pricing_discovered"`
}

// ModelsURLForEndpoint derives the provider's model listing endpoint from a chat/messages BaseURL.
func ModelsURLForEndpoint(baseURL, protocol string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return ""
	}
	for _, suffix := range []string{"/chat/completions", "/completions", "/messages"} {
		if strings.HasSuffix(u, suffix) {
			return strings.TrimSuffix(u, suffix) + "/models"
		}
	}
	if strings.HasSuffix(u, "/v1") {
		return u + "/models"
	}
	_ = protocol
	return ""
}

// DiscoverEndpointCapabilities queries the provider's /models API to discover
// context window size, tool-calling support, and live per-token pricing for ep.Model.
func DiscoverEndpointCapabilities(ctx context.Context, ep config.LLMEndpointConfig, apiKey string, client *http.Client) (ModelCapabilities, bool) {
	modelsURL := ModelsURLForEndpoint(ep.BaseURL, ep.Protocol)
	if modelsURL == "" || ep.Model == "" {
		return ModelCapabilities{}, false
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	dCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(dCtx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return ModelCapabilities{}, false
	}
	if apiKey != "" {
		if strings.EqualFold(ep.Protocol, "anthropic") {
			req.Header.Set("x-api-key", apiKey)
			req.Header.Set("anthropic-version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return ModelCapabilities{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ModelCapabilities{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return ModelCapabilities{}, false
	}

	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return ModelCapabilities{}, false
	}

	var matched map[string]any
	for _, m := range list.Data {
		id, _ := m["id"].(string)
		if id == ep.Model {
			matched = m
			break
		}
	}
	if matched == nil {
		// Secondary match: some providers strip org prefix or tag suffix.
		for _, m := range list.Data {
			id, _ := m["id"].(string)
			if strings.EqualFold(id, ep.Model) {
				matched = m
				break
			}
		}
	}
	if matched == nil {
		return ModelCapabilities{}, false
	}

	caps := ModelCapabilities{ModelID: ep.Model}

	// 1. Context window discovery.
	for _, k := range []string{"context_length", "context_window", "max_model_len", "max_context_length"} {
		if v := intFromAny(matched[k]); v > 0 {
			caps.ContextWindow = v
			break
		}
	}

	// 2. Tool-calling capability discovery.
	if params, ok := matched["supported_parameters"].([]any); ok && len(params) > 0 {
		supports := false
		for _, p := range params {
			if s, ok := p.(string); ok && (s == "tools" || s == "tool_choice" || s == "functions") {
				supports = true
				break
			}
		}
		caps.SupportsTools = &supports
	} else if b, ok := matched["supports_function_calling"].(bool); ok {
		caps.SupportsTools = &b
	} else if capObj, ok := matched["capabilities"].(map[string]any); ok {
		if b, ok := capObj["tool_calling"].(bool); ok {
			caps.SupportsTools = &b
		} else if b, ok := capObj["function_calling"].(bool); ok {
			caps.SupportsTools = &b
		}
	}

	// 3. Pricing discovery (OpenRouter pricing.prompt/completion per-token USD, LiteLLM input_cost_per_token, or direct per-1M).
	if pricing, ok := matched["pricing"].(map[string]any); ok {
		inTok, okIn := floatFromAny(pricing["prompt"])
		outTok, okOut := floatFromAny(pricing["completion"])
		if okIn && okOut && inTok >= 0 && outTok >= 0 {
			caps.PromptPricePer1M = inTok * 1e6
			caps.ComplPricePer1M = outTok * 1e6
			caps.PricingDiscovered = true
		}
	} else {
		inTok, okIn := floatFromAny(matched["input_cost_per_token"])
		outTok, okOut := floatFromAny(matched["output_cost_per_token"])
		if okIn && okOut && inTok >= 0 && outTok >= 0 {
			caps.PromptPricePer1M = inTok * 1e6
			caps.ComplPricePer1M = outTok * 1e6
			caps.PricingDiscovered = true
		}
	}

	return caps, true
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		i, _ := strconv.Atoi(strings.TrimSpace(n))
		return i
	default:
		return 0
	}
}

func floatFromAny(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}
