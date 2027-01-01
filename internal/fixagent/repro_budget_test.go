package fixagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type stubBudgetProvider struct {
	calls        int
	sawNudge     bool
	sawSourceCtx bool
}

func (s *stubBudgetProvider) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	s.calls++
	for _, m := range req.Messages {
		if strings.Contains(m.Content, "BUDGET NOTICE:") {
			s.sawNudge = true
		}
		if strings.Contains(m.Content, "charge.go") && strings.Contains(m.Content, "func Charge") {
			s.sawSourceCtx = true
		}
	}
	if !s.sawNudge {
		return llm.ChatResponse{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID:        "tc-read",
					Name:      "read_file",
					Arguments: `{"path":"internal/handler/charge.go"}`,
				}},
			},
		}, nil
	}
	return llm.ChatResponse{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			ToolCalls: []llm.ToolCall{{
				ID:        "tc-sub",
				Name:      "submit_repro_test",
				Arguments: `{"repro_test_path":"internal/handler/charge_repro_test.go","content":"package handler\nimport \"testing\"\nfunc TestCharge(t *testing.T){ t.Fatal(\"status 502\") }\n"}`,
			}},
		},
	}, nil
}

func TestReproBudgetNudgeFallbackContextAndEvidencePersistence(t *testing.T) {
	ws := t.TempDir()
	handlerDir := filepath.Join(ws, "internal", "handler")
	if err := os.MkdirAll(handlerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(handlerDir, "charge.go"), []byte("package handler\nfunc Charge() int { return 502 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prov := &stubBudgetProvider{}
	agent := New(prov, nil, 8)

	var recorded []core.ReproAttemptRecord
	req := FixRequest{
		IncidentID:      "inc-test-nudge",
		WorkspaceDir:    ws,
		RootCauseDefect: "502 on POST /charge",
		ErrorLogs:       "",
		TestCommand:     []string{"go", "test", "./..."},
		SandboxImage:    "golang:1.22",
		Attempt:         1,
		OnReproAttempt: func(rec core.ReproAttemptRecord) {
			recorded = append(recorded, rec)
		},
		CorrespondenceCheck: func(_ context.Context, out string) failureid.CorrespondenceResult {
			return failureid.CorrespondenceResult{
				Matched:      true,
				Confidence:   "medium",
				MatchedFacts: []string{"http_status:502"},
				Reason:       "matched 502",
			}
		},
		TestRunner: func(_ context.Context, _ string) (TestRunResult, error) {
			return TestRunResult{ExitCode: 1, Output: "--- FAIL: TestCharge\nstatus 502\n"}, nil
		},
	}

	ev := buildEvidenceContext(ws, req)
	repro, err := agent.runReproPhase(context.Background(), ws, req, ev, 4)
	if err != nil {
		t.Fatalf("runReproPhase failed: %v", err)
	}
	if !prov.sawSourceCtx {
		t.Fatalf("expected fallback source file charge.go to be inlined in evidence context")
	}
	if !prov.sawNudge {
		t.Fatalf("expected BUDGET NOTICE nudge before maxSteps exhausted")
	}
	if repro.Path != "internal/handler/charge_repro_test.go" {
		t.Fatalf("unexpected repro path: %q", repro.Path)
	}
	if len(recorded) != 1 || !recorded[0].Accepted || recorded[0].ExitCode != 1 || len(recorded[0].Command) != 3 || !strings.Contains(recorded[0].TestSource, "TestCharge") {
		t.Fatalf("unexpected persisted repro attempt record: %+v", recorded)
	}
}
