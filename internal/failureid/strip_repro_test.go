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
