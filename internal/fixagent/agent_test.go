package fixagent_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/forge"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

func TestResolverFiveStepFallbackChain(t *testing.T) {
	r := resolver.New(map[string]config.RepoRef{
		"prod/checkout": {RepoURL: "https://github.com/acme/checkout", BaseBranch: "main"},
	})
	// Step 1: OCI label
	s1, err := r.Resolve(core.Entity{
		Name: "checkout", Scope: "prod",
		Annotations: map[string]string{"org.opencontainers.image.revision": "deadbeef1234", "org.opencontainers.image.source": "https://github.com/acme/checkout"},
	}, "acme/checkout:latest", nil)
	if err != nil || s1.Method != "oci_label" || s1.Commit != "deadbeef1234" {
		t.Fatalf("step 1 failed: %+v err=%v", s1, err)
	}
	// Step 4: Tag heuristic when no OCI/attestation/GitOps labels
	s4, err := r.Resolve(core.Entity{Name: "checkout", Scope: "prod"}, "acme/checkout:v2.14-abc1234", nil)
	if err != nil || s4.Method != "tag_heuristic" || s4.Commit != "abc1234" {
		t.Fatalf("step 4 failed: %+v err=%v", s4, err)
	}
	// Step 5: ServiceRepoMap when tag is just "latest"
	s5, err := r.Resolve(core.Entity{Name: "checkout", Scope: "prod"}, "acme/checkout:latest", nil)
	if err != nil || s5.Method != "service_repo_map" || s5.RepoURL != "https://github.com/acme/checkout" {
		t.Fatalf("step 5 failed: %+v err=%v", s5, err)
	}
}

