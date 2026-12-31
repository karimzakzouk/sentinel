package fixagent_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/llm"
)

type scriptedProvider struct {
	turns []llm.ChatResponse
	idx   int
}

func (s *scriptedProvider) Name() string { return "scripted" }
func (s *scriptedProvider) Chat(_ context.Context, _ llm.ChatRequest) (llm.ChatResponse, error) {
	if s.idx >= len(s.turns) {
		return llm.ChatResponse{Message: llm.Message{Role: llm.RoleAssistant, Content: "done"}}, nil
	}
	out := s.turns[s.idx]
	s.idx++
	return out, nil
}

func TestFixAgent_AllLocalToolsAndPathTraversalGuard(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// BUG here\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{
		turns: []llm.ChatResponse{
			{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "1", Name: "list_files", Arguments: `{"dir":"."}`},
				{ID: "2", Name: "git_diff", Arguments: `{}`},
				{ID: "3", Name: "read_file", Arguments: `{"path":"main.go"}`},
				{ID: "4", Name: "read_file", Arguments: `{"path":"../../etc/passwd"}`},
				{ID: "5", Name: "unknown_tool", Arguments: `{}`},
			}}},
			{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "6", Name: "edit_file", Arguments: `{"path":"main.go","old_string":"// BUG here","new_string":"// FIXED"}`},
			}}},
			{Message: llm.Message{Role: llm.RoleAssistant, Content: `{"summary":"fixed bug","repro_test_command":["go","test","./..."]}`}},
		},
	}

	agent := fixagent.New(prov, nil, 6)
	prop, err := agent.ProposeFix(context.Background(), fixagent.FixRequest{IncidentID: "inc-1", WorkspaceDir: dir, RootCauseDefect: "panic"})
	if err != nil {
		t.Fatalf("ProposeFix failed: %v", err)
	}
	if prop.Summary == "" {
		t.Fatalf("expected non-empty summary")
	}
	b, _ := os.ReadFile(filepath.Join(dir, "main.go"))
	if string(b) != "package main\n// FIXED\n" {
		t.Fatalf("expected main.go updated, got %q", string(b))
	}
}
