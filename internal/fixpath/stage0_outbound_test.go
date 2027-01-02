package fixpath

import (
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestDiscoverOutboundFaultStub_TimeoutAndRateLimit(t *testing.T) {
	replay := &discovery.ReplayRecipe{
		StartCommand: []string{"uvicorn", "app.main:app", "--port", "8080"},
		Env: map[string]string{
			"CHECKOUT_INVENTORY_API_URL": "http://slow-inventory.marketly.svc:8080",
			"DATABASE_URL":               "postgres://postgres:5432/app",
			"LOCAL_URL":                  "http://127.0.0.1:9000",
		},
	}
	spec := DiscoverOutboundFaultStub(core.Incident{}, "ERROR checkout failed error=timed out", replay)
	if spec == nil || spec.Kind != "timeout" || len(spec.EnvKeys) != 1 || spec.EnvKeys[0] != "CHECKOUT_INVENTORY_API_URL" {
		t.Fatalf("expected timeout stub for CHECKOUT_INVENTORY_API_URL only, got %+v", spec)
	}
	sh := renderOutboundStubShell(spec)
	if !strings.Contains(sh, "ThreadingHTTPServer") || !strings.Contains(sh, "export CHECKOUT_INVENTORY_API_URL=") {
		t.Fatalf("unexpected stub shell: %s", sh)
	}

	payReplay := &discovery.ReplayRecipe{
		StartCommand: []string{"./payments-api"},
		Env:          map[string]string{"STRIPE_API_URL": "http://mock-stripe:8080"},
	}
	spec2 := DiscoverOutboundFaultStub(core.Incident{}, "stripe error: rate_limited — too many requests", payReplay)
	if spec2 == nil || spec2.Kind != "status" || spec2.StatusCode != 429 {
		t.Fatalf("expected 429 status stub, got %+v", spec2)
	}
}


func TestBuildHTTPReplayScriptWithFault_NilFaultInitializesStubPID(t *testing.T) {
	replay := &discovery.ReplayRecipe{
		StartCommand: []string{"./server"},
		HealthPath:   "/health",
	}
	req := &CapturedRequest{Method: "POST", Path: "/charge", Body: "{}"}
	cmd := BuildHTTPReplayScriptWithFault(replay, req, nil)
	if len(cmd) < 3 {
		t.Fatalf("expected sh -c script, got %v", cmd)
	}
	script := cmd[2]
	if !strings.Contains(script, "STUB_PID=\"\"") {
		t.Fatalf("expected STUB_PID=\"\" initialization so set -u never fails on trap")
	}
	if !strings.Contains(script, "${STUB_PID:-}") {
		t.Fatalf("expected ${STUB_PID:-} guard in EXIT trap")
	}
}
