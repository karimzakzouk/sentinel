package fixpath

import (
	"context"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/llm"
)

func TestRankPassingCandidates_MajorityThenMinimality(t *testing.T) {
	patchA := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n-return r\n+return strings.ToUpper(r)\n"
	patchASameWhitespace := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -2,3 +2,3 @@\n-  return r\n+  return strings.ToUpper(r)\n"
	patchB := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,1 @@\n-x\n+y\n"

	cands := []EvaluatedCandidate{
		{Candidate: RepairCandidate{Index: 1, CodePatch: patchB}, DiffFingerprint: NormalizeDiffFingerprint(patchB), DiffLines: 2},
		{Candidate: RepairCandidate{Index: 2, CodePatch: patchA}, DiffFingerprint: NormalizeDiffFingerprint(patchA), DiffLines: 2},
		{Candidate: RepairCandidate{Index: 3, CodePatch: patchASameWhitespace}, DiffFingerprint: NormalizeDiffFingerprint(patchASameWhitespace), DiffLines: 2},
	}
	ranked := RankPassingCandidates(cands)
	if ranked[0].MajorityCount != 2 {
		t.Fatalf("expected majority-agreed patch first (count=2), got %+v", ranked[0])
	}
	if ranked[0].Candidate.Index != 2 {
		t.Fatalf("expected candidate 2 first, got %d", ranked[0].Candidate.Index)
	}
}

func TestRunRootCauseCritic_VetoAndPass(t *testing.T) {
	vetoProv := &scriptProvider{
		replies: []llm.ChatResponse{
			{Message: llm.Message{Content: "VERDICT: VETO\nREASON: Patch merely rewrites error message to satisfy test without restoring ToUpper.\n"}},
		},
	}
	vetoed, reason, err := RunRootCauseCritic(context.Background(), vetoProv, "unknown region eu", "missing ToUpper", "test", "-err\n+err2")
	if err != nil || !vetoed || !strings.Contains(reason, "rewrites error message") {
		t.Fatalf("expected veto, got vetoed=%v reason=%q err=%v", vetoed, reason, err)
	}

	passProv := &scriptProvider{
		replies: []llm.ChatResponse{
			{Message: llm.Message{Content: "VERDICT: PASS\nREASON: Restores strings.ToUpper on normalized region.\n"}},
		},
	}
	vetoed2, _, err := RunRootCauseCritic(context.Background(), passProv, "unknown region eu", "missing ToUpper", "test", "-return r\n+return strings.ToUpper(r)")
	if err != nil || vetoed2 {
		t.Fatalf("expected pass, got vetoed=%v err=%v", vetoed2, err)
	}
}
