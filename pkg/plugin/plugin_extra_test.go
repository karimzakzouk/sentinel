package plugin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type fakeFullPlugin struct {
	name   string
	closed bool
}

func (f *fakeFullPlugin) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: f.name, Version: "1.0", Capabilities: []string{"source", "action", "check", "sandbox"}}
}
func (f *fakeFullPlugin) Health(context.Context) error          { return nil }
func (f *fakeFullPlugin) Close() error                          { f.closed = true; return nil }
func (f *fakeFullPlugin) Start(context.Context, plugin.EventSink) error { return nil }
func (f *fakeFullPlugin) Actions() []core.ActionSpec {
	return []core.ActionSpec{{ID: "fake.act", Plugin: f.name, RiskTier: core.RiskReversibleLow}}
}
func (f *fakeFullPlugin) Preview(context.Context, core.ActionRequest) (core.ActionPreview, error) {
	return core.ActionPreview{Allowed: true}, nil
}
func (f *fakeFullPlugin) Execute(context.Context, core.ActionRequest) (core.ActionResult, error) {
	return core.ActionResult{Succeeded: true}, nil
}
func (f *fakeFullPlugin) Verify(context.Context, core.ActionRequest, core.ActionResult) (core.CheckResult, error) {
	return core.CheckResult{Passed: true}, nil
}
func (f *fakeFullPlugin) Undo(context.Context, core.ActionRequest, core.ActionResult) (core.ActionResult, error) {
	return core.ActionResult{Succeeded: true}, nil
}
func (f *fakeFullPlugin) CheckKinds() []core.CheckKind { return []core.CheckKind{core.CheckSyntheticProbe} }
func (f *fakeFullPlugin) RunCheck(context.Context, core.Entity, map[string]any) (core.CheckResult, error) {
	return core.CheckResult{Passed: true}, nil
}
func (f *fakeFullPlugin) Run(context.Context, core.SandboxRunRequest) (core.SandboxRunResult, error) {
	return core.SandboxRunResult{ExitCode: 0}, nil
}

func TestRegistry_AllCapabilitiesAndCloseAll(t *testing.T) {
	reg := plugin.NewRegistry()
	fp := &fakeFullPlugin{name: "all-in-one"}
	if err := reg.Register(fp); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(fp); err == nil {
		t.Fatalf("expected duplicate registration error")
	}
	if len(reg.Sources()) != 1 {
		t.Fatalf("expected 1 source")
	}
	if len(reg.ListActions()) != 1 {
		t.Fatalf("expected 1 action")
	}
	if _, _, ok := reg.ActionFor("fake.act"); !ok {
		t.Fatalf("expected ActionFor fake.act")
	}
	if len(reg.ChecksFor(core.CheckSyntheticProbe)) != 1 {
		t.Fatalf("expected 1 check plugin")
	}
	if _, ok := reg.Sandbox("all-in-one"); !ok {
		t.Fatalf("expected sandbox plugin")
	}
	if err := reg.CloseAll(); err != nil || !fp.closed {
		t.Fatalf("CloseAll failed: err=%v closed=%v", err, fp.closed)
	}
}

func TestAdapter_LoadFromDirAndMatchesEntity(t *testing.T) {
	dir := t.TempDir()
	yamlDoc := `apiVersion: sentinel.io/v1alpha1
kind: IntegrationAdapter
metadata:
  name: custom-gitops
spec:
  priority: 50
  match:
    anyAnnotations:
      - key: custom.io/app
        value: billing
  ownerRef:
    apiVersion: custom.io/v1
    kind: Release
    nameFromAnnotation: custom.io/app
    namespaceDefault: default
  pause:
    patchType: merge
    patch:
      spec:
        paused: true
  resume:
    patchType: merge
    patch:
      spec:
        paused: false
`
	if err := os.WriteFile(filepath.Join(dir, "custom.yaml"), []byte(yamlDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	adapters, err := plugin.LoadAdaptersFromDir(dir)
	if err != nil || len(adapters) != 1 {
		t.Fatalf("LoadAdaptersFromDir failed: len=%d err=%v", len(adapters), err)
	}
	eMatch := core.Entity{Annotations: map[string]string{"custom.io/app": "billing"}}
	eMiss := core.Entity{Annotations: map[string]string{"custom.io/app": "other"}}
	if !adapters[0].MatchesEntity(eMatch) || adapters[0].MatchesEntity(eMiss) {
		t.Fatalf("annotation matching broken")
	}
	if _, ok := plugin.MatchFirst(adapters, eMatch); !ok {
		t.Fatalf("MatchFirst should match")
	}
	if _, ok := plugin.MatchFirst(adapters, eMiss); ok {
		t.Fatalf("MatchFirst should not match")
	}
}

func TestMCPClient_FailClosedAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		method, _ := req["method"].(string)
		switch method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "read_logs", "description": "read"},
						{"name": "drop_database", "description": "danger"},
					},
				},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "ok-output"}}},
			})
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_MCP_AUTH", "Bearer tok")
	cli := plugin.NewMCPClient(config.MCPServerConfig{Name: "test-mcp", URL: srv.URL, AuthHeaderEnv: "TEST_MCP_AUTH", AllowedTools: []string{"read_logs"}})
	tools, err := cli.ListAllowedTools(context.Background())
	if err != nil {
		t.Fatalf("ListAllowedTools: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "read_logs" {
		t.Fatalf("expected only read_logs in allowlist, got %+v", tools)
	}
	if _, err := cli.CallTool(context.Background(), "drop_database", nil); err == nil {
		t.Fatalf("expected fail-closed error for non-allowlisted tool")
	}
	out, err := cli.CallTool(context.Background(), "read_logs", map[string]any{"limit": 10})
	if err != nil || out == "" {
		t.Fatalf("CallTool read_logs failed: out=%q err=%v", out, err)
	}
}
