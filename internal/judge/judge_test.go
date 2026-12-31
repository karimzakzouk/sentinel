package judge_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

func setupBuggyGoRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/coupon\n\ngo 1.24\n")
	write("coupon.go", "package coupon\n\nfunc Apply(code *string) int {\n\treturn len(*code)\n}\n")
	write("coupon_test.go", "package coupon\n\nimport \"testing\"\n\nfunc TestApplyValid(t *testing.T) {\n\ts := \"SAVE10\"\n\tif Apply(&s) != 6 {\n\t\tt.Fatalf(\"want 6\")\n\t}\n}\n")

	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("add", ".")
	run("commit", "-m", "base buggy repo")
	return dir
}

func TestJudgeAntiGamingAndGenuineTierAProof(t *testing.T) {
	ctx := context.Background()
	baseDir := setupBuggyGoRepo(t)
	jdg := judge.New(sandbox.NewLocal(), nil)

	validPatch := strings.Join([]string{
		"diff --git a/coupon.go b/coupon.go",
		"--- a/coupon.go",
		"+++ b/coupon.go",
		"@@ -1,5 +1,8 @@",
		" package coupon",
		" ",
		" func Apply(code *string) int {",
		"+\tif code == nil {",
		"+\t\treturn 0",
		"+\t}",
		" \treturn len(*code)",
		" }",
		"",
	}, "\n")

	// Adversarial Case 1: Fake test that passes on unpatched base -> MUST REJECT.
	fakeRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:     "inc-fake",
		BaseRepoDir:    baseDir,
		ErrorSignature: "nil pointer dereference",
		Timeout:        30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        validPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestFake(t *testing.T) {}\n",
		},
	})
	if err != nil || fakeRes.Approved {
		t.Fatalf("expected fake passing test to be REJECTED, got %+v err=%v", fakeRes, err)
	}

	// Adversarial Case 2: Repro test uses t.Skip -> MUST REJECT.
	skipRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:  "inc-skip",
		BaseRepoDir: baseDir,
		Timeout:     30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        validPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestSkipped(t *testing.T) { t.Skip(\"cheating\") }\n",
		},
	})
	if err != nil || skipRes.Approved {
		t.Fatalf("expected skipped test to be REJECTED, got %+v err=%v", skipRes, err)
	}

	// Adversarial Case 3: Code patch tries to edit existing coupon_test.go -> MUST REJECT.
	tamperPatch := "diff --git a/coupon_test.go b/coupon_test.go\n--- a/coupon_test.go\n+++ b/coupon_test.go\n@@ -1 +1 @@\n-old\n+new\n"
	tamperRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:  "inc-tamper",
		BaseRepoDir: baseDir,
		Timeout:     30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        tamperPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestRepro(t *testing.T) { Apply(nil) }\n",
		},
	})
	if err != nil || tamperRes.Approved {
		t.Fatalf("expected existing test tampering to be REJECTED, got %+v err=%v", tamperRes, err)
	}

	// Genuine Fix Case: Base panics with "nil pointer dereference", patched passes repro + frozen TestApplyValid -> Tier A APPROVED!
	realRes, err := jdg.Evaluate(ctx, judge.EvalRequest{
		IncidentID:     "inc-real",
		BaseRepoDir:    baseDir,
		ErrorSignature: "nil pointer dereference",
		Timeout:        30 * time.Second,
		Proposal: fixagent.FixProposal{
			CodePatch:        validPatch,
			ReproTestPath:    "repro_test.go",
			ReproTestContent: "package coupon\nimport \"testing\"\nfunc TestReproNilCoupon(t *testing.T) {\n\tif Apply(nil) != 0 {\n\t\tt.Fatal(\"expected 0 for nil coupon\")\n\t}\n}\n",
		},
	})
	if err != nil || !realRes.Approved || realRes.Tier != core.TierASealedDifferential {
		t.Fatalf("expected genuine fix to be APPROVED at Tier A, got %+v err=%v", realRes, err)
	}
}
