package failureid

import "testing"

func TestMatchClassifiesMissingExecutableAsNotExecuted(t *testing.T) {
	inc := FailureIdentity{
		Families:   []string{"runtime_error"},
		ErrorTypes: []string{"TypeError"},
	}
	for _, out := range []string{
		`exec: "npm test": executable file not found in $PATH`,
		`sh: 1: pytest tests/ -v: not found`,
		`bash: cargo: command not found`,
	} {
		repro := ExtractFromOutput(out, nil)
		res := Match(inc, repro)
		if res.Matched {
			t.Fatalf("expected mismatch for %q", out)
		}
		if res.RejectedAs != "not_executed" {
			t.Fatalf("expected RejectedAs=not_executed for %q, got %q (reason=%s)", out, res.RejectedAs, res.Reason)
		}
	}
}
