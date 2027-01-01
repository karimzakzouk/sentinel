package discovery

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/plugins/sandbox"
)

func TestObservableTestCommandAddsJSONOnlyToPlainGoTest(t *testing.T) {
	cases := []struct {
		in, want []string
	}{
		{[]string{"go", "test", "./checkout"}, []string{"go", "test", "-json", "./checkout"}},
		{[]string{"go", "test", "./checkout/..."}, []string{"go", "test", "-json", "./checkout/..."}},
		{[]string{"/usr/local/go/bin/go", "test", "./checkout"}, []string{"/usr/local/go/bin/go", "test", "-json", "./checkout"}},
		{[]string{"go", "test", "-v", "./checkout"}, []string{"go", "test", "-v", "./checkout"}},
		{[]string{"go", "test", "-json", "./checkout"}, []string{"go", "test", "-json", "./checkout"}},
		{[]string{"go", "test", "./checkout", "--", "-v"}, []string{"go", "test", "-json", "./checkout", "--", "-v"}},
		{[]string{"pytest", "-q"}, []string{"pytest", "-q"}},
		{[]string{"make", "test"}, []string{"make", "test"}},
		{[]string{"go", "vet", "./checkout"}, []string{"go", "vet", "./checkout"}},
	}
	for _, c := range cases {
		if got := ObservableTestCommand(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("ObservableTestCommand(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseTestCountReadsGoTestJSON(t *testing.T) {
	out := `{"Action":"start","Package":"x/checkout"}
{"Action":"run","Package":"x/checkout","Test":"TestApply"}
{"Action":"pass","Package":"x/checkout","Test":"TestApply"}
{"Action":"run","Package":"x/checkout","Test":"TestOther"}
{"Action":"fail","Package":"x/checkout","Test":"TestOther"}
{"Action":"skip","Package":"x/checkout","Test":"TestSkipped"}
{"Action":"fail","Package":"x/checkout"}
`
	n, ok := ParseTestCount(out)
	if !ok || n != 2 {
		t.Fatalf("ParseTestCount(json) = %d, %v; want 2, true", n, ok)
	}
	if _, ok := ParseTestCount("ok  \tx/checkout\t0.003s\n"); ok {
		t.Fatalf("non-verbose go test output must not be counted as parseable")
	}
}

func TestDiscover_LLMCandidatePlainGoTestWithFailingSetupStillVerifies(t *testing.T) {
	repo := t.TempDir()
	_ = os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/minimal\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "calc.go"), []byte("package minimal\nfunc Add(a, b int) int { return a + b }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repo, "calc_test.go"), []byte("package minimal\nimport \"testing\"\nfunc TestAdd(t *testing.T){ if Add(1,2)!=3 { t.Fatal() } }\n"), 0o644)

	// Mirrors the live CI case: non-verbose `go test` plus an unnecessary package install that
	// cannot run in the sandbox.
	prov := &stubDiscoveryLLM{
		reply: `{"candidates":[{"setup_commands":[["sentinel-nonexistent-setup-tool","install"]],"test_command":["go","test","./..."]}]}`,
	}
	d := New(sandbox.NewLocal(), prov, nil)
	recipe, err := d.Discover(context.Background(), "inc-obs", "repo-obs", repo, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !recipe.Verified || recipe.BaselineTestCount != 1 {
		t.Fatalf("expected verified recipe with 1 baseline test, got %+v", recipe)
	}
	if !reflect.DeepEqual(recipe.TestCommand, []string{"go", "test", "-json", "./..."}) {
		t.Fatalf("expected frozen command to request JSON output, got %v", recipe.TestCommand)
	}
	if len(recipe.SetupCommands) != 0 {
		t.Fatalf("failed unnecessary setup must not be frozen into the recipe, got %v", recipe.SetupCommands)
	}
}
