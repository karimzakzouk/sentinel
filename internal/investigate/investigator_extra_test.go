package investigate_test

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type invScriptedLLM struct {
	turns []llm.ChatResponse
	idx   int
}

func (s *invScriptedLLM) Name() string { return "scripted" }
func (s *invScriptedLLM) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	out := s.turns[s.idx]
	s.idx++
	return out, nil
}

func TestInvestigator_FastPathConfigHashAndResourceChange(t *testing.T) {
	ctx := context.Background()
	g := graph.New(nil)
	depID := core.EntityID("k8s://prod/deployment/api")
	podID := core.EntityID("k8s://prod/pod/api-1")
	cmID := core.EntityID("k8s://prod/configmap/api-cfg")
	_ = g.UpsertEntity(ctx, core.Entity{ID: depID, Kind: "deployment", Scope: "prod"})
	_ = g.UpsertEntity(ctx, core.Entity{ID: podID, Kind: "pod", Scope: "prod"})
	_ = g.UpsertEntity(ctx, core.Entity{ID: cmID, Kind: "configmap", Scope: "prod"})
	_ = g.UpsertRelation(ctx, core.Relation{From: depID, To: podID, Kind: "owns"})
	_ = g.UpsertRelation(ctx, core.Relation{From: depID, To: cmID, Kind: "uses_config"})

	inv := investigate.New(nil, g, plugin.NewRegistry(), nil, 4)

	detCM := detect.Detection{
		EntityID: podID,
		Kind:     "hard_failure",
		Signal:   core.Signal{Name: "CrashLoopBackOff", Labels: map[string]string{"new_revision": "true"}},
		RecentChanges: []core.Change{
			{ID: "chg-cm", EntityID: cmID, Kind: "config_hash", Summary: "configmap api-cfg changed", OccurredAt: time.Now().UTC()},
			{ID: "chg-rst", EntityID: depID, Kind: "config_rollout", Summary: "restarted", OccurredAt: time.Now().UTC()},
		},
	}
	resCM, err := inv.Investigate(ctx, "inc-cm", detCM, "", true)
	if err != nil || resCM.TriggerChange == nil || resCM.TriggerChange.ID != "chg-cm" {
		t.Fatalf("expected config_hash change blamed, got %+v err=%v", resCM, err)
	}

	detOOM := detect.Detection{
		EntityID: podID,
		Kind:     "hard_failure",
		Signal:   core.Signal{Name: "OOMKilled", Labels: map[string]string{"new_revision": "true"}},
		RecentChanges: []core.Change{
			{ID: "chg-oom", EntityID: depID, Kind: "resource_change", Summary: "memory 128Mi->16Mi", OccurredAt: time.Now().UTC()},
		},
	}
	resOOM, err := inv.Investigate(ctx, "inc-oom", detOOM, "", true)
	if err != nil || resOOM.TriggerChange == nil || resOOM.TriggerChange.ID != "chg-oom" || resOOM.ProposedAction == nil {
		t.Fatalf("expected resource_change blamed + rollback proposed, got %+v err=%v", resOOM, err)
	}
}

func TestInvestigator_LLMToolsAndCustomReadOnlyTool(t *testing.T) {
	ctx := context.Background()
	g := graph.New(nil)
	depID := core.EntityID("k8s://prod/deployment/web")
	_ = g.UpsertEntity(ctx, core.Entity{ID: depID, Kind: "deployment", Name: "web", Scope: "prod"})

	prov := &invScriptedLLM{
		turns: []llm.ChatResponse{
			{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "1", Name: "get_entity", Arguments: `{"entity_id":"` + string(depID) + `"}`},
				{ID: "2", Name: "get_neighbors", Arguments: `{"entity_id":"` + string(depID) + `"}`},
				{ID: "3", Name: "get_recent_changes", Arguments: `{"entity_id":"` + string(depID) + `"}`},
				{ID: "4", Name: "custom_metric", Arguments: `{"q":"cpu"}`},
			}}},
			{Message: llm.Message{Role: llm.RoleAssistant, Content: `{"summary":"analyzed","root_cause_defect":"nil deref","confidence":0.88,"evidence":["custom"]}`}},
		},
	}
	inv := investigate.New(prov, g, plugin.NewRegistry(), nil, 4)
	inv.RegisterReadOnlyTool(llm.ToolDef{Name: "custom_metric", Description: "reads metric"}, func(_ context.Context, _ map[string]any) (string, error) {
		return "cpu=95%", nil
	})

	res, err := inv.Investigate(ctx, "inc-llm", detect.Detection{EntityID: depID, Kind: "statistical_spike", Summary: "spike"}, "err log", false)
	if err != nil || res.RootCauseDefect != "nil deref" || res.Confidence < 0.8 {
		t.Fatalf("unexpected LLM investigation result: %+v err=%v", res, err)
	}
}
