package failureid

import (
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestRustPanicMatchesDifferentTestThread(t *testing.T) {
	repoFiles := []string{"Cargo.toml", "src/main.rs", "src/handlers.rs"}
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:    core.SignalLogError,
			Message: "thread 'tokio-rt-worker' panicked at src/handlers.rs:21:34:",
			Labels:  map[string]string{"template": "thread 'tokio-rt-worker' panicked at src/handlers.rs:<NUM>:<NUM>:"},
		}},
	}
	rawLogs := "thread 'tokio-rt-worker' panicked at src/handlers.rs:21:34:\ncalled Option::unwrap() on a None value\n"
	id := ExtractFromIncident(inc, rawLogs, repoFiles)

	reproOut := "running 1 test\ntest tests::missing_q_param ... FAILED\n\nfailures:\n\n---- tests::missing_q_param stdout ----\nthread 'tests::missing_q_param' panicked at src/handlers.rs:21:34:\ncalled Option::unwrap() on a None value\n"
	res := Match(id, ExtractFromOutput(reproOut, repoFiles))
	if !res.Matched {
		t.Fatalf("expected Rust panic repro to match, got rejected: %+v (incident=%+v)", res, id)
	}

	// Negative: unrelated assertion failure in a test file must be rejected.
	unrelated := "running 1 test\ntest tests::missing_q_param ... FAILED\nthread 'tests::missing_q_param' panicked at tests/repro.rs:10:5:\nassertion left == right failed\n  left: 200\n right: 400\n"
	neg := Match(id, ExtractFromOutput(unrelated, repoFiles))
	if neg.Matched {
		t.Fatalf("expected unrelated Rust assertion failure to be rejected, got: %+v", neg)
	}

	// Negative: rustc compile error must be rejected.
	compileErr := "error[E0433]: failed to resolve: use of undeclared crate or module search_api\n --> tests/repro.rs:1:5\n"
	comp := Match(id, ExtractFromOutput(compileErr, repoFiles))
	if comp.Matched || comp.RejectedAs != "compile_or_setup_error" {
		t.Fatalf("expected compile error rejection, got: %+v", comp)
	}
}

func TestJavaNoSuchElementAfterWarnSelectsCausalException(t *testing.T) {
	repoFiles := []string{
		"pom.xml",
		"src/main/java/com/marketly/shipping/client/CarrierClient.java",
		"src/main/java/com/marketly/shipping/service/ShippingService.java",
	}
	inc := core.Incident{
		Signals: []core.Signal{
			{
				Kind:    core.SignalLogError,
				Message: `2027-01-01T18:00:58.645Z  WARN 1 --- [shipping-api] [nio-8080-exec-2] c.m.shipping.client.CarrierClient        : carrier quote call failed for 94105 -> 10001: I/O error on POST request for "https://api.example-carrier.com/v1/quote": api.example-carrier.com`,
				Labels:  map[string]string{"template": `<TS> WARN <NUM> --- [shipping-api] <*> c.m.shipping.client.CarrierClient : carrier quote call failed for <NUM> -> <NUM>: I/O error on POST request for "https://api.example-carrier.com/v1/quote": api.example-carrier.com`},
			},
			{
				Kind:    core.SignalLogError,
				Message: `2027-01-01T18:06:56.923Z ERROR 1 --- [shipping-api] [nio-8080-exec-1] o.a.c.c.C.[.[.[/].[dispatcherServlet]    : Servlet.service() for servlet [dispatcherServlet] in context with path [] threw exception [Request processing failed: java.util.NoSuchElementException: No value present] with root cause`,
				Labels:  map[string]string{"template": `<TS> ERROR <NUM> --- [shipping-api] <*> o.a.c.c.C.[.[.[/].[dispatcherServlet] : Servlet.service() for servlet [dispatcherServlet] in context with path [] threw exception [Request processing failed: java.util.NoSuchElementException: No value present] with root cause`},
			},
		},
	}
	rawLogs := inc.Signals[0].Message + "\n" + inc.Signals[1].Message + "\n\tat com.marketly.shipping.service.ShippingService.calculateQuote(ShippingService.java:42)\n"
	id := ExtractFromIncident(inc, rawLogs, repoFiles)

	reproOut := "[ERROR] Tests run: 1, Failures: 0, Errors: 1, Skipped: 0\njava.util.NoSuchElementException: No value present\n\tat java.base/java.util.Optional.get(Optional.java:143)\n\tat com.marketly.shipping.service.ShippingService.calculateQuote(ShippingService.java:42)\n"
	res := Match(id, ExtractFromOutput(reproOut, repoFiles))
	if !res.Matched {
		t.Fatalf("expected Java NoSuchElementException repro to match, got: %+v (incident=%+v)", res, id)
	}

	// Negative: NullPointerException is a different exception type and must be rejected.
	wrongEx := "[ERROR] Tests run: 1, Failures: 0, Errors: 1\njava.lang.NullPointerException: Cannot invoke Object.toString() because x is null\n\tat com.marketly.shipping.service.ShippingServiceTest.testBad(ShippingServiceTest.java:12)\n"
	neg := Match(id, ExtractFromOutput(wrongEx, repoFiles))
	if neg.Matched {
		t.Fatalf("expected wrong Java exception to be rejected, got: %+v", neg)
	}

	// Negative: Maven compilation error must be rejected.
	mvnComp := "[ERROR] COMPILATION ERROR :\n[ERROR] /src/test/java/ReproTest.java:[10,12] cannot find symbol\n"
	comp := Match(id, ExtractFromOutput(mvnComp, repoFiles))
	if comp.Matched || comp.RejectedAs != "compile_or_setup_error" {
		t.Fatalf("expected Maven compile error rejection, got: %+v", comp)
	}
}

