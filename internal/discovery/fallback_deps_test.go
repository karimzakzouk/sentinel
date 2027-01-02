package discovery

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type fakeFallbackSandbox struct {
	plugin.SandboxPlugin
	lastReq core.SandboxRunRequest
}

func (f *fakeFallbackSandbox) Run(_ context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	f.lastReq = req
	return core.SandboxRunResult{ExitCode: 0, Stdout: "Tests: 3 passed, 3 total\n"}, nil
}
func (f *fakeFallbackSandbox) CloseSession(_ context.Context, _ string) error { return nil }
func (f *fakeFallbackSandbox) Close() error { return nil }
func (f *fakeFallbackSandbox) Health(_ context.Context) error { return nil }
func (f *fakeFallbackSandbox) Info() plugin.PluginInfo { return plugin.PluginInfo{Name: "fake"} }

type fakeFallbackLLM struct{}

func (f *fakeFallbackLLM) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{
		Role:    llm.RoleAssistant,
		Content: `{"candidates":[{"sandbox_image":"node:20-alpine","setup_commands":[],"test_command":["npm test"]}]}`,
	}}, nil
}

func TestFallbackRecipeInheritsDepsAndNormalizesCommand(t *testing.T) {
	dir := t.TempDir()
	// Repo with NO CI/Makefile/package.json scripts so deterministic candidates are empty -> triggers llm_discovery.
	_ = os.WriteFile(filepath.Join(dir, "index.js"), []byte("module.exports = {}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM node:20-alpine\n"), 0o644)
	sb := &fakeFallbackSandbox{}
	d := New(sb, &fakeFallbackLLM{}, nil).WithClusterInspector(func(_ context.Context, _ core.EntityID) *ClusterDependencyContext {
		return &ClusterDependencyContext{
			Namespace:    "marketly",
			WorkloadName: "user-api",
			EnvSpecs:     []WorkloadEnvSpec{{Name: "REDIS_URL", Value: "redis://redis:6379/0"}},
			Services:     []ClusterServiceInfo{{Name: "redis", Namespace: "marketly", Ports: []int{6379}, Image: "redis:7-alpine"}},
		}
	})
	recipe, err := d.DiscoverForEntity(context.Background(), "inc-1", "k8s://marketly/deployment/user-api", dir, "deadbeef", 10*time.Second)
	if err != nil {
		t.Fatalf("Discover error: %v", err)
	}
	if !recipe.Verified || recipe.Source != "llm_discovery" {
		t.Fatalf("expected verified llm_discovery recipe, got verified=%v source=%q reasons=%v", recipe.Verified, recipe.Source, recipe.FailureReasons)
	}
	if len(recipe.Services) == 0 || recipe.Services[0].Name != "redis" {
		t.Fatalf("expected fallback recipe to inherit redis service, got %+v", recipe.Services)
	}
	if recipe.Env["REDIS_URL"] != "redis://127.0.0.1:6379/0" {
		t.Fatalf("expected loopback REDIS_URL in fallback recipe env, got %+v", recipe.Env)
	}
	if len(recipe.TestCommand) < 2 || recipe.TestCommand[0] != "npm" || recipe.TestCommand[1] != "test" {
		t.Fatalf("expected normalized argv [npm test], got %q", recipe.TestCommand)
	}
}
