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

func TestLLMRouter_ShortRetryAfterRetriesPreferredEndpoint(t *testing.T) {
	var ep1Hits, ep2Hits atomic.Int32
	ep1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if ep1Hits.Add(1) == 1 {
			w.Header().Set("retry-after-ms", "200")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"token rate limit"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok from preferred"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer ep1.Close()
	ep2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ep2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok from backup"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer ep2.Close()

	c := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{
			{Name: "preferred", Protocol: "openai", BaseURL: ep1.URL + "/chat/completions", Model: "preferred-model"},
			{Name: "backup", Protocol: "openai", BaseURL: ep2.URL + "/chat/completions", Model: "backup-model"},
		},
	}, llm.NewBudgetTracker(10000, 1.0))

	start := time.Now()
	resp, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	if resp.Endpoint != "preferred" {
		t.Fatalf("expected preferred endpoint after short retry-after, got %s", resp.Endpoint)
	}
	if ep1Hits.Load() != 2 || ep2Hits.Load() != 0 {
		t.Fatalf("expected preferred retried and backup unused, got preferred=%d backup=%d", ep1Hits.Load(), ep2Hits.Load())
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Fatalf("retry happened before the declared retry-after elapsed")
	}
}
