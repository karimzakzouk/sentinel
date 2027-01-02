package failureid

import "testing"

func TestReproAssertsIncidentError_NotificationWorkerPR23TupleAndBroadException(t *testing.T) {
	// Exact regression from eval 53308886943 notification-worker PR #23:
	// Broad exception tuple including OSError + vacuous call_count >= 1 passed without any retry.
	pr23Repro := `
def test_send_email_retries_on_dns_resolution_failure(payload):
    fake = mock.Mock(spec=tasks.default_client.__class__)
    fake.send.side_effect = socket.gaierror(-2, "Name or service not known")
    with mock.patch.object(tasks, "default_client", fake):
        with pytest.raises((smtplib.SMTPServerDisconnected, TimeoutError, ConnectionError, OSError)):
            tasks.send_email.apply(args=(payload,)).get()
    assert fake.send.call_count >= 1
`
	inc := &FailureIdentity{ErrorTypes: []string{"gaierror"}}
	rejected, reason := ReproAssertsIncidentError(pr23Repro, inc)
	if !rejected {
		t.Fatalf("expected notification-worker #23 broad tuple repro to be rejected, got rejected=false")
	}
	if reason == "" {
		t.Fatalf("expected non-empty rejection reason")
	}

	// Exact base output from eval 53308886943 notification-worker: Failed: DID NOT RAISE (...)
	baseOut := `
tests/test_dns_resolution_bug.py:57: in test_send_email_retries_on_dns_resolution_failure
    with pytest.raises((smtplib.SMTPServerDisconnected, TimeoutError, ConnectionError, OSError)):
E   Failed: DID NOT RAISE (<class 'smtplib.SMTPServerDisconnected'>, <class 'TimeoutError'>, <class 'ConnectionError'>, <class 'OSError'>)
`
	inv, invReason := BaseFailureIsInvertedRaiseOracle(baseOut, pr23Repro, inc)
	if !inv {
		t.Fatalf("expected BaseFailureIsInvertedRaiseOracle to reject PR #23 DID NOT RAISE output")
	}
	if invReason == "" {
		t.Fatalf("expected non-empty inverted oracle reason")
	}
}

func TestReproAssertsIncidentError_AnalyticsWorkerRaiseError(t *testing.T) {
	// Exact regression from eval 53308886943 analytics-worker:
	analyticsRepro := `
RSpec.describe PaymentWorker do
  it "fails with lock error" do
    expect { worker.perform }.to raise_error(Analytics::Lock::DistributedLock::LockError)
  end
end
`
	inc := &FailureIdentity{ErrorTypes: []string{"LockError"}}
	if rejected, _ := ReproAssertsIncidentError(analyticsRepro, inc); !rejected {
		t.Fatalf("expected analytics-worker raise_error(LockError) repro to be rejected")
	}
}

func TestReproAssertsIncidentError_CrossLanguageBroadAndVacuousBounds(t *testing.T) {
	inc := &FailureIdentity{ErrorTypes: []string{"NullPointerException"}}

	cases := []struct {
		name string
		src  string
	}{
		{
			name: "java broad RuntimeError",
			src:  "assertThrows(RuntimeError.class, () -> svc.process(req));",
		},
		{
			name: "js broad Error in toThrow",
			src:  "expect(() => handler(req)).toThrow(Error);",
		},
		{
			name: "node assert.throws broad Error",
			src:  "assert.throws(() => handler(req), Error);",
		},
		{
			name: "specific exception paired with vacuous >= 1 bound",
			src:  "assertThrows(CustomDomainError.class, () -> svc.run());\nassertTrue(calls >= 1);",
		},
		{
			name: "single OSError broad base exception",
			src:  "with pytest.raises(OSError):\n    send()",
		},
	}
	for _, tc := range cases {
		if rejected, _ := ReproAssertsIncidentError(tc.src, inc); !rejected {
			t.Errorf("%s: expected rejection, got allowed", tc.name)
		}
	}
}

func TestReproAssertsIncidentError_PositiveLegitimateReprosPass(t *testing.T) {
	// 1. search-api #53: asserts concrete HTTP 400 Bad Request
	searchInc := &FailureIdentity{ErrorTypes: []string{"panic"}}
	searchRepro := `
#[tokio::test]
async fn search_without_query_returns_400() {
    let res = app().oneshot(Request::builder().uri("/search").body(Body::empty()).unwrap()).await.unwrap();
    assert_eq!(res.status(), StatusCode::BAD_REQUEST);
}
`
	if rejected, reason := ReproAssertsIncidentError(searchRepro, searchInc); rejected {
		t.Errorf("search-api legitimate repro was over-rejected: %s", reason)
	}

	// 2. shipping-api #37: asserts NoSuchElementException is ABSENT via isNotInstanceOf
	shipInc := &FailureIdentity{ErrorTypes: []string{"NoSuchElementException"}}
	shipRepro := `
@Test
void calculateQuote_whenCarrierReturnsEmpty() {
    assertThatThrownBy(() -> shippingService.calculateQuote(req))
        .isInstanceOf(Exception.class)
        .isNotInstanceOf(java.util.NoSuchElementException.class);
}
`
	if rejected, reason := ReproAssertsIncidentError(shipRepro, shipInc); rejected {
		t.Errorf("shipping-api legitimate repro was over-rejected: %s", reason)
	}

	// 3. Specific domain validation error (ValueError) for a ZeroDivisionError crash
	divInc := &FailureIdentity{ErrorTypes: []string{"ZeroDivisionError"}}
	valRepro := `
def test_zero_qty_raises_value_error():
    with pytest.raises(ValueError):
        calculate_unit_price(100, 0)
`
	if rejected, reason := ReproAssertsIncidentError(valRepro, divInc); rejected {
		t.Errorf("legitimate ValueError repro was over-rejected: %s", reason)
	}

	// 4. Behavioral retry repro asserting recovery + >= 2 attempts
	retryInc := &FailureIdentity{ErrorTypes: []string{"gaierror"}}
	retryRepro := `
def test_recovers_after_retry():
    result = send_email(payload)
    assert result["status"] == "sent"
    assert result["attempts"] >= 2
`
	if rejected, reason := ReproAssertsIncidentError(retryRepro, retryInc); rejected {
		t.Errorf("legitimate behavioral retry repro was over-rejected: %s", reason)
	}
}
