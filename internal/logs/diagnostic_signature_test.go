package logs

import "testing"

func TestStableSignaturePrefersQuotedDiagnostic(t *testing.T) {
	tmpl := `ERROR status=<NUM> path=/api/orders tier=standard elapsed_ms=<NUM> timeout_ms=<NUM> msg="upstream request timed out"`
	got := StableSignatureFromTemplate(tmpl)
	if got != `msg="upstream request timed out"` {
		t.Fatalf("got %q", got)
	}
	panicSig := StableSignatureFromTemplate("panic: runtime error: index out of range")
	if panicSig == "" {
		t.Fatal("panic signature should remain non-empty")
	}
}