func TestMCPAllowlistAndForgeTierCForcesDraft(t *testing.T) {
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "tools/list" {
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read_metrics"},{"name":"delete_cluster"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"ok":true}}`))
	}))
	defer mcpSrv.Close()

	mc := plugin.NewMCPClient(config.MCPServerConfig{Name: "obs", URL: mcpSrv.URL, AllowedTools: []string{"read_metrics"}})
	tools, err := mc.ListAllowedTools(context.Background())
	if err != nil || len(tools) != 1 || tools[0].Name != "read_metrics" {
		t.Fatalf("expected only allowlisted tool, got %+v err=%v", tools, err)
	}
	if _, err := mc.CallTool(context.Background(), "delete_cluster", nil); err == nil {
		t.Fatal("expected non-allowlisted MCP tool to be rejected")
	}

	var sawDraft bool
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		sawDraft, _ = body["draft"].(bool)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"number":7,"html_url":"https://github.com/acme/checkout/pull/7"}`))
	}))
	defer forgeSrv.Close()

	fc := forge.NewHTTPClient(config.ForgeConfig{Provider: "github", BaseURL: forgeSrv.URL})
	pr, err := fc.CreatePullRequest(context.Background(), forge.PullRequestInput{
		Owner: "acme", Repo: "checkout", Title: "Fix coupon panic", HeadBranch: "sentinel/fix-1",
		VerificationTier: core.TierCDraftUnverified,
		Body:             forge.FormatPRBody(core.TierCDraftUnverified, "s", "rc", "tr", "notes"),
	})
	if err != nil || pr.Number != 7 || !sawDraft {
		t.Fatalf("expected Tier C PR to be forced draft: pr=%+v sawDraft=%v err=%v", pr, sawDraft, err)
	}
}

func TestFixAgentEditsWorkspaceAndProducesProposal(t *testing.T) {
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(ws, "coupon.go"), []byte("package coupon\nfunc Apply(c *string) int { return len(*c) }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial buggy coupon")

	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch turn.Add(1) {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{"id": "c1", "type": "function", "function": map[string]any{
							"name":      "edit_file",
							"arguments": `{"path":"coupon.go","old_string":"return len(*c)","new_string":"if c == nil { return 0 }; return len(*c)"}`,
						}},
						{"id": "c2", "type": "function", "function": map[string]any{
							"name":      "edit_file",
							"arguments": `{"path":"repro_test.go","old_string":"","new_string":"package coupon\nimport \"testing\"\nfunc TestReproNilCoupon(t *testing.T) { if Apply(nil) != 0 { t.Fatal(\"bad\") } }\n"}`,
						}},
					},
				}}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{"id": "c3", "type": "function", "function": map[string]any{
							"name":      "submit_fix",
							"arguments": `{"summary":"guard nil coupon pointer","repro_test_path":"repro_test.go"}`,
						}},
					},
				}}},
			})
		}
	}))
	defer srv.Close()

	client := llm.NewHTTPClient(config.LLMConfig{Provider: "openai", BaseURL: srv.URL, Model: "gpt-4o"}, llm.NewBudgetTracker(50000, 2.0))
	agent := fixagent.New(client, nil, 6)
	prop, err := agent.ProposeFix(context.Background(), fixagent.FixRequest{
		IncidentID:      "inc-coupon",
		WorkspaceDir:    ws,
		RootCauseDefect: "nil pointer dereference in Apply",
		ErrorSignature:  "nil pointer dereference",
	})
	if err != nil {
		t.Fatalf("propose fix: %v", err)
	}
	if !strings.Contains(prop.CodePatch, "if c == nil") || prop.ReproTestPath != "repro_test.go" || !strings.Contains(prop.ReproTestContent, "TestReproNilCoupon") {
		t.Fatalf("unexpected fix proposal: %+v", prop)
	}
}

func TestFixAgent_StrictSubmitFixValidationAndNoSilentFallback(t *testing.T) {
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(ws, "coupon.go"), []byte("package coupon\nfunc Apply(c *string) int { return len(*c) }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial")

	t.Run("no_silent_plaintext_fallback", func(t *testing.T) {
		prov := &scriptedProvider{
			turns: []llm.ChatResponse{
				{Message: llm.Message{Role: llm.RoleAssistant, Content: `{"summary":"fake","repro_test_path":"repro_test.go"}`}},
				{Message: llm.Message{Role: llm.RoleAssistant, Content: `{"summary":"still no tool call","repro_test_path":"repro_test.go"}`}},
			},
		}
		ag := fixagent.New(prov, nil, 2)
		if _, err := ag.ProposeFix(context.Background(), fixagent.FixRequest{IncidentID: "inc-no-tool", WorkspaceDir: ws}); err == nil {
			t.Fatal("expected ProposeFix to fail closed when model never calls submit_fix")
		}
	})

	t.Run("strict_submit_fix_validation", func(t *testing.T) {
		prov := &scriptedProvider{
			turns: []llm.ChatResponse{
				{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "bad1", Name: "submit_fix", Arguments: `{"summary":"x","repro_test_path":"repro_test.go","extra":true}`},
				}}},
				{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "bad2", Name: "submit_fix", Arguments: `{"summary":"x","repro_test_path":"missing_test.go"}`},
				}}},
				{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "w1", Name: "edit_file", Arguments: `{"path":"repro_test.go","old_string":"","new_string":"package coupon\nimport \"testing\"\nfunc TestNil(t *testing.T){}\n"}`},
					{ID: "bad3", Name: "submit_fix", Arguments: `{"summary":"x","repro_test_path":"repro_test.go"}`},
				}}},
				{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "w2", Name: "edit_file", Arguments: `{"path":"coupon.go","old_string":"return len(*c)","new_string":"if c == nil { return 0 }; return len(*c)"}`},
					{ID: "ok1", Name: "submit_fix", Arguments: `{"summary":"guard nil coupon","repro_test_path":"repro_test.go"}`},
				}}},
			},
		}
		ag := fixagent.New(prov, nil, 6)
		prop, err := ag.ProposeFix(context.Background(), fixagent.FixRequest{IncidentID: "inc-val", WorkspaceDir: ws})
		if err != nil {
			t.Fatalf("expected valid submit_fix after feedback, got err=%v", err)
		}
		if prop.Summary != "guard nil coupon" || prop.ReproTestPath != "repro_test.go" || !strings.Contains(prop.CodePatch, "if c == nil") {
			t.Fatalf("unexpected proposal: %+v", prop)
		}
	})
}

func TestFixAgent_EditFileTabVsSpaceCRLFReplaceLinesAndCompaction(t *testing.T) {
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", ws}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	// Tab-indented Go file with a repeated line to test ambiguous match rejection + space-indented old_string!
	src := "package checkout\n\nfunc A() int {\n\treturn 0\n}\n\nfunc Apply(c *int) int {\n\treturn *c\n}\n"
	if err := os.WriteFile(filepath.Join(ws, "checkout.go"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	bigFile := strings.Repeat("// padding line for history compaction test\n", 40)
	if err := os.WriteFile(filepath.Join(ws, "big.go"), []byte("package checkout\n"+bigFile), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	var sawCompacted bool
	var turn int
	prov := &funcProvider{fn: func(_ context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
		turn++
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool && strings.Contains(m.Content, "[compacted previous tool output:") {
				sawCompacted = true
			}
		}
		switch turn {
		case 1:
			// Read big.go so it sits in history long enough to be compacted later.
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "r1", Name: "read_file", Arguments: `{"path":"big.go"}`},
			}}}, nil
		case 2:
			// Space-indented + CRLF old_string against tab-indented Go file -> MUST succeed via unique whitespace-normalized match!
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "e1", Name: "edit_file", Arguments: `{"path":"checkout.go","old_string":"func Apply(c *int) int {\r\n    return *c\r\n}","new_string":"func Apply(c *int) int {\n\tif c == nil { return 0 }\n\treturn *c\n}"}`},
			}}}, nil
		case 3:
			// Use replace_lines on line 4 of checkout.go and write repro_test.go.
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "rl1", Name: "replace_lines", Arguments: `{"path":"checkout.go","start_line":4,"end_line":4,"new_content":"\treturn 1"}`},
				{ID: "w1", Name: "edit_file", Arguments: `{"path":"repro_test.go","old_string":"","new_string":"package checkout\nimport \"testing\"\nfunc TestNil(t *testing.T){ if Apply(nil) != 0 { t.Fatal() } }\n"}`},
			}}}, nil
		case 4:
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "gd", Name: "git_diff", Arguments: `{}`},
			}}}, nil
		case 5:
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "lf", Name: "list_files", Arguments: `{}`},
			}}}, nil
		default:
			return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "sub", Name: "submit_fix", Arguments: `{"summary":"guard nil pointer","repro_test_path":"repro_test.go"}`},
			}}}, nil
		}
	}}

	ag := fixagent.New(prov, nil, 8)
	prop, err := ag.ProposeFix(context.Background(), fixagent.FixRequest{IncidentID: "inc-edit", WorkspaceDir: ws})
	if err != nil {
		t.Fatalf("ProposeFix failed: %v", err)
	}
	if !strings.Contains(prop.CodePatch, "if c == nil") || !strings.Contains(prop.CodePatch, "return 1") {
		t.Fatalf("expected both tab-normalized edit_file and replace_lines in patch, got:\n%s", prop.CodePatch)
	}
	if !sawCompacted {
		t.Fatal("expected old large tool output (big.go) to be compacted in later turns to bound context tokens")
	}
}

type funcProvider struct {
	fn func(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error)
}

func (f *funcProvider) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return f.fn(ctx, req)
}
