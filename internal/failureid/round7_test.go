package failureid

import (
	"strings"
	"testing"
)

func TestMatchRejectsStandaloneConnectivityReproWithoutProjectCode(t *testing.T) {
	inc := FailureIdentity{
		ErrorTypes:     []string{"gaierror"},
		MessageEssence: []string{"name or service not known"},
		LocalizedFiles: []string{"app/tasks.py", "app/email_client.py"},
	}
	repro := OutputIdentity{
		FailureIdentity: FailureIdentity{
			ErrorTypes:     []string{"gaierror"},
			MessageEssence: []string{"temporary failure in name resolution"},
		},
		RawOutput:   "FAILED tests/test_smtp_dns_test.py::test_smtp_host_is_resolvable - socket.gaierror: [Errno -3] Temporary failure in name resolution",
		ReproSource: "import socket\ndef test_smtp_host_is_resolvable():\n    socket.getaddrinfo('smtp.marketly.svc.cluster.local', 25)\n",
	}
	res := Match(inc, repro)
	if res.Matched {
		t.Fatalf("expected standalone connectivity repro with zero project code to be rejected, got matched: %+v", res)
	}
	if res.RejectedAs != "environmental_failure" || !strings.Contains(res.Reason, "did not exercise any localized production code") {
		t.Fatalf("unexpected rejection: %+v", res)
	}
}
