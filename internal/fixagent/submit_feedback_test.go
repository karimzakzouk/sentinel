package fixagent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

func TestFixAgent_RejectedSubmitFixReturnsExactErrorAndModelCorrects(t *testing.T) {
	for _, batched := range []bool{false, true} {
		t.Run(fmt.Sprintf("batched_with_later_tool_calls=%v", batched), func(t *testing.T) {
			ws := t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", ws}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git("init")
			git("config", "user.email", "test@example.com")
			git("config", "user.name", "Test")
			if err := os.MkdirAll(filepath.Join(ws, "checkout"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, "checkout", "checkout.go"), []byte("package checkout\nfunc Apply(c *string) int { return len(*c) }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			git("add", ".")
			git("commit", "-m", "initial")

			call := func(id, name string, args map[string]string) llm.ToolCall {
				b, _ := json.Marshal(args)
				return llm.ToolCall{ID: id, Name: name, Arguments: string(b)}
			}
			const repro = "checkout/checkout_repro_test.go"
			_, readErr := os.ReadFile(filepath.Join(ws, repro))
			if readErr == nil {
				t.Fatal("reproduction test unexpectedly exists")
			}
			want := fmt.Sprintf("error: submit_fix validation failed: repro_test_path %q does not exist: %v", repro, readErr)
			reproContent := "package checkout\nimport \"testing\"\nfunc TestNil(t *testing.T){ if Apply(nil) != 0 { t.Fatal() } }\n"

			turn := 0
			prov := &funcProvider{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
				turn++
				var calls []llm.ToolCall
				switch turn {
				case 1:
					calls = []llm.ToolCall{
						call("edit", "edit_file", map[string]string{"path": "checkout/checkout.go", "old_string": "return len(*c)", "new_string": "if c == nil { return 0 }; return len(*c)"}),
						call("submit-missing", "submit_fix", map[string]string{"summary": "guard nil", "repro_test_path": repro}),
					}
					if batched {
						// Push the rejection outside the recent-message window before the model sees it.
						for i := 0; i < 7; i++ {
							if i%2 == 0 {
								calls = append(calls, call(fmt.Sprintf("read-%d", i), "read_file", map[string]string{"path": "checkout/checkout.go"}))
							} else {
								calls = append(calls, call(fmt.Sprintf("read-%d", i), "git_diff", map[string]string{}))
							}
						}
					}
				case 2:
					found := false
					for _, m := range req.Messages {
						if m.Role == llm.RoleTool && m.ToolCallID == "submit-missing" {
							found = true
							if m.Content != want {
								t.Errorf("model received %q, want exact validation error %q", m.Content, want)
							}
						}
					}
					if !found {
						t.Fatal("model did not receive the rejected submit_fix tool result")
					}
					calls = []llm.ToolCall{
						call("create-repro", "edit_file", map[string]string{"path": repro, "old_string": "", "new_string": reproContent}),
						call("submit-corrected", "submit_fix", map[string]string{"summary": "guard nil", "repro_test_path": repro}),
					}
				default:
					t.Fatalf("unexpected extra model turn %d", turn)
				}
				return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}, nil
			}}
			prop, err := fixagent.New(prov, nil, 4).ProposeFix(context.Background(), fixagent.FixRequest{IncidentID: "inc-feedback", WorkspaceDir: ws})
			if err != nil {
				t.Fatal(err)
			}
			if turn != 2 || prop.ReproTestPath != repro || prop.ReproTestContent != reproContent {
				t.Fatalf("model correction not accepted: turns=%d proposal=%+v", turn, prop)
			}
		})
	}
}
