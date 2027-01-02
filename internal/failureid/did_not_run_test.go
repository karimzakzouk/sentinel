package failureid

import "testing"

func TestDidNotRunClassification(t *testing.T) {
	rust := "error[E0433]: failed to resolve: use of undeclared crate or module " + `foo` + "\nerror: could not compile " + `search-api`
	java := "[ERROR] COMPILATION ERROR : \n[ERROR] /work/src/test/java/X.java:[21,1] duplicate class: X\n[INFO] BUILD FAILURE"
	rspec := "bundler: failed to load command: rspec (/usr/local/bundle/bin/rspec)\ncan't find executable rspec for gem rspec-core. rspec-core is not currently included in the bundle"
	gobuild := "FAIL\tgithub.com/marketly-org/payments-api/internal/handler [build failed]\ninternal/handler/charge_repro_test.go:5:2: imported and not used"
	for name, out := range map[string]string{"rust": rust, "java": java, "go": gobuild} {
		if id := ExtractFromOutput(out, nil); !id.IsCompileOrSetupError {
			t.Errorf("%s compile error not detected", name)
		}
	}
	if ok, _ := DetectNotExecutedFailure(rspec); !ok {
		t.Errorf("rspec missing from bundle not detected as not executed")
	}
	if inv, _ := BaseFailureIsInvertedOracle(rust); inv {
		t.Errorf("rust compile error must not be an inverted oracle under the phrase list")
	}
}
