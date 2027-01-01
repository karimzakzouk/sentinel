package llm_test

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

func TestDiscoverCapabilities_PricingContextAndToolRouting(t *testing.T) {
	ctx := context.Background()
	var calledModels []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{
					map[string]any{
						"id":                   "no-tools-model",
						"context_length":       32768,
						"supported_parameters": []string{"temperature", "max_tokens"},
						"pricing":              map[string]string{"prompt": "0.0000001", "completion": "0.0000002"},
					},
					map[string]any{
						"id":                   "cheap-tools-model",
						"context_length":       131072,
						"supported_parameters": []string{"temperature", "tools", "tool_choice"},
						"pricing":              map[string]string{"prompt": "0.0000005", "completion": "0.0000015"},
					},
				},
			})
		case "/api/v1/chat/completions":
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			calledModels = append(calledModels, req.Model)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "ok"}}},
				"usage":   map[string]any{"prompt_tokens": 1000000, "completion_tokens": 1000000},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	budget := llm.NewBudgetTracker(0, 100.0)
	client := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{
			{Name: "ep-notools", Protocol: "openai", BaseURL: srv.URL + "/api/v1/chat/completions", Model: "no-tools-model"},
			{Name: "ep-tools", Protocol: "openai", BaseURL: srv.URL + "/api/v1/chat/completions", Model: "cheap-tools-model"},
		},
	}, budget)

	caps := client.DiscoverCapabilities(ctx)
	if len(caps) != 2 {
		t.Fatalf("expected 2 discovered endpoint capabilities, got %+v", caps)
	}
	if caps["ep-tools"].ContextWindow != 131072 || caps["ep-tools"].SupportsTools == nil || !*caps["ep-tools"].SupportsTools {
		t.Fatalf("unexpected ep-tools caps: %+v", caps["ep-tools"])
	}
	if caps["ep-notools"].SupportsTools == nil || *caps["ep-notools"].SupportsTools {
		t.Fatalf("expected ep-notools SupportsTools=false, got %+v", caps["ep-notools"])
	}

	// Send a ChatRequest with Tools -> router must skip ep-notools and route directly to ep-tools,
	// and bill using discovered pricing ($0.50 + $1.50 = $2.00) instead of hardcoded $3+$15=$18!
	resp, err := client.Chat(ctx, llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "fix bug"}},
		Tools:    []llm.ToolDef{{Name: "read_file", Description: "read"}},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	if len(calledModels) != 1 || calledModels[0] != "cheap-tools-model" {
		t.Fatalf("expected router to skip non-tool model and call cheap-tools-model, called=%v", calledModels)
	}
	if math.Abs(resp.Usage.EstimatedUSD-2.0) > 0.001 {
		t.Fatalf("expected discovered cost $2.00 (not fixed $18.00), got $%.4f", resp.Usage.EstimatedUSD)
	}
}
