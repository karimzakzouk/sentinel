package fixpath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestExtractFailingRequest_ProbeURLAndOutboundFilter(t *testing.T) {
	// Probe URL label (user-api pattern)
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:   core.SignalProbeFailure,
			Name:   "http_probe_failure",
			Labels: map[string]string{"url": "http://user-api.marketly.svc.cluster.local:8080/ready"},
		}},
	}
	req := ExtractFailingRequest(inc, "", failureid.FailureIdentity{})
	if req == nil || req.Method != "GET" || req.Path != "/ready" {
		t.Fatalf("expected GET /ready from probe url, got %+v", req)
	}

	// Outbound client error URL (shipping-api pattern) must NOT be treated as inbound route
	incShip := core.Incident{}
	outboundLog := `WARN CarrierClient : carrier quote call failed: I/O error on POST request for "https://api.example-carrier.com/v1/quote"`
	if req2 := ExtractFailingRequest(incShip, outboundLog, failureid.FailureIdentity{}); req2 != nil {
		t.Fatalf("expected outbound client URL to be ignored, got %+v", req2)
	}

	// eBPF POST without body sets BodyMissing=true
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

func TestDiscoverReplayStartCommand_GoAndNode(t *testing.T) {
	goDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(goDir, "go.mod"), []byte("module demo\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(goDir, "cmd", "server"), 0o755)
	_ = os.WriteFile(filepath.Join(goDir, "cmd", "server", "main.go"), []byte("package main\nfunc main(){}\n"), 0o644)
	goCmd := DiscoverReplayStartCommand(goDir)
	if len(goCmd) == 0 || !strings.Contains(strings.Join(goCmd, " "), "./cmd/server") {
		t.Fatalf("expected go build/run for ./cmd/server, got %q", goCmd)
	}

	nodeDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(nodeDir, "package.json"), []byte(`{"scripts":{"build":"tsc","start":"node dist/server.js"}}`), 0o644)
	nodeCmd := DiscoverReplayStartCommand(nodeDir)
	if len(nodeCmd) == 0 || !strings.Contains(strings.Join(nodeCmd, " "), "npm run build") {
		t.Fatalf("expected npm run build && exec npm start, got %q", nodeCmd)
	}
}
