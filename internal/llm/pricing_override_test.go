package llm_test

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

func f64(v float64) *float64 { return &v }

func nearly(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// endpointWithoutPricing serves chat completions (with cached prompt tokens) and a /models listing
// that carries no pricing, like Azure OpenAI's v1 API.
func endpointWithoutPricing(t *testing.T, modelsBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/openai/v1/models":
			_, _ = w.Write([]byte(modelsBody))
		case "/openai/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer test-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"get_pod_logs","arguments":"{}"}}]}}],"usage":{"prompt_tokens":10000,"completion_tokens":1000,"prompt_tokens_details":{"cached_tokens":4000}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func chatOnceForPricing(t *testing.T, ep config.LLMEndpointConfig) (llm.Usage, float64) {
	t.Helper()
	t.Setenv("PRICING_TEST_KEY", "test-key")
	ep.APIKeyEnv = "PRICING_TEST_KEY"
	b := llm.NewBudgetTracker(0, 0)
	c := llm.NewHTTPClient(config.LLMConfig{Endpoints: []config.LLMEndpointConfig{ep}}, b)
	c.DiscoverCapabilities(context.Background())
	resp, err := c.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	_, usd := b.Totals()
	return resp.Usage, usd
}

func TestPricingOverrideUsedWhenProviderAdvertisesNoPricing(t *testing.T) {
	srv := endpointWithoutPricing(t, `{"data":[{"id":"dep-mini","capabilities":{"chat_completion":true}}]}`)
	u, usd := chatOnceForPricing(t, config.LLMEndpointConfig{
		Name: "paid", Protocol: "openai", BaseURL: srv.URL + "/openai/v1/chat/completions", Model: "dep-mini",
		PromptPricePer1M: f64(0.40), CompletionPricePer1M: f64(1.60), CachedPromptPricePer1M: f64(0.10),
	})
	if u.CachedPromptTokens != 4000 {
		t.Fatalf("cached tokens not parsed: %+v", u)
	}
	// 6000 uncached * 0.40 + 4000 cached * 0.10 + 1000 completion * 1.60, per 1M.
	want := (6000*0.40 + 4000*0.10 + 1000*1.60) / 1e6
	if !nearly(u.EstimatedUSD, want) || !nearly(usd, want) {
		t.Fatalf("cost = %g (tracker %g), want %g", u.EstimatedUSD, usd, want)
	}
}

func TestPricingOverrideIgnoredWhenDiscoveryProvidesPricing(t *testing.T) {
	srv := endpointWithoutPricing(t, `{"data":[{"id":"dep-mini","pricing":{"prompt":"0.000001","completion":"0.000002"}}]}`)
	u, _ := chatOnceForPricing(t, config.LLMEndpointConfig{
		Name: "paid", Protocol: "openai", BaseURL: srv.URL + "/openai/v1/chat/completions", Model: "dep-mini",
		PromptPricePer1M: f64(100), CompletionPricePer1M: f64(100),
	})
	// Discovery wins: discovered prompt price applies to cached tokens too (no cached override set).
	want := (10000*1.0 + 1000*2.0) / 1e6
	if !nearly(u.EstimatedUSD, want) {
		t.Fatalf("cost = %g, want discovered %g", u.EstimatedUSD, want)
	}
}

func TestPricingFallsBackToConservativeDefaultWithoutDiscoveryOrOverride(t *testing.T) {
	srv := endpointWithoutPricing(t, `{"data":[{"id":"dep-mini"}]}`)
	u, _ := chatOnceForPricing(t, config.LLMEndpointConfig{
		Name: "paid", Protocol: "openai", BaseURL: srv.URL + "/openai/v1/chat/completions", Model: "dep-mini",
	})
	want := (10000*3.0 + 1000*15.0) / 1e6
	if !nearly(u.EstimatedUSD, want) {
		t.Fatalf("cost = %g, want default %g", u.EstimatedUSD, want)
	}
}
