package judge

import "testing"

func TestSuiteFailuresParsing(t *testing.T) {
	cases := map[string]string{
		"maven":  "[ERROR] com.marketly.shipping.service.ShippingServiceTest.calculateQuote_rejectsBlankDestinationZip -- Time elapsed: 0.018 s <<< FAILURE!",
		"go":     "--- FAIL: TestReserveConcurrentRequests (0.00s)",
		"pytest": "FAILED tests/test_tasks.py::test_retry - AssertionError",
		"cargo":  "test handlers::tests::missing_q ... FAILED",
		"jest":   "  ✕ rejects missing q (12 ms)",
	}
	want := map[string]string{
		"maven":  "com.marketly.shipping.service.ShippingServiceTest.calculateQuote_rejectsBlankDestinationZip",
		"go":     "TestReserveConcurrentRequests",
		"pytest": "tests/test_tasks.py::test_retry",
		"cargo":  "handlers::tests::missing_q",
		"jest":   "rejects missing q",
	}
	for k, out := range cases {
		f := SuiteFailures(out)
		if !f[want[k]] {
			t.Errorf("%s: got %v, want %q", k, sortedKeys(f), want[k])
		}
	}
}

const shippingBase = `[ERROR] Tests run: 3, Failures: 2, Errors: 0, Skipped: 0
[ERROR] com.marketly.shipping.service.ShippingServiceTest.calculateQuote_rejectsBlankDestinationZip -- Time elapsed: 0.018 s <<< FAILURE!
[ERROR] com.marketly.shipping.service.ShippingReproTest.quoteFallsBack -- Time elapsed: 0.01 s <<< FAILURE!
`

func TestCompareSuite_PreExistingFailureIsNotNew(t *testing.T) {
	patched := `[ERROR] Tests run: 3, Failures: 1, Errors: 0, Skipped: 0
[ERROR] com.marketly.shipping.service.ShippingServiceTest.calculateQuote_rejectsBlankDestinationZip -- Time elapsed: 0.018 s <<< FAILURE!
`
	cmp := CompareSuiteAgainstBase(shippingBase, patched, "src/test/java/com/marketly/shipping/service/ShippingReproTest.java", "class ShippingReproTest { @Test void quoteFallsBack() {} }")
	if !cmp.OK {
		t.Fatalf("pre-existing failure should not reject: %s", cmp.Reason)
	}
}

func TestCompareSuite_NewFailureRejected(t *testing.T) {
	patched := `--- FAIL: TestHealth (0.00s)
--- FAIL: TestChargeEndpointSuccess (0.01s)
`
	base := `--- FAIL: TestHealth (0.00s)
--- FAIL: TestChargeRepro (0.01s)
`
	cmp := CompareSuiteAgainstBase(base, patched, "internal/handler/charge_repro_test.go", "func TestChargeRepro(t *testing.T) {}")
	if cmp.OK {
		t.Fatalf("new failure must reject")
	}
}

func TestCompareSuite_ReproStillFailingRejected(t *testing.T) {
	base := `FAILED tests/test_quote_repro.py::test_quote_repro
`
	patched := base
	cmp := CompareSuiteAgainstBase(base, patched, "tests/test_quote_repro.py", "def test_quote_repro(): pass")
	if cmp.OK {
		t.Fatalf("repro still failing must reject")
	}
}

func TestCompareSuite_UnidentifiedFailureRejected(t *testing.T) {
	cmp := CompareSuiteAgainstBase("--- FAIL: TestA", "[build failed]\nFAIL", "x_repro_test.go", "")
	if cmp.OK {
		t.Fatalf("non-zero exit with no identifiable failing test must reject")
	}
}
