package investigate_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

func TestLLMClientRetries429AndEnforcesBudget(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("rate limited"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":600,"completion_tokens":500}}`))
	}))
	defer srv.Close()

	budget := llm.NewBudgetTracker(1000, 1.0)
	client := llm.NewHTTPClient(config.LLMConfig{Provider: "openai", BaseURL: srv.URL, Model: "gpt-4o"}, budget).
		WithRetryConfig(2, 5*time.Millisecond)

	resp, err := client.Chat(context.Background(), llm.ChatRequest{
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping"}},
	})
	if err != nil || resp.Message.Content != "ok" || attempts.Load() != 2 {
		t.Fatalf("expected retry success: resp=%+v err=%v attempts=%d", resp, err, attempts.Load())
	}
	if _, err := client.Chat(context.Background(), llm.ChatRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: "ping2"}}}); err == nil {
		t.Fatal("expected token budget exceeded error")
	}
}

func TestInvestigatorSeparatesV2TriggerFromV1LatentDefect(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	g := graph.New(st)
	led := ledger.New(st)
	reg := plugin.NewRegistry()

	eid := core.EntityID("k8s://prod/deployment/checkout")
	_ = g.UpsertEntity(ctx, core.Entity{ID: eid, Kind: "deployment", Name: "checkout", Scope: "prod"})
	chgV2 := core.Change{
		ID:         "chg-v2-flag",
		EntityID:   eid,
		Kind:       "config_hash",
		Summary:    "v2 enabled coupon_v1_path=true",
		OccurredAt: time.Now().UTC().Add(-3 * time.Minute),
	}
	_ = g.RecordChange(ctx, chgV2)

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if turn.Add(1) == 1 {
			resp := map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "list_recent_changes",
								"arguments": `{"entity_id":"k8s://prod/deployment/checkout"}`,
							},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 30},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		verdict := `{"summary":"v2 config enabled dormant v1 coupon nil-pointer bug","trigger_change_id":"chg-v2-flag","root_cause_defect":"v1 ApplyCoupon dereferences nil coupon pointer","confidence":0.92,"evidence":["panic in coupon.go:42","chg-v2-flag enabled coupon_v1_path"],"proposed_action":{"action_id":"k8s.deployment.rollback","target_entity":"k8s://prod/deployment/checkout","params":{},"reason":"disable v2 trigger immediately"}}`
		resp := map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": verdict}}},
			"usage":   map[string]any{"prompt_tokens": 150, "completion_tokens": 80},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := llm.NewHTTPClient(config.LLMConfig{Provider: "openai", BaseURL: srv.URL, Model: "gpt-4o"}, llm.NewBudgetTracker(50000, 2.0))
	inv := investigate.New(client, g, reg, led, 6)

	det := detect.Detection{
		EntityID:      eid,
		Kind:          "statistical_spike",
		Signal:        core.Signal{Name: "error_rate", Severity: core.SeverityCritical},
		RecentChanges: []core.Change{chgV2},
		Summary:       "error spike on checkout",
	}

	res, err := inv.Investigate(ctx, "inc-v1v2", det, "panic: nil pointer dereference in coupon.go:42", false)
	if err != nil {
		t.Fatalf("investigate: %v", err)
	}
	if res.FastPath || res.TriggerChange == nil || res.TriggerChange.ID != "chg-v2-flag" {
		t.Fatalf("expected TriggerChange=chg-v2-flag, got %+v", res)
	}
	if res.RootCauseDefect == "" || res.ProposedAction == nil || res.ProposedAction.ActionID != "k8s.deployment.rollback" {
		t.Fatalf("expected separated RootCauseDefect and ProposedAction, got %+v", res)
	}
}
