package failureid

import (
	"testing"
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