func TestPythonTimeoutMatchesReadTimeoutAndRejectsUnrelated(t *testing.T) {
	repoFiles := []string{"app/clients.py", "app/main.py"}
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:    core.SignalLogError,
			Message: "2027-01-01 18:00:55 [error    ] checkout failed                customer=test@example.com error=timed out",
			Labels:  map[string]string{"template": "<TS> [error ] checkout failed customer=test@example.com error=timed out"},
		}},
	}
	id := ExtractFromIncident(inc, inc.Signals[0].Message, repoFiles)

	reproOut := "FAILED tests/test_repro_timeout.py::test_slow_inventory_timeout - httpx.ReadTimeout: timed out\n"
	res := Match(id, ExtractFromOutput(reproOut, repoFiles))
	if !res.Matched {
		t.Fatalf("expected Python timeout repro to match, got: %+v (incident=%+v)", res, id)
	}

	// Negative: unrelated assertion error.
	unrelated := "FAILED tests/test_repro_timeout.py::test_checkout - AssertionError: assert 404 == 200\n"
	neg := Match(id, ExtractFromOutput(unrelated, repoFiles))
	if neg.Matched {
		t.Fatalf("expected unrelated Python AssertionError to be rejected, got: %+v", neg)
	}

	// Negative: ModuleNotFoundError during pytest collection.
	impErr := "ERROR collecting tests/test_repro_timeout.py\nModuleNotFoundError: No module named 'nonexistent'\n"
	comp := Match(id, ExtractFromOutput(impErr, repoFiles))
	if comp.Matched || comp.RejectedAs != "compile_or_setup_error" {
		t.Fatalf("expected ModuleNotFoundError rejection, got: %+v", comp)
	}
}

func TestGoEBPF502MatchesChargeTestAndRejectsBuildError(t *testing.T) {
	repoFiles := []string{"go.mod", "internal/handler/charge.go"}
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:    core.SignalMetricSample,
			Message: "eBPF http server error rate 100.0% (7/7 reqs, 1.3 req/s) since observation started (no healthy baseline established) (top status 502 on POST /charge)",
			Labels:  map[string]string{"status_code": "502", "method": "POST", "route": "/charge"},
		}},
	}
	id := ExtractFromIncident(inc, "", repoFiles)

	reproOut := "--- FAIL: TestChargeRetryReturns502 (0.01s)\n    repro_charge_test.go:34: POST /charge returned status 502, expected 200\nFAIL\tgithub.com/marketly-org/payments-api/internal/handler\t0.02s\n"
	res := Match(id, ExtractFromOutput(reproOut, repoFiles))
	if !res.Matched {
		t.Fatalf("expected Go 502 repro to match eBPF incident, got: %+v (incident=%+v)", res, id)
	}

	// Negative: Go compile failure must be rejected.
	buildErr := "# github.com/marketly-org/payments-api/internal/handler [github.com/marketly-org/payments-api/internal/handler.test]\ninternal/handler/repro_charge_test.go:12:5: undefined: NewFakeStripe\nFAIL\tgithub.com/marketly-org/payments-api/internal/handler [build failed]\n"
	comp := Match(id, ExtractFromOutput(buildErr, repoFiles))
	if comp.Matched || comp.RejectedAs != "compile_or_setup_error" {
		t.Fatalf("expected Go build error rejection, got: %+v", comp)
	}

	// Negative: unrelated test failure with no 502 or /charge.
	unrelated := "--- FAIL: TestHealth (0.00s)\n    repro_test.go:10: expected true, got false\nFAIL\n"
	neg := Match(id, ExtractFromOutput(unrelated, repoFiles))
	if neg.Matched {
		t.Fatalf("expected unrelated Go test failure to be rejected, got: %+v", neg)
	}
}

