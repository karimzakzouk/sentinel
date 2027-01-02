package fixpath

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type staticReplayLLM struct{ reply string }

func (s *staticReplayLLM) Name() string { return "static-replay-llm" }
func (s *staticReplayLLM) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{Content: s.reply}}, nil
}

func TestExtractFailingRequest_ProbeURLAndOutboundFilter(t *testing.T) {
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:   core.SignalProbeFailure,
			Name:   "http_probe_failure",
			Labels: map[string]string{"url": "http://user-api.marketly.svc.cluster.local:8080/ready"},
		}},
	}
	// Sentinel's own synthetic monitor probe (http_probe_failure) must NOT become a replay target.
	req := ExtractFailingRequest(inc, "", failureid.FailureIdentity{})
	if req != nil {
		t.Fatalf("expected Sentinel synthetic http_probe_failure to be excluded, got %+v", req)
	}

	outboundLog := `WARN CarrierClient : carrier quote call failed: I/O error on POST request for "https://api.example-carrier.com/v1/quote"`
	if req2 := ExtractFailingRequest(core.Incident{}, outboundLog, failureid.FailureIdentity{}); req2 != nil {
		t.Fatalf("expected outbound client URL to be ignored, got %+v", req2)
	}

	incPay := core.Incident{
		Signals: []core.Signal{{
			Kind:   core.SignalMetricSample,
			Name:   "http.error_rate_anomaly",
			Labels: map[string]string{"source": "ebpf", "method": "POST", "route": "/charge", "status_code": "502"},
		}},
	}
	req3 := ExtractFailingRequest(incPay, "", failureid.FailureIdentity{})
	if req3 == nil || req3.Method != "POST" || req3.Path != "/charge" || !req3.BodyMissing {
		t.Fatalf("expected POST /charge with BodyMissing=true, got %+v", req3)
	}
}

func TestBuildHTTPReplayScript_CheckoutUvicornPortRewriteAndShippingEntrypoint(t *testing.T) {
	chkReplay := &discovery.ReplayRecipe{
		StartCommand: []string{"uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8080", "--workers", "2"},
		HealthPath:   "/ready",
	}
	chkScript := BuildHTTPReplayScript(chkReplay, &CapturedRequest{Method: "GET", Path: "/health"})
	if len(chkScript) != 3 || !strings.Contains(chkScript[2], `--port "$PORT"`) {
		t.Fatalf("expected unquoted --port \"$PORT\" rewrite for uvicorn, got: %s", chkScript[2])
	}
	if strings.Contains(chkScript[2], `'$PORT'`) {
		t.Fatalf("single-quoted $PORT would break uvicorn --port parsing")
	}

	shipReplay := &discovery.ReplayRecipe{
		StartCommand: []string{"sh", "-c", "exec java $JAVA_OPTS -jar ./shipping-api.jar"},
		Env:          map[string]string{"JAVA_OPTS": "-Xmx256m"},
		HealthPath:   "/ready",
	}
	shipScript := BuildHTTPReplayScript(shipReplay, &CapturedRequest{Method: "GET", Path: "/ready"})
	if !strings.Contains(shipScript[2], "exec java $JAVA_OPTS -jar ./shipping-api.jar") || !strings.Contains(shipScript[2], "export JAVA_OPTS=") {
		t.Fatalf("expected shipping-api entrypoint and JAVA_OPTS export, got: %s", shipScript[2])
	}
}

func TestTryDeterministicReplay_LLMFallbackEmpiricalVerifyAndCache(t *testing.T) {
	dir := t.TempDir()
	// No Dockerfile or k8s manifest — only a README with start instructions.
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("Start locally with: python3 server.py\n"), 0o644)
	frozen := &discovery.FrozenRecipe{RepoKey: "demo", Verified: true}
	prov := &staticReplayLLM{reply: `{"build_commands":[],"start_command":["python3","server.py"],"env":{},"port":8080,"health_path":"/health"}`}
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:   core.SignalMetricSample,
			Name:   "http.error_rate_anomaly",
			Labels: map[string]string{"source": "ebpf", "method": "GET", "route": "/items", "status_code": "500"},
		}},
	}
	calls := 0
	Det, reason := TryDeterministicReplay(context.Background(), prov, frozen, inc, "", failureid.FailureIdentity{}, dir, func(_ context.Context, cmd []string) (int, string, error) {
		calls++
		if strings.Contains(cmd[2], "REPLAY_VERIFY_OK") {
			return 0, "REPLAY_VERIFY_OK", nil
		}
		return 1, "SENTINEL_REPLAY_HTTP GET /health -> HTTP 500\nTraceback", nil
	})
	if Det == nil || reason != "" {
		t.Fatalf("expected LLM-verified replay to succeed and reproduce HTTP 500, got det=%v reason=%q", Det, reason)
	}
	if calls != 2 {
		t.Fatalf("expected 2 sandbox calls (1 empirical verify + 1 replay), got %d", calls)
	}
	if frozen.ReplayRecipe == nil || !frozen.ReplayRecipe.Verified || frozen.ReplayRecipe.Source != "llm_verified" {
		t.Fatalf("expected verified ReplayRecipe cached on FrozenRecipe, got %+v", frozen.ReplayRecipe)
	}
}
