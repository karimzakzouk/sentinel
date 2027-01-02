package codemap

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type astToken struct {
	kind string
	text string
}

// extractNonCommentTokens parses src with gotreesitter and returns the ordered stream
// of non-comment, non-whitespace leaf AST tokens. Returns (tokens, supported).
func extractNonCommentTokens(relPath string, src []byte) ([]astToken, bool) {
	entry := grammars.DetectLanguage(relPath)
	if entry == nil {
		return nil, false
	}
	tree, err := entry.Parse(src)
	if err != nil || tree == nil || tree.RootNode() == nil {
		return nil, false
	}
	lang := entry.Language()
	var tokens []astToken
	gotreesitter.Walk(tree.RootNode(), func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		if node == nil {
			return gotreesitter.WalkContinue
		}
		typ := strings.ToLower(node.Type(lang))
		if strings.Contains(typ, "comment") {
			return gotreesitter.WalkSkipChildren
		}
		if node.ChildCount() == 0 {
			txt := strings.TrimSpace(node.Text(src))
			if txt != "" {
				tokens = append(tokens, astToken{kind: typ, text: txt})
			}
		}
		return gotreesitter.WalkContinue
	})
	return tokens, true
}

func tokensEqual(a, b []astToken) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// IsBehaviorNeutral checks via AST token comparison (gotreesitter, no regex) whether a file
// modification changes only comments/whitespace, or whether a newly added file contains no
// executable code/test AST (e.g. placeholder .txt files or comment-only files).
func IsBehaviorNeutral(relPath string, before, after []byte) (bool, string) {
	beforeEmpty := len(strings.TrimSpace(string(before))) == 0
	afterEmpty := len(strings.TrimSpace(string(after))) == 0

	if beforeEmpty && afterEmpty {
		return true, fmt.Sprintf("behavior-neutral change: %s is empty", relPath)
	}

	afterToks, supported := extractNonCommentTokens(relPath, after)
	if !supported {
		// Newly added non-code/non-config placeholder files (e.g. sentinel_repro_test.txt)
		// must not pass as production code or tests.
		if beforeEmpty {
			return true, fmt.Sprintf("behavior-neutral added file: %s is not a supported source or test language", relPath)
		}
		if strings.TrimSpace(string(before)) == strings.TrimSpace(string(after)) {
			return true, fmt.Sprintf("behavior-neutral whitespace-only change in %s", relPath)
		}
		return false, ""
	}

	if beforeEmpty {
		if len(afterToks) == 0 {
			return true, fmt.Sprintf("behavior-neutral added file: %s contains only comments/whitespace (0 AST tokens)", relPath)
		}
		return false, ""
	}

	beforeToks, ok := extractNonCommentTokens(relPath, before)
	if !ok {
		return false, ""
	}
	if tokensEqual(beforeToks, afterToks) {
		return true, fmt.Sprintf("behavior-neutral diff in %s: non-comment AST is identical (comment/whitespace-only change)", relPath)
	}
	return false, ""
}

// ValidatePatchedWorkspaceBehavior compares every changed or added file between baseDir and
// patchedDir (excluding the repro test file itself, which is checked separately for non-empty AST).
// Returns an error message if all production code changes are behavior-neutral or if any added
// non-repro file is a placeholder/comment-only file.
func ValidatePatchedWorkspaceBehavior(baseDir, patchedDir string, changedFiles []string, reproPath string) string {
	reproClean := filepath.ToSlash(filepath.Clean(reproPath))
	if reproClean != "" {
		if b, err := os.ReadFile(filepath.Join(patchedDir, filepath.FromSlash(reproClean))); err == nil {
			if neutral, reason := IsBehaviorNeutral(reproClean, nil, b); neutral {
				return reason
			}
		}
	}

	prodFilesChecked := 0
	prodMeaningful := 0
	var neutralReasons []string

	for _, rel := range changedFiles {
		clean := filepath.ToSlash(filepath.Clean(rel))
		if clean == "" || clean == reproClean {
			continue
		}
		beforeBytes, beforeErr := os.ReadFile(filepath.Join(baseDir, filepath.FromSlash(clean)))
		afterBytes, afterErr := os.ReadFile(filepath.Join(patchedDir, filepath.FromSlash(clean)))
		if afterErr != nil {
			// File was deleted; counts as a meaningful structural change.
			prodFilesChecked++
			prodMeaningful++
			continue
		}
		if beforeErr != nil {
			beforeBytes = nil
		}
		prodFilesChecked++
		if neutral, reason := IsBehaviorNeutral(clean, beforeBytes, afterBytes); neutral {
			neutralReasons = append(neutralReasons, reason)
			// Any newly added placeholder file is always rejected immediately.
			if beforeBytes == nil {
				return reason
			}
		} else {
			prodMeaningful++
		}
	}

	if prodFilesChecked == 0 {
		return "patch modifies 0 production files"
	}
	if prodMeaningful == 0 && len(neutralReasons) > 0 {
		return neutralReasons[0]
	}
	return ""
}