func TestVerifyLLMProposalRequiresGroundedEvidence(t *testing.T) {
	repro := ExtractFromOutput("--- FAIL: TestX (0.01s)\n    charge_test.go:22: stripe rate_limited 429 causing 502\nFAIL\n", nil)
	incEvidence := "eBPF http server error rate 100.0% (top status 502 on POST /charge)"

	ok := VerifyLLMProposal(LLMCorrespondenceProposal{
		Corresponds:  true,
		ReproQuote:   "stripe rate_limited 429 causing 502",
		IncidentFact: "status 502",
		Rationale:    "repro reproduces the 502 returned by POST /charge",
	}, FailureIdentity{Ambiguous: true}, incEvidence, repro)
	if !ok.Matched {
		t.Fatalf("expected grounded proposal to pass, got: %+v", ok)
	}

	hallucinated := VerifyLLMProposal(LLMCorrespondenceProposal{
		Corresponds:  true,
		ReproQuote:   "not actually in the output at all",
		IncidentFact: "status 502",
		Rationale:    "hallucinated",
	}, FailureIdentity{Ambiguous: true}, incEvidence, repro)
	if hallucinated.Matched {
		t.Fatalf("expected ungrounded quote to be rejected, got: %+v", hallucinated)
	}
}

func TestGoPanicWithoutLogFrameMatchesProjectPanicAndRejectsTestFuncName(t *testing.T) {
	repoFiles := []string{"go.mod", "checkout/checkout.go", "checkout/checkout_test.go"}
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:    core.SignalLogError,
			Message: "http: panic serving 10.0.0.1:12345",
		}},
	}
	id := ExtractFromIncident(inc, "", repoFiles)
	if !id.Ambiguous {
		t.Fatalf("bare panic without frame/family/essence should be Ambiguous, got: %+v", id)
	}

	reproOut := "--- FAIL: TestApplyDiscountWithUnknownCouponCausesPanic (0.00s)\npanic: runtime error: invalid memory address or nil pointer dereference [recovered]\n[signal SIGSEGV: segmentation violation]\n\tcheckout/checkout.go:27 +0x40\n"
	outID := ExtractFromOutput(reproOut, repoFiles)
	for _, et := range outID.ErrorTypes {
		if et == "TestApplyDiscountWithUnknownCouponCausesPanic" {
			t.Fatalf("test function name should never be extracted as ErrorType: %+v", outID.ErrorTypes)
		}
	}
	res := Match(id, outID)
	if !res.Matched {
		t.Fatalf("expected Go project-frame panic repro to match bare panic incident, got: %+v", res)
	}
}

func TestLiveFixGoGoroutineStackAndSetupErrorRejection(t *testing.T) {
	repoFiles := []string{"go.mod", "main.go", "checkout/checkout.go", "checkout/checkout_test.go"}
	inc := core.Incident{
		Signals: []core.Signal{{
			Kind:    core.SignalLogError,
			Message: "http: panic serving 10.0.0.1:44321: runtime error: invalid memory address or nil pointer dereference",
		}},
	}
	rawLogs := "http: panic serving 10.0.0.1:44321: runtime error: invalid memory address or nil pointer dereference\ngoroutine 12 [running]:\nmain.handleCheckout(...)\n\t/app/main.go:40\ncheckout.ApplyDiscount(...)\n\t/app/checkout/checkout.go:27\n"
	id := ExtractFromIncident(inc, rawLogs, repoFiles)

	reproOut := "--- FAIL: TestApplyDiscount (0.00s)\npanic: runtime error: invalid memory address or nil pointer dereference [recovered]\n\t/work/checkout/checkout.go:27 +0x40\n"
	res := Match(id, ExtractFromOutput(reproOut, repoFiles))
	if !res.Matched {
		t.Fatalf("expected Go goroutine panic repro to match, got: %+v (incident=%+v)", res, id)
	}

	// Negative: sandbox missing binary or dependency download timeout must be rejected as compile_or_setup_error.
	for _, broken := range []string{
		"--: 1: exec: pytest: not found",
		"go: downloading github.com/google/uuid v1.6.0\ninternal/handler/charge.go:12:2: lookup proxy.golang.org: i/o timeout",
		"[FATAL] Non-resolvable parent POM for com.marketly:shipping-api",
	} {
		outID := ExtractFromOutput(broken, repoFiles)
		r := Match(id, outID)
		if r.Matched || (r.RejectedAs != "compile_or_setup_error" && r.RejectedAs != "not_executed") {
			t.Fatalf("expected setup/download/not-executed error to be rejected as compile_or_setup_error or not_executed, got %+v for %q", r, broken)
		}
	}
}
