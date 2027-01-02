package codemap

import (
	"fmt"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// SyntaxError describes a concrete parse error located by Tree-sitter.
type SyntaxError struct {
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"message"`
	Snippet string `json:"snippet,omitempty"`
}

// SyntaxResult is the outcome of deterministic Tree-sitter syntax checking.
type SyntaxResult struct {
	Valid     bool          `json:"valid"`
	Supported bool          `json:"supported"`
	Language  string        `json:"language,omitempty"`
	Errors    []SyntaxError `json:"errors,omitempty"`
}

// FormatErrors renders syntax errors into concise, actionable feedback for repair retries.
func (r SyntaxResult) FormatErrors() string {
	if r.Valid || len(r.Errors) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Syntax check failed (%s):", r.Language)
	for _, e := range r.Errors {
		fmt.Fprintf(&b, "\n  line %d col %d: %s", e.Line, e.Column, e.Message)
		if e.Snippet != "" {
			fmt.Fprintf(&b, " | %s", e.Snippet)
		}
	}
	return b.String()
}

// CheckSyntax parses content using the Tree-sitter grammar detected from relPath.
// No per-language hardcoded tables are used; grammars are resolved via gotreesitter's registry.
func CheckSyntax(relPath string, content []byte) SyntaxResult {
	entry := grammars.DetectLanguage(relPath)
	if entry == nil {
		return SyntaxResult{Valid: true, Supported: false}
	}
	tree, err := entry.Parse(content)
	if err != nil || tree == nil || tree.RootNode() == nil {
		msg := "failed to parse source"
		if err != nil {
			msg = err.Error()
		}
		return SyntaxResult{
			Valid:     false,
			Supported: true,
			Language:  entry.Name,
			Errors:    []SyntaxError{{Line: 1, Column: 1, Message: msg}},
		}
	}
	root := tree.RootNode()
	if !root.HasError() {
		return SyntaxResult{Valid: true, Supported: true, Language: entry.Name}
	}

	lang := entry.Language()
	lines := strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
	var errs []SyntaxError
	seen := map[int]bool{}

	gotreesitter.Walk(root, func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		if len(errs) >= 5 {
			return gotreesitter.WalkStop
		}
		if node == nil {
			return gotreesitter.WalkContinue
		}
		isErr := node.IsError()
		isMissing := node.IsMissing()
		if !isErr && !isMissing {
			return gotreesitter.WalkContinue
		}
		pt := node.StartPoint()
		line := int(pt.Row) + 1
		col := int(pt.Column) + 1
		if seen[line] {
			return gotreesitter.WalkSkipChildren
		}
		seen[line] = true

		msg := "unexpected syntax"
		if isMissing {
			msg = fmt.Sprintf("missing %s", node.Type(lang))
		} else {
			txt := strings.TrimSpace(node.Text(content))
			if len(txt) > 40 {
				txt = txt[:40] + "..."
			}
			if txt != "" {
				msg = fmt.Sprintf("syntax error near %q", txt)
			}
		}
		snippet := ""
		if line >= 1 && line <= len(lines) {
			snippet = strings.TrimSpace(lines[line-1])
			if len(snippet) > 100 {
				snippet = snippet[:100] + "..."
			}
		}
		errs = append(errs, SyntaxError{
			Line:    line,
			Column:  col,
			Message: msg,
			Snippet: snippet,
		})
		return gotreesitter.WalkSkipChildren
	})

	if len(errs) == 0 {
		errs = append(errs, SyntaxError{Line: 1, Column: 1, Message: "parse tree contains syntax error"})
	}
	return SyntaxResult{
		Valid:     false,
		Supported: true,
		Language:  entry.Name,
		Errors:    errs,
	}
}
