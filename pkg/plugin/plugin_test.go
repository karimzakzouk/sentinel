package plugin_test

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type dummyActionPlugin struct{ name string }

func (d *dummyActionPlugin) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: d.name, Version: "0.1.0", Capabilities: []string{"action"}}
}
func (d *dummyActionPlugin) Health(context.Context) error { return nil }
func (d *dummyActionPlugin) Close() error                 { return nil }
func (d *dummyActionPlugin) Actions() []core.ActionSpec {
	return []core.ActionSpec{{ID: "test.rollback", RiskTier: core.RiskReversibleLow, SupportsUndo: true}}
}
func (d *dummyActionPlugin) Preview(context.Context, core.ActionRequest) (core.ActionPreview, error) {
	return core.ActionPreview{Allowed: true, BlastRadius: 2}, nil
}
func (d *dummyActionPlugin) Execute(_ context.Context, req core.ActionRequest) (core.ActionResult, error) {
	return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: true, ExecutedAt: time.Now()}, nil
}
func (d *dummyActionPlugin) Verify(context.Context, core.ActionRequest, core.ActionResult) (core.CheckResult, error) {
	return core.CheckResult{Passed: true}, nil
}
func (d *dummyActionPlugin) Undo(_ context.Context, req core.ActionRequest, _ core.ActionResult) (core.ActionResult, error) {
	return core.ActionResult{IdempotencyKey: req.IdempotencyKey + ":undo", Succeeded: true}, nil
}

func TestRegistryRegisterAndLookup(t *testing.T) {
	reg := plugin.NewRegistry()
	if err := reg.Register(&dummyActionPlugin{name: "demo"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := reg.Register(&dummyActionPlugin{name: "demo"}); err == nil {
		t.Fatal("expected duplicate registration error")
	}
	ap, spec, ok := reg.ActionFor("test.rollback")
	if !ok || ap == nil || spec.Plugin != "demo" {
		t.Fatalf("unexpected action lookup: ok=%v spec=%+v", ok, spec)
	}
	if errs := reg.HealthAll(context.Background()); errs["demo"] != nil {
		t.Fatalf("unexpected health error: %v", errs["demo"])
	}
}

func TestDeclarativeAdapterMatching(t *testing.T) {
	raw := `
apiVersion: sentinel.io/v1alpha1
kind: IntegrationAdapter
metadata:
  name: argocd
spec:
  priority: 100
  match:
    anyAnnotations:
      - key: argocd.argoproj.io/tracking-id
  ownerRef:
    apiVersion: argoproj.io/v1alpha1
    kind: Application
    nameFromLabel: argocd.argoproj.io/instance
---
apiVersion: sentinel.io/v1alpha1
kind: IntegrationAdapter
metadata:
  name: helm
spec:
  priority: 50
  match:
    anyLabels:
      - key: app.kubernetes.io/managed-by
        value: Helm
  ownerRef:
    apiVersion: v1
    kind: Secret
`
	adapters, err := plugin.ParseAdapterYAML([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(adapters) != 2 || adapters[0].Metadata.Name != "argocd" {
		t.Fatalf("unexpected adapters: %+v", adapters)
	}
	e := core.Entity{
		ID:          "k8s://prod/deployment/checkout",
		Labels:      map[string]string{"app.kubernetes.io/managed-by": "Helm"},
		Annotations: map[string]string{"argocd.argoproj.io/tracking-id": "checkout:apps/Deployment:prod/checkout"},
	}
	matched, ok := plugin.MatchFirst(adapters, e)
	if !ok || matched.Metadata.Name != "argocd" {
		t.Fatalf("expected argocd priority match, got ok=%v name=%q", ok, matched.Metadata.Name)
	}
}
