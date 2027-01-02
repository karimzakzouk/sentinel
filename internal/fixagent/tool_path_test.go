package fixagent

import (
	"strings"
	"testing"
)

func TestExecuteLocalTool_MissingPathDoesNotBecomeNil(t *testing.T) {
	dir := t.TempDir()
	for _, tool := range []string{"read_file", "edit_file", "replace_lines"} {
		_, err := executeLocalTool(dir, tool, map[string]any{
			"start_line": 1,
			"end_line":   2,
			"new_content": "x",
		}, nil, "", true)
		if err == nil {
			t.Fatalf("%s: expected error for missing path", tool)
		}
		if strings.Contains(err.Error(), "<nil>") {
			t.Fatalf("%s: error leaked <nil>: %v", tool, err)
		}
	}
}
