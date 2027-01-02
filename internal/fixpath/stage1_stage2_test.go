package fixpath

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

type scriptProvider struct {
	replies []llm.ChatResponse
	errs    []error
	idx     int
}

func (s *scriptProvider) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	if s.idx < len(s.errs) && s.errs[s.idx] != nil {
		err := s.errs[s.idx]
		s.idx++
		return llm.ChatResponse{}, err
	}
	if s.idx >= len(s.replies) {
		return llm.ChatResponse{}, nil
	}
	r := s.replies[s.idx]
	s.idx++
	return r, nil
}

func TestStage1_LocalizeToolAndPlainTextFallback(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "handler.go"), []byte("package app\nfunc Handle(r string) string { return Normalize(r) }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "region.go"), []byte("package app\nfunc Normalize(r string) string { return r }\n"), 0o644)

	rm, err := codemap.Build(dir)
	if err != nil {
		t.Fatal(err)
	}

	prov := &scriptProvider{
		replies: []llm.ChatResponse{
			{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "1", Name: "find_callees", Arguments: `{"symbol":"Handle","file":"handler.go"}`}}}},
			{Message: llm.Message{ToolCalls: []llm.ToolCall{{ID: "2", Name: "submit_localization", Arguments: `{"root_cause_hypothesis":"Normalize drops uppercase","locations":[{"file":"region.go","symbol":"Normalize","rationale":"missing ToUpper"}]}`}}}},
		},
	}
	res, err := Localize(context.Background(), prov, LocalizationRequest{
		RepoMap: rm,
		FailureIdentity: failureid.FailureIdentity{
			ProjectFrames: []failureid.StackFrame{{File: "handler.go", Line: 2, ProjectOwned: true}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Locations) == 0 || res.Locations[0].File != "region.go" {
		t.Fatalf("expected region.go localized, got %+v", res)
	}

	provPT := &scriptProvider{
		replies: []llm.ChatResponse{
			{Message: llm.Message{Content: "HYPOTHESIS: Normalize returns lowercase\nFILE: region.go SYMBOL: Normalize RATIONALE: missing strings.ToUpper\n"}},
		},
	}
	resPT, err := Localize(context.Background(), provPT, LocalizationRequest{RepoMap: rm})
	if err != nil {
		t.Fatal(err)
	}
	if len(resPT.Locations) == 0 || resPT.Locations[0].File != "region.go" {
		t.Fatalf("expected plain-text fallback to localize region.go, got %+v", resPT)
	}
}

func TestStage2_RejectsErrorAssertingAndUncompiledRepro(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "app.py"), []byte("def calc(x):\n    return 10 / x\n"), 0o644)
	rm, _ := codemap.Build(dir)

	prov := &scriptProvider{
		replies: []llm.ChatResponse{
			{Message: llm.Message{Content: "PATH: test_repro.py\n```python\nimport pytest\nfrom app import calc\ndef test_zero():\n    with pytest.raises(ZeroDivisionError):\n        calc(0)\n```\n"}},
			{Message: llm.Message{Content: "PATH: test_repro.py\n```python\nfrom app import calc\ndef test_zero():\n    assert calc(0) == 0\n```\n"}},
		},
	}
	runs := 0
	art, reason, err := GenerateIsolatedRepro(context.Background(), prov, ReproStageRequest{
		WorkspaceDir:      dir,
		RepoMap:           rm,
		Localization:      LocalizationResult{Locations: []CandidateLocation{{File: "app.py"}}, RootCauseHypothesis: "div by zero"},
		TestCommand:       []string{"pytest"},
		BaselineTestCount: 1,
		MaxAttempts:       3,
		TestRunner: func(_ context.Context, _ string) (fixagent.TestRunResult, error) {
			runs++
			if runs == 1 {
				// Attempt 1 fails on base ONLY with DID NOT RAISE -> rejected behaviorally from output.
				return fixagent.TestRunResult{ExitCode: 1, Output: "E   Failed: DID NOT RAISE <class 'ZeroDivisionError'>", TestCount: 2, CountOK: true}, nil
			}
			return fixagent.TestRunResult{ExitCode: 1, Output: "ZeroDivisionError: division by zero\nFile \"app.py\", line 2", TestCount: 2, CountOK: true}, nil
		},
		CorrespondenceCheck: func(_ context.Context, out string) failureid.CorrespondenceResult {
			if strings.Contains(out, "ZeroDivisionError") {
				return failureid.CorrespondenceResult{Matched: true}
			}
			return failureid.CorrespondenceResult{Matched: false, Reason: "no match"}
		},
	})
	if err != nil || art == nil {
		t.Fatalf("expected accepted repro on attempt 2, got art=%+v reason=%q err=%v", art, reason, err)
	}
	if runs != 2 {
		t.Fatalf("expected attempt 1 (DID NOT RAISE output) to be rejected behaviorally and attempt 2 accepted; got %d sandbox runs", runs)
	}
}
