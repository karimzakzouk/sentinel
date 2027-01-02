package codemap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckSyntax_MultiLanguage(t *testing.T) {
	validCases := map[string]string{
		"main.go":   "package main\nfunc add(a, b int) int { return a + b }\n",
		"app.py":    "def greet(name):\n    return f'hi {name}'\n",
		"index.ts":  "export function calc(x: number): number { return x * 2; }\n",
		"lib.rs":    "pub fn search(q: &str) -> usize { q.len() }\n",
		"App.java":  "public class App { public int run() { return 1; } }\n",
		"worker.rb": "class Worker\n  def perform(x)\n    x + 1\n  end\nend\n",
	}
	for file, src := range validCases {
		res := CheckSyntax(file, []byte(src))
		if !res.Supported || !res.Valid {
			t.Errorf("%s: expected valid & supported, got %+v", file, res)
		}
	}

	invalidCases := map[string]string{
		"bad.go": "package main\nfunc broken( { return }\n",
		"bad.py": "def broken(:\n    pass\n",
		"bad.ts": "export function broken(: number { return 1; }\n",
		"bad.rs": "pub fn broken( -> usize { 1 }\n",
	}
	for file, src := range invalidCases {
		res := CheckSyntax(file, []byte(src))
		if !res.Supported || res.Valid || len(res.Errors) == 0 {
			t.Errorf("%s: expected syntax error, got %+v", file, res)
		}
	}
}

func TestRepoMap_BuildRankAndNavigate(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"handler.go": "package app\nfunc HandleOrder(region string) string {\n\treturn NormalizeRegion(region)\n}\n",
		"region.go":  "package app\nfunc NormalizeRegion(r string) string {\n\treturn r\n}\n",
		"unused.go":  "package app\nfunc Unrelated() int { return 42 }\n",
		"helper.py":  "def process_item(x):\n    return validate_item(x)\n\ndef validate_item(x):\n    return x is not None\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rm, err := Build(dir)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(rm.ByName["HandleOrder"]) == 0 || len(rm.ByName["NormalizeRegion"]) == 0 || len(rm.ByName["process_item"]) == 0 {
		t.Fatalf("expected Go and Python symbols indexed, got %+v", rm.ByName)
	}

	ranked := rm.RankFiles([]string{"handler.go"})
	if len(ranked) < 2 || ranked[0] != "handler.go" {
		t.Fatalf("expected handler.go ranked first, got %v", ranked)
	}

	rendered := rm.RenderMap([]string{"handler.go"}, 500)
	if !strings.Contains(rendered, "HandleOrder") || !strings.Contains(rendered, "NormalizeRegion") {
		t.Fatalf("rendered map missing symbols:\n%s", rendered)
	}

	inspect := rm.InspectSymbol("NormalizeRegion", "")
	if !strings.Contains(inspect, "return r") {
		t.Fatalf("InspectSymbol missing body:\n%s", inspect)
	}

	callers := rm.FindCallers("NormalizeRegion", 10)
	if !strings.Contains(callers, "handler.go:3") || !strings.Contains(callers, "HandleOrder") {
		t.Fatalf("FindCallers missing handler.go:3:\n%s", callers)
	}

	callees := rm.FindCallees("HandleOrder", "handler.go")
	if !strings.Contains(callees, "NormalizeRegion") {
		t.Fatalf("FindCallees missing NormalizeRegion:\n%s", callees)
	}

	rng, err := rm.ReadRange("region.go", 1, 3)
	if err != nil || !strings.Contains(rng, "NormalizeRegion") {
		t.Fatalf("ReadRange failed: err=%v out=%s", err, rng)
	}

	srch := rm.Search("validate_item", "", 10)
	if !strings.Contains(srch, "helper.py:2") {
		t.Fatalf("Search missing helper.py:2:\n%s", srch)
	}
}
