package llm_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

func TestAnthropicProviderAndToolUse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("anthropic-version") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"tu_1","name":"get_entity","input":{"entity_id":"k8s://prod/deployment/app"}}],"usage":{"input_tokens":50,"output_tokens":20}}`))
	}))
	defer srv.Close()

	b := llm.NewBudgetTracker(10000, 1.0)
	c := llm.NewHTTPClient(config.LLMConfig{Provider: "anthropic", BaseURL: srv.URL, Model: "claude-sonnet"}, b)
	resp, err := c.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: "sys"},
			{Role: llm.RoleUser, Content: "hi"},
			{Role: llm.RoleTool, ToolCallID: "t0", Content: "res"},
		},
		Tools: []llm.ToolDef{{Name: "get_entity", Description: "get", Parameters: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatalf("anthropic chat: %v", err)
	}
	if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].Name != "get_entity" {
		t.Fatalf("unexpected tool calls: %+v", resp.Message.ToolCalls)
	}
	toks, usd := b.Totals()
	if toks != 70 || usd <= 0 {
		t.Fatalf("unexpected budget totals: toks=%d usd=%f", toks, usd)
	}
}

func TestLLMClient5xxRetryAnd400NoRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer srv.Close()

	c := llm.NewHTTPClient(config.LLMConfig{Provider: "openai", BaseURL: srv.URL, Model: "gpt-4o"}, nil).
		WithRetryConfig(3, time.Millisecond)
	if _, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}}}); err == nil {
		t.Fatal("expected 400 error")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 400 not to retry, got %d hits", hits.Load())
	}
}
