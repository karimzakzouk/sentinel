package fixpath

import (
	"testing"

	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// Shapes taken from the scored eval: checkout-api probe /ready arrived before the eBPF
// POST /checkout sample; shipping-api had only outbound-client WARN logs plus eBPF POST /quote.
func TestExtractFailingRequest_PrefersServerRouteOverProbe(t *testing.T) {
	inc := core.Incident{Signals: []core.Signal{
		{Kind: core.SignalProbeFailure, Name: "http_probe_failure", Labels: map[string]string{"url": "http://checkout-api.marketly.svc.cluster.local:8080/ready"}},
		{Kind: core.SignalMetricSample, Name: "http.error_rate_anomaly", Labels: map[string]string{"source": "ebpf", "method": "POST", "route": "/checkout", "status_code": "502"}},
	}}
	req := ExtractFailingRequest(inc, "", failureid.FailureIdentity{})
	if req == nil || req.Method != "POST" || req.Path != "/checkout" {
		t.Fatalf("expected POST /checkout over probe /ready, got %+v", req)
	}
}

func TestExtractFailingRequest_RouteFromSignalMessage(t *testing.T) {
	inc := core.Incident{Signals: []core.Signal{
		{Kind: core.SignalLogError, Name: "pod_log_errors", Message: "WARN CarrierClient : carrier quote call failed: I/O error on POST request for \"https://api.example-carrier.com/v1/quote\""},
		{Kind: core.SignalMetricSample, Name: "http.error_rate_anomaly", Message: "eBPF http server error rate 100.0% (7/7 reqs) (top status 500 on POST /quote)"},
	}}
	req := ExtractFailingRequest(inc, "", failureid.FailureIdentity{})
	if req == nil || req.Method != "POST" || req.Path != "/quote" || req.StatusCode != 500 {
		t.Fatalf("expected POST /quote status 500 from signal message, got %+v", req)
	}
}
