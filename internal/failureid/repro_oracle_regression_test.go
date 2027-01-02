package failureid

import "testing"

func TestBehavioralOracle_NotificationWorkerPR23(t *testing.T) {
	inc := FailureIdentity{
		ErrorTypes:     []string{"gaierror"},
		MessageEssence: []string{"send_email.failed", "name or service not known"},
	}

	// 1a. Exact base output from eval 53308886943 notification-worker PR #23:
	// Base failed ONLY with DID NOT RAISE -> output-based inverted oracle rejects it without any source regex.
	baseOut := `
tests/test_dns_resolution_bug.py:57: in test_send_email_retries_on_dns_resolution_failure
    with pytest.raises((smtplib.SMTPServerDisconnected, TimeoutError, ConnectionError, OSError)):
E   Failed: DID NOT RAISE (<class 'smtplib.SMTPServerDisconnected'>, <class 'TimeoutError'>, <class 'ConnectionError'>, <class 'OSError'>)
------------------------------ Captured log call -------------------------------
ERROR    app.tasks:tasks.py:68 send_email.failed id=notif_001 err=gaierror: [Errno -2] Name or service not known
`
	if inv, reason := BaseFailureIsInvertedOracle(baseOut); !inv || reason == "" {
		t.Fatalf("expected BaseFailureIsInvertedOracle to reject PR #23 DID NOT RAISE output, got inv=%v reason=%q", inv, reason)
	}

	// 1b. Differential output check: if patched build exits 0 while STILL emitting the incident's
	// observed bad outcome (ERROR send_email.failed ... gaierror), reject the patch.
	patchedStillBad := `
tests/test_dns_resolution_bug.py::test_send_email_retries PASSED
ERROR    app.tasks:tasks.py:68 send_email.failed id=notif_001 err=gaierror: [Errno -2] Name or service not known
1 passed in 0.12s
`
	if stillBad, reason := PatchedOutputStillExhibitsIncident(inc, baseOut, patchedStillBad); !stillBad || reason == "" {
		t.Fatalf("expected PatchedOutputStillExhibitsIncident to reject patch that still logs incident symptom")
	}

	// 1c. Legitimate fix: patched output succeeds with no incident error/fatal log -> allowed.
	patchedClean := `
tests/test_dns_resolution_bug.py::test_send_email_retries PASSED
INFO     app.tasks:tasks.py:72 send_email.sent id=notif_001 attempts=2
1 passed in 0.12s
`
	if stillBad, reason := PatchedOutputStillExhibitsIncident(inc, baseOut, patchedClean); stillBad {
		t.Fatalf("legitimate clean patched output was over-rejected: %s", reason)
	}
}

func TestBehavioralOracle_AnalyticsWorkerInvertedOutput(t *testing.T) {
	// RSpec inverted oracle output when nothing was raised on base.
	rspecOut := `
Failures:
  1) PaymentWorker fails with lock error
     Failure/Error: expect { worker.perform }.to raise_error(Analytics::Lock::DistributedLock::LockError)
       expected Analytics::Lock::DistributedLock::LockError but nothing was raised
`
	if inv, _ := BaseFailureIsInvertedOracle(rspecOut); !inv {
		t.Fatalf("expected BaseFailureIsInvertedOracle to reject RSpec 'nothing was raised' output")
	}

	// Jest and JUnit language-neutral output checks.
	if inv, _ := BaseFailureIsInvertedOracle("expect(received).toThrow()\nReceived function did not throw"); !inv {
		t.Fatalf("expected BaseFailureIsInvertedOracle to reject Jest 'did not throw'")
	}
	if inv, _ := BaseFailureIsInvertedOracle("AssertionFailedError: Expected java.lang.RuntimeException to be thrown, but nothing was thrown."); !inv {
		t.Fatalf("expected BaseFailureIsInvertedOracle to reject JUnit 'nothing was thrown'")
	}
}

func TestBehavioralOracle_ShippingAndSearchLegitimateFixesPass(t *testing.T) {
	// shipping-api #37: base throws NoSuchElementException (NOT "nothing was thrown");
	// patched throws clean BadRequestException (no NoSuchElementException in patched output).
	shipInc := FailureIdentity{ErrorTypes: []string{"NoSuchElementException"}}
	shipBase := "java.util.NoSuchElementException: No value present\n\tat com.marketly.shipping.service.ShippingService.calculateQuote(ShippingService.java:28)"
	shipPatched := "[INFO] Tests run: 12, Failures: 0, Errors: 0, Skipped: 0\n[INFO] BUILD SUCCESS"

	if inv, reason := BaseFailureIsInvertedOracle(shipBase); inv {
		t.Errorf("shipping-api base output was over-rejected: %s", reason)
	}
	if stillBad, reason := PatchedOutputStillExhibitsIncident(shipInc, shipBase, shipPatched); stillBad {
		t.Errorf("shipping-api clean patched output was over-rejected: %s", reason)
	}

	// search-api #53: base panics on unwrap(); patched returns HTTP 400 cleanly.
	searchInc := FailureIdentity{MessageEssence: []string{"called Option::unwrap() on a None value"}}
	searchBase := "thread 'tokio-rt-worker' panicked at src/handlers.rs:18:32:\ncalled Option::unwrap() on a None value"
	searchPatched := "test search_missing_q::search_without_query_returns_400 ... ok\ntest result: ok. 4 passed; 0 failed;"

	if inv, reason := BaseFailureIsInvertedOracle(searchBase); inv {
		t.Errorf("search-api base output was over-rejected: %s", reason)
	}
	if stillBad, reason := PatchedOutputStillExhibitsIncident(searchInc, searchBase, searchPatched); stillBad {
		t.Errorf("search-api clean patched output was over-rejected: %s", reason)
	}
}
