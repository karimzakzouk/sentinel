package judge

import "testing"

func TestSignatureMatchesOutput_StructuredLogMessages(t *testing.T) {
	sig := `ERROR status=504 path=/api/orders tier=standard msg="upstream request timed out"`
	out := "not ok 1 - standard tier timed out\nAssertionError: upstream request timed out"
	if !SignatureMatchesOutput(out, sig) {
		t.Fatalf("expected structured msg=\"...\" diagnostic to match unit test output")
	}

	sig2 := `ERROR status=500 path=/reserve sku=WIDGET-42 msg="reservation rejected: insufficient stock"`
	out2 := "FAIL: test_exact_capacity\nAssertionError: False is not true : reservation rejected: insufficient stock"
	if !SignatureMatchesOutput(out2, sig2) {
		t.Fatalf("expected structured msg=\"...\" diagnostic with colon to match unit test output")
	}

	// Unrelated failure must still NOT match (no weakening of judge)
	unrelated := "FAIL: test_something\nAssertionError: expected 1 got 2"
	if SignatureMatchesOutput(unrelated, sig) {
		t.Fatalf("unrelated failure output must not match structured signature")
	}
}
