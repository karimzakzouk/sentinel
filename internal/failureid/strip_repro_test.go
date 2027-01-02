package failureid

import (
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestStripTestIdentifiers_PytestNodeIDDoesNotSpoofFamily(t *testing.T) {
	// Real failure from marketly eval run 7 notification-worker:
	// Fixture setup failed with FrozenInstanceError, but pytest node ID contained "dns_gaierror".
	out := `_____________________ ERROR at setup of test_notification_dns_gaierror _____________________
tests/test_repro_dns.py::test_notification_dns_gaierror
E   dataclasses.FrozenInstanceError: cannot assign to field 'smtp_host'
FAILED tests/test_repro_dns.py::test_notification_dns_gaierror
`
	id := ExtractFromOutput(out, []string{"worker/notify.py", "tests/test_repro_dns.py"})
	for _, fam := range id.Families {
		if fam == "dns_resolution" {
			t.Fatalf("test function name spoofed dns_resolution family: %+v", id)
		}
	}
	foundFrozen := false
	for _, et := range id.ErrorTypes {
		if et == "FrozenInstanceError" {
			foundFrozen = true
		}
	}
	if !foundFrozen {
		t.Fatalf("expected FrozenInstanceError to be preserved, got %+v", id.ErrorTypes)
	}
}

func TestReproAssertsError(t *testing.T) {
	cases := []struct {
		src  string
		want bool
	}{
		{"expect { worker.perform }.to raise_error(NoMethodError)", true},
		{"with pytest.raises(KeyError):\n    fn()", true},
		{"#[should_panic]\nfn test_oob() {}", true},
		{"expect(result).to eq(42)", false},
		{"assert res.status_code == 200", false},
	}
	for _, tc := range cases {
		got, _ := ReproAssertsError(tc.src)
		if got != tc.want {
			t.Errorf("ReproAssertsError(%q) = %v, want %v", tc.src, got, tc.want)
		}
	}
}

func TestReproAssertsError_RejectsErrorTextAndFailureStatusOracles(t *testing.T) {
	// Generic regression: repro asserting failure status + error message substring (like PR #22 pattern)
	errorTextRepro := `
def test_dns_failure():
    result = send_email(payload)
    assert result["status"] == "failed"
    assert "gaierror" in result["last_error"].lower()
    assert "name or service not known" in result["last_error"].lower()
`
	if ok, reason := ReproAssertsError(errorTextRepro); !ok {
		t.Fatalf("expected error-text/status oracle to be rejected, got ok=false")
	} else if reason == "" {
		t.Fatalf("expected non-empty rejection reason")
	}

	// Behavioral oracle asserting healthy/retry behavior MUST be allowed
	behavioralRepro := `
def test_dns_retry_recovers():
    result = send_email(payload)
    assert result["status"] == "sent"
    assert result["attempts"] >= 2
`
	if ok, reason := ReproAssertsError(behavioralRepro); ok {
		t.Fatalf("expected behavioral oracle to be allowed, got rejected: %s", reason)
	}
}

func TestIsErrorTextOnlyPatch_RejectsErrorMessageRewrite(t *testing.T) {
	fakePatch := `diff --git a/app/tasks.py b/app/tasks.py
--- a/app/tasks.py
+++ b/app/tasks.py
@@ -64,7 +64,14 @@ def send_email(self, payload):
     except Exception as exc:
         notification.status = NotificationStatus.FAILED
-        notification.last_error = f"{type(exc).__name__}: {exc}"
+        last_error_str = f"{type(exc).__name__}: {exc}"
+        if "temporary failure in name resolution" in last_error_str.lower():
+            last_error_str = last_error_str.lower().replace(
+                "temporary failure in name resolution",
+                "name or service not known"
+            )
+        notification.last_error = last_error_str
`
	if ok, _ := IsErrorTextOnlyPatch(fakePatch); !ok {
		t.Fatalf("expected error-text-rewriting patch to be rejected")
	}

	realPatch := `diff --git a/app/tasks.py b/app/tasks.py
--- a/app/tasks.py
+++ b/app/tasks.py
@@ -40,3 +40,4 @@
-RETRYABLE_EXCEPTIONS = (TimeoutError, ConnectionError)
+RETRYABLE_EXCEPTIONS = (TimeoutError, ConnectionError, OSError)
`
	if ok, reason := IsErrorTextOnlyPatch(realPatch); ok {
		t.Fatalf("expected real retry-config fix to be allowed, got rejected: %s", reason)
	}
}

func TestReproAssertsIncidentError_AllowsLegitimateValidationErrorRepros(t *testing.T) {
	// Incident was a ZeroDivisionError / panic, and the legitimate fix validates input
	// and raises ValueError (or returns HTTP 400 Bad Request). Both repros MUST be allowed.
	inc := &FailureIdentity{ErrorTypes: []string{"ZeroDivisionError"}}

	valErrRepro := `
def test_zero_quantity_raises_value_error():
    with pytest.raises(ValueError):
        calculate_unit_price(total=100, qty=0)
`
	if rejected, reason := ReproAssertsIncidentError(valErrRepro, inc); rejected {
		t.Fatalf("legitimate ValueError validation repro was over-rejected: %s", reason)
	}

	badReqRepro := `
def test_invalid_input_returns_400():
    resp = client.post("/orders", json={"qty": -1})
    assert resp.status_code == 400
`
	if rejected, reason := ReproAssertsIncidentError(badReqRepro, inc); rejected {
		t.Fatalf("legitimate HTTP 400 validation repro was over-rejected: %s", reason)
	}

	// Repro asserting the incident's OWN ZeroDivisionError MUST still be rejected.
	sameErrRepro := `
def test_zero_div():
    with pytest.raises(ZeroDivisionError):
        calculate_unit_price(total=100, qty=0)
`
	if rejected, _ := ReproAssertsIncidentError(sameErrRepro, inc); !rejected {
		t.Fatalf("expected repro asserting incident's own ZeroDivisionError to be rejected")
	}
}

func TestIsErrorTextOnlyPatch_AllowsLegitimateErrorReturningFixes(t *testing.T) {
	// Legitimate fix: adds input validation and returns an error instead of panicking.
	validErrFix := `diff --git a/handler.go b/handler.go
--- a/handler.go
+++ b/handler.go
@@ -10,3 +10,6 @@ func Charge(amount int) error {
+	if amount <= 0 {
+		return fmt.Errorf("invalid charge amount: %d", amount)
+	}
 	return process(amount)
 }
`
	if rejected, reason := IsErrorTextOnlyPatch(validErrFix); rejected {
		t.Fatalf("legitimate error-returning validation fix was over-rejected: %s", reason)
	}
}

func TestMatch_AcceptsUnitLevelLogicReproAtLocalizedCode(t *testing.T) {
	// Mirrors logic-py: HTTP incident logs "reservation rejected: insufficient stock" with no
	// typed exception, while unit repro calls reserve() in inventory/stock.py directly and fails
	// with AssertionError: False is not True (without emitting the HTTP log message).
	inc := FailureIdentity{
		MessageEssence:   []string{"reservation rejected: insufficient stock"},
		LocalizedFiles:   []string{"inventory/stock.py"},
		LocalizedSymbols: []string{"reserve"},
		Ambiguous:        false,
	}
	reproOut := `FAILED tests/test_repro_boundary.py::test_reserve_exact_stock - AssertionError: assert False is True`
	reproSrc := `from inventory.stock import StockStore
def test_reserve_exact_stock():
    s = StockStore({"sku-1": 5})
    assert s.reserve("sku-1", 5) is True
`
	outID := ExtractFromOutput(reproOut, []string{"inventory/stock.py", "app.py"})
	outID.ReproSource = reproSrc

	res := Match(inc, outID)
	if !res.Matched {
		t.Fatalf("expected unit-level logic repro exercising localized code to match, got rejected: %+v", res)
	}
}

func TestMatch_RejectsCheckout422ValidationErrorEvenWithLLMProposal(t *testing.T) {
	// Real checkout-api output from eval 53230971239: incident was a timeout/504, but repro
	// sent a malformed dict for shipping_address and failed with HTTP 422 Pydantic error.
	inc := FailureIdentity{
		MessageEssence: []string{"upstream request timed out"},
		HTTPStatus:     504,
		Ambiguous:      true,
	}
	incEvidence := "ERROR upstream request timed out after 5s on POST /checkout (504)"
	reproOut := `FAILED tests/test_checkout_repro_timeout.py::test_checkout_does_not_timeout_and_succeeds - AssertionError: Checkout failed: 422 {"detail":[{"type":"string_type","loc":["body","shipping_address"],"msg":"Input should be a valid string"}]}`
	outID := ExtractFromOutput(reproOut, []string{"app/main.py"})

	// Direct mechanical Match must reject.
	res := Match(inc, outID)
	if res.Matched {
		t.Fatalf("expected 422 validation error to be rejected by Match, got matched: %+v", res)
	}

	// Even if an LLM proposes corresponds=true with verbatim quotes, VerifyLLMProposal must
	// mechanically reject the contradicting 422 validation failure.
	prop := LLMCorrespondenceProposal{
		Corresponds:  true,
		ReproQuote:   "Checkout failed: 422",
		IncidentFact: "POST /checkout",
		Rationale:    "Both mention checkout failing",
	}
	vRes := VerifyLLMProposal(prop, inc, incEvidence, outID)
	if vRes.Matched {
		t.Fatalf("expected VerifyLLMProposal to mechanically reject 422 validation error, got matched: %+v", vRes)
	}
}

func TestMatch_RejectsEnvironmentalFailuresFromEval53249321468(t *testing.T) {
	// 1. checkout-api: Postgres :5432 connection refused when incident was httpx timeout/502.
	incCheckout := FailureIdentity{MessageEssence: []string{"upstream request timed out"}, HTTPStatus: 502, Ambiguous: true}
	outCheckout := ExtractFromOutput("E   OSError: Multiple exceptions: [Errno 111] Connect call failed ('127.0.0.1', 5432)", []string{"app/main.py"})
	res1 := Match(incCheckout, outCheckout)
	if res1.Matched || res1.RejectedAs != "environmental_failure" {
		t.Fatalf("expected checkout DB connect refused to be rejected as environmental_failure, got %+v", res1)
	}

	// 2. user-api: localhost:8080 connection refused when incident was tokenStore OOM / ready probe.
	incUser := FailureIdentity{HTTPStatus: 500, HTTPRoute: "GET /ready", Ambiguous: true}
	outUser := ExtractFromOutput("FAIL tests/ready_endpoint.test.js\nConnection to localhost:8080 /ready failed: ECONNREFUSED", []string{"src/server.ts"})
	res2 := Match(incUser, outUser)
	if res2.Matched || res2.RejectedAs != "environmental_failure" {
		t.Fatalf("expected user-api unstarted localhost:8080 to be rejected as environmental_failure, got %+v", res2)
	}

	// 3. notification-worker: ConnectionRefusedError when incident was gaierror DNS failure.
	incNotif := FailureIdentity{ErrorTypes: []string{"gaierror"}, MessageEssence: []string{"name or service not known"}}
	outNotif := ExtractFromOutput("FAILED tests/test_dns.py - ConnectionRefusedError: [Errno 111] Connection refused", []string{"app/tasks.py"})
	res3 := Match(incNotif, outNotif)
	if res3.Matched || res3.RejectedAs != "environmental_failure" {
		t.Fatalf("expected ConnectionRefusedError vs gaierror to be rejected as environmental_failure, got %+v", res3)
	}

	// 4. Positive test: legitimate gaierror repro when incident IS gaierror must NOT be rejected as environmental_failure.
	outNotifGood := ExtractFromOutput("FAILED tests/test_dns.py - socket.gaierror: [Errno -2] Name or service not known", []string{"app/tasks.py"})
	res4 := Match(incNotif, outNotifGood)
	if !res4.Matched {
		t.Fatalf("expected matching gaierror repro for gaierror incident to be accepted, got %+v", res4)
	}
}


func TestVerifyLLMProposal_PreservesEnvironmentalFailureLabel(t *testing.T) {
	// Even when the LLM says Corresponds=false, environmental failures must be labeled
	// environmental_failure (not unrelated_failure) so Stage 2 receives environmental feedback.
	payInc := ExtractFromIncident(core.Incident{Title: "http.error_rate_anomaly POST /charge 502"}, "", nil)
	payOut := ExtractFromOutput("charge_repro_test.go:37: connect to DB failed: ping db: dial tcp [::1]:5432: connect: connection refused", nil)
	res := VerifyLLMProposal(LLMCorrespondenceProposal{Corresponds: false, Rationale: "DB refused"}, payInc, "POST /charge 502", payOut)
	if res.RejectedAs != "environmental_failure" {
		t.Fatalf("payments-api: expected environmental_failure, got %+v", res)
	}

	recInc := ExtractFromIncident(core.Incident{Title: "ContainerCrash exit=139 SIGSEGV"}, "", nil)
	recOut := ExtractFromOutput("Unable to find executable: /work/build/test_engine", nil)
	res2 := VerifyLLMProposal(LLMCorrespondenceProposal{Corresponds: false, Rationale: "missing executable"}, recInc, "exit=139", recOut)
	if res2.RejectedAs != "environmental_failure" {
		t.Fatalf("recommendation-engine: expected environmental_failure, got %+v", res2)
	}
}
