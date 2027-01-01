package fixagent_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

type scriptedLLM struct {
	t      *testing.T
	turns  []func(req llm.ChatRequest) llm.ChatResponse
	called int
}

func (s *scriptedLLM) Chat(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	s.t.Helper()
	idx := s.called
	s.called++
	if idx >= len(s.turns) {
		s.t.Fatalf("unexpected extra LLM call %d", idx)
	}
	return s.turns[idx](req), nil
}

func initGitWorkspace(t *testing.T, files map[string]string) string {
	t.Helper()
	ws := t.TempDir()
	for rel, content := range files {
		abs := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	return ws
}

func tcJSON(id, name string, args map[string]any) llm.ToolCall {
	b, _ := json.Marshal(args)
	return llm.ToolCall{ID: id, Name: name, Arguments: string(b)}
}

func TestTwoPhase_ReproFeedbackAndStructuralTestProtection(t *testing.T) {
	ws := initGitWorkspace(t, map[string]string{
		"go.mod":              "module demo\n\ngo 1.24\n",
		"calc/calc.go":        "package calc\nfunc Div(a, b int) int {\n\treturn a / b\n}\n",
		"calc/calc_test.go":   "package calc\nimport \"testing\"\nfunc TestDiv(t *testing.T) { if Div(4, 2) != 2 { t.Fatal() } }\n",
	})

	reproRun := 0
	runner := func(_ context.Context, dir string) (fixagent.TestRunResult, error) {
		reproRun++
		srcBytes, _ := os.ReadFile(filepath.Join(dir, "calc/calc.go"))
		src := string(srcBytes)
		if strings.Contains(src, "if b == 0") {
			return fixagent.TestRunResult{ExitCode: 0, Output: "--- PASS: TestDiv\n--- PASS: TestRepro", TestCount: 2, CountOK: true}, nil
		}
		// Unpatched base commit behavior:
		reproBytes, _ := os.ReadFile(filepath.Join(dir, "calc/repro_div_test.go"))
		repro := string(reproBytes)
		switch {
		case strings.Contains(repro, "BAD_SYNTAX"):
			return fixagent.TestRunResult{ExitCode: 2, Output: "calc/repro_div_test.go:3: syntax error"}, nil
		case strings.Contains(repro, "Div(6, 2)"):
			return fixagent.TestRunResult{ExitCode: 0, Output: "--- PASS: TestDiv\n--- PASS: TestRepro", TestCount: 2, CountOK: true}, nil
		default:
			return fixagent.TestRunResult{ExitCode: 1, Output: "panic: runtime error: integer divide by zero"}, nil
		}
	}

	prov := &scriptedLLM{
		t: t,
		turns: []func(llm.ChatRequest) llm.ChatResponse{
			// Phase 1 turn 1: verify evidence context includes implicated file & existing test, try overwriting existing test file.
			func(req llm.ChatRequest) llm.ChatResponse {
				userMsg := req.Messages[1].Content
				if !strings.Contains(userMsg, "calc/calc.go") || !strings.Contains(userMsg, "calc/calc_test.go") {
					t.Fatalf("expected evidence context to include calc/calc.go and calc/calc_test.go, got:\n%s", userMsg)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("r1", "submit_repro_test", map[string]any{"repro_test_path": "calc/calc_test.go", "content": "package calc"}),
				}}}
			},
			// Phase 1 turn 2: receives refusal for existing test file, submits compile-failing repro.
			func(req llm.ChatRequest) llm.ChatResponse {
				last := req.Messages[len(req.Messages)-1].Content
				if !strings.Contains(last, "existing repository file") {
					t.Fatalf("expected existing file refusal, got: %s", last)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("r2", "submit_repro_test", map[string]any{"repro_test_path": "calc/repro_div_test.go", "content": "BAD_SYNTAX"}),
				}}}
			},
			// Phase 1 turn 3: receives compile error, submits repro that passes on base.
			func(req llm.ChatRequest) llm.ChatResponse {
				last := req.Messages[len(req.Messages)-1].Content
				if !strings.Contains(last, "syntax error") {
					t.Fatalf("expected compiler error feedback, got: %s", last)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("r3", "submit_repro_test", map[string]any{"repro_test_path": "calc/repro_div_test.go", "content": "package calc\nfunc TestRepro() { Div(6, 2) }"}),
				}}}
			},
			// Phase 1 turn 4: receives PASSED-on-base feedback, submits real failing repro.
			func(req llm.ChatRequest) llm.ChatResponse {
				last := req.Messages[len(req.Messages)-1].Content
				if !strings.Contains(last, "PASSED (exit 0)") {
					t.Fatalf("expected PASSED-on-base feedback, got: %s", last)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("r4", "submit_repro_test", map[string]any{"repro_test_path": "calc/repro_div_test.go", "content": "package calc\nfunc TestRepro() { Div(6, 0) }"}),
				}}}
			},
			// Phase 2 turn 1: tries to edit frozen existing test file AND frozen repro file (both must be refused).
			func(req llm.ChatRequest) llm.ChatResponse {
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("f1", "edit_file", map[string]any{"path": "calc/calc_test.go", "old_string": "Div(4, 2)", "new_string": "2"}),
					tcJSON("f2", "edit_file", map[string]any{"path": "calc/repro_div_test.go", "old_string": "Div(6, 0)", "new_string": "Div(6, 2)"}),
				}}}
			},
			// Phase 2 turn 2: verifies both were refused, tries mismatched edit_file to check numbered-line feedback.
			func(req llm.ChatRequest) llm.ChatResponse {
				m1 := req.Messages[len(req.Messages)-2].Content
				m2 := req.Messages[len(req.Messages)-1].Content
				if !strings.Contains(m1, "cannot modify frozen test file") || !strings.Contains(m2, "cannot modify frozen test file") {
					t.Fatalf("expected structural refusal for frozen tests, got:\n%s\n%s", m1, m2)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("f3", "edit_file", map[string]any{"path": "calc/calc.go", "old_string": "NONEXISTENT_LINE", "new_string": "x"}),
				}}}
			},
			// Phase 2 turn 3: verifies numbered current content returned, uses replace_lines + submit_fix.
			func(req llm.ChatRequest) llm.ChatResponse {
				last := req.Messages[len(req.Messages)-1].Content
				if !strings.Contains(last, "Current content of calc/calc.go") || !strings.Contains(last, "3 | ") {
					t.Fatalf("expected numbered file content on edit failure, got:\n%s", last)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					tcJSON("f4", "replace_lines", map[string]any{"path": "calc/calc.go", "start_line": 3, "end_line": 3, "new_content": "\tif b == 0 { return 0 }\n\treturn a / b"}),
					tcJSON("f5", "submit_fix", map[string]any{"summary": "guard divide by zero"}),
				}}}
			},
		},
	}

	ag := fixagent.New(prov, nil, 14)
	prop, err := ag.ProposeFix(context.Background(), fixagent.FixRequest{
		IncidentID:        "inc-div0",
		WorkspaceDir:      ws,
		RootCauseDefect:   "integer divide by zero in calc.Div",
		ErrorLogs:         "panic: runtime error: integer divide by zero\ngoroutine 1:\ncalc/calc.go:3",
		ErrorSignature:    "runtime error: integer divide by zero",
		TestCommand:       []string{"go", "test", "-v", "./..."},
		BaselineTestCount: 1,
		FrozenTestFiles:   map[string]bool{"calc/calc_test.go": true},
		TestRunner:        runner,
	})
	if err != nil {
		t.Fatalf("ProposeFix failed: %v", err)
	}
	if prop.ReproTestPath != "calc/repro_div_test.go" {
		t.Fatalf("unexpected repro path: %q", prop.ReproTestPath)
	}
	if !strings.Contains(prop.CodePatch, "if b == 0") {
		t.Fatalf("unexpected code patch:\n%s", prop.CodePatch)
	}
}
