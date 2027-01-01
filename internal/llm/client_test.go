package llm_test

import (
	"context"
	"encoding/json"
	"errors"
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
	c := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{{
			Name:     "anthropic-test",
			Protocol: "anthropic",
			BaseURL:  srv.URL + "/v1/messages",
			Model:    "claude-sonnet",
		}},
	}, b)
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

func TestLLMClient400NoRetryAndNoFailover(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer srv.Close()

	c := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{{
			Name:     "ep1",
			Protocol: "openai",
			BaseURL:  srv.URL + "/v1/chat/completions",
			Model:    "gpt-4o",
		}},
	}, nil)
	if _, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "x"}}}); err == nil {
		t.Fatal("expected 400 error")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 400 not to retry, got %d hits", hits.Load())
	}
}

func TestLLMRouter_FailoverOn429AndSkipsCooledDownEndpoint(t *testing.T) {
	var ep1Hits, ep2Hits atomic.Int32

	ep1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ep1Hits.Add(1)
		w.Header().Set("Retry-After", "120")
		w.Header().Set("X-Should-Retry", "false")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"RPD limit reached"}}`))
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
			{Name: "groq-primary", Protocol: "openai", BaseURL: ep1.URL + "/chat/completions", Model: "primary-model"},
			{Name: "openrouter-backup", Protocol: "openai", BaseURL: ep2.URL + "/chat/completions", Model: "backup-model"},
		},
	}, llm.NewBudgetTracker(10000, 1.0))

	// Call 1: hits ep1 -> 429 -> immediately fails over to ep2.
	resp1, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "first"}}})
	if err != nil {
		t.Fatalf("expected failover to succeed, got err=%v", err)
	}
	if resp1.Endpoint != "openrouter-backup" || resp1.Model != "backup-model" || resp1.Message.Content != "ok from backup" {
		t.Fatalf("unexpected failover response: %+v", resp1)
	}

	// Call 2: ep1 is in cooldown -> MUST NOT be hammered; goes straight to ep2!
	resp2, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "second"}}})
	if err != nil {
		t.Fatalf("second call failed: %v", err)
	}
	if resp2.Endpoint != "openrouter-backup" {
		t.Fatalf("expected second call on backup, got %+v", resp2)
	}
	if ep1Hits.Load() != 1 || ep2Hits.Load() != 2 {
		t.Fatalf("expected ep1 hammered once (cooldown honored) and ep2 hit twice; got ep1=%d ep2=%d", ep1Hits.Load(), ep2Hits.Load())
	}
}

func TestLLMRouter_AllEndpointsExhaustedReturnsEarliestRetryAt(t *testing.T) {
	ep1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("ep1 rate limited"))
	}))
	defer ep1.Close()

	ep2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("ep2 rate limited"))
	}))
	defer ep2.Close()

	c := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{
			{Name: "ep1", Protocol: "openai", BaseURL: ep1.URL, Model: "m1"},
			{Name: "ep2", Protocol: "openai", BaseURL: ep2.URL, Model: "m2"},
		},
	}, nil)

	before := time.Now().UTC()
	_, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err == nil {
		t.Fatal("expected AllEndpointsExhaustedError")
	}
	var ex *llm.AllEndpointsExhaustedError
	if !errors.As(err, &ex) {
		t.Fatalf("expected *AllEndpointsExhaustedError, got %T: %v", err, err)
	}
	delta := ex.NextRetryAt.Sub(before)
	if delta < 25*time.Second || delta > 40*time.Second {
		t.Fatalf("expected earliest NextRetryAt ~30s (from ep2), got delta=%v (%s)", delta, ex.NextRetryAt)
	}
}

type mockCustomAdapter struct{}

func (mockCustomAdapter) Name() string { return "mock-bedrock" }
func (mockCustomAdapter) BuildRequest(req llm.ChatRequest, _ string) ([]byte, map[string]string, error) {
	b, err := json.Marshal(map[string]any{"custom_model": req.Model})
	return b, map[string]string{"Content-Type": "application/json"}, err
}
func (mockCustomAdapter) ParseResponse(raw []byte) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "custom:" + string(raw)}}, nil
}

func TestLLMRouter_CustomProtocolPluginRegistration(t *testing.T) {
	llm.RegisterProtocol(mockCustomAdapter{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	c := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{{
			Name:     "bedrock-ep",
			Protocol: "mock-bedrock",
			BaseURL:  srv.URL + "/invoke",
			Model:    "anthropic.claude-v3",
		}},
	}, nil)
	resp, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil || resp.Message.Content != "custom:ok" || resp.Endpoint != "bedrock-ep" {
		t.Fatalf("custom protocol failed: resp=%+v err=%v", resp, err)
	}
}

func TestLLMRouter_WaitsInPlaceForShortTPMCooldownWithoutAborting(t *testing.T) {
	var calls atomic.Int32
	ep := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("short TPM limit"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "recovered after TPM wait"}}},
		})
	}))
	defer ep.Close()

	// Disable single-endpoint retries so the 429 goes through the router's short in-call wait path.
	c := llm.NewHTTPClient(config.LLMConfig{
		Endpoints: []config.LLMEndpointConfig{
			{Name: "ep1", Protocol: "openai", BaseURL: ep.URL, Model: "m1"},
			{Name: "ep2", Protocol: "openai", BaseURL: ep.URL, Model: "m2"},
		},
	}, nil).WithMaxInCallWait(3 * time.Second)

	resp, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("expected short TPM cooldown to wait in-place and succeed, got %v", err)
	}
	if resp.Message.Content != "recovered after TPM wait" {
		t.Fatalf("unexpected content: %q", resp.Message.Content)
	}
}

func TestLLMRouter_InCallWaitLimitsAreConfigDriven(t *testing.T) {
	newServer := func(calls *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte("short TPM limit"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok"}}},
			})
		}))
	}
	dur := func(d time.Duration) *time.Duration { return &d }
	num := func(n int) *int { return &n }

	// Explicit 0 waits from config disables in-call waiting: the short 429 surfaces as exhausted.
	var c1 atomic.Int32
	s1 := newServer(&c1)
	defer s1.Close()
	client1 := llm.NewHTTPClient(config.LLMConfig{
		Endpoints:      []config.LLMEndpointConfig{{Name: "ep1", Protocol: "openai", BaseURL: s1.URL, Model: "m"}},
		MaxInCallWaits: num(0),
	}, nil)
	_, err := client1.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	var exhausted *llm.AllEndpointsExhaustedError
	if !errors.As(err, &exhausted) {
		t.Fatalf("max_in_call_waits=0 must disable in-call waits, got err=%v", err)
	}

	// Explicit max_in_call_wait below the cooldown also disables waiting for that cooldown.
	var c2 atomic.Int32
	s2 := newServer(&c2)
	defer s2.Close()
	client2 := llm.NewHTTPClient(config.LLMConfig{
		Endpoints:     []config.LLMEndpointConfig{{Name: "ep1", Protocol: "openai", BaseURL: s2.URL, Model: "m"}},
		MaxInCallWait: dur(200 * time.Millisecond),
	}, nil)
	_, err = client2.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if !errors.As(err, &exhausted) {
		t.Fatalf("max_in_call_wait=200ms must not wait for a 1s cooldown, got err=%v", err)
	}

	// Configured waits allow recovery in place.
	var c3 atomic.Int32
	s3 := newServer(&c3)
	defer s3.Close()
	client3 := llm.NewHTTPClient(config.LLMConfig{
		Endpoints:      []config.LLMEndpointConfig{{Name: "ep1", Protocol: "openai", BaseURL: s3.URL, Model: "m"}},
		MaxInCallWait:  dur(3 * time.Second),
		MaxInCallWaits: num(2),
	}, nil)
	resp, err := client3.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("configured in-call wait should recover, got resp=%+v err=%v", resp, err)
	}
}

func TestLLMRouter_ModelToolCallFailureRegeneratesThenFailsOver(t *testing.T) {
	var badCalls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"Tool call validation failed: attempted to call tool 'git_diff<|channel|>commentary' which was not in request.tools","code":"tool_use_failed"}}`))
	}))
	defer bad.Close()
	var goodCalls atomic.Int32
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		goodCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer good.Close()

	c := llm.NewHTTPClient(config.LLMConfig{Endpoints: []config.LLMEndpointConfig{
		{Name: "bad", Protocol: "openai", BaseURL: bad.URL, Model: "m1"},
		{Name: "good", Protocol: "openai", BaseURL: good.URL, Model: "m2"},
	}}, nil)
	resp, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil || resp.Message.Content != "ok" {
		t.Fatalf("expected failover after model tool-call failures, got resp=%+v err=%v", resp, err)
	}
	if badCalls.Load() != 3 {
		t.Fatalf("expected 1 initial + 2 regeneration attempts on the failing endpoint, got %d", badCalls.Load())
	}

	// A genuine malformed client request (400 without tool_use_failed) must still fail fast.
	var plainCalls atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid model"}}`))
	}))
	defer plain.Close()
	c2 := llm.NewHTTPClient(config.LLMConfig{Endpoints: []config.LLMEndpointConfig{
		{Name: "plain", Protocol: "openai", BaseURL: plain.URL, Model: "m1"},
		{Name: "good", Protocol: "openai", BaseURL: good.URL, Model: "m2"},
	}}, nil)
	if _, err := c2.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err == nil {
		t.Fatal("expected plain 400 to fail without failover")
	}
	if plainCalls.Load() != 1 {
		t.Fatalf("expected plain 400 to be attempted once, got %d", plainCalls.Load())
	}
}
