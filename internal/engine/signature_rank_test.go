package engine

import (
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestExtractErrorSignaturePrefersErrorLevelOverEarlierWarning(t *testing.T) {
	inc := core.Incident{Signals: []core.Signal{
		{
			Message: "2027-01-01T18:00:58.645Z  WARN 1 --- [shipping-api] carrier quote call failed: I/O error on POST request",
			Labels:  map[string]string{"template": "<TS> WARN <NUM> --- [shipping-api] carrier quote call failed: I/O error on POST request for \"https://api.example-carrier.com/v1/quote\": api.example-carrier.com"},
		},
		{
			Message: "2027-01-01T18:06:56.923Z ERROR 1 --- [shipping-api] Servlet.service() threw exception [Request processing failed: java.util.NoSuchElementException: No value present]",
			Labels:  map[string]string{"template": "<TS> ERROR <NUM> --- [shipping-api] Servlet.service() threw exception [Request processing failed: java.util.NoSuchElementException: No value present] with root cause"},
		},
	}}
	got := extractErrorSignature(inc, "")
	if got == "" || !contains(got, "NoSuchElementException") {
		t.Fatalf("signature = %q, want the ERROR diagnostic", got)
	}
}

func contains(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
