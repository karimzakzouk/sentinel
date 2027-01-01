package judge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveReproTestPathMovesGoTestToDeclaredPackageDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/fixture\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "checkout"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "checkout", "checkout.go"), []byte("package checkout\n"), 0o644)

	if got := ResolveReproTestPath(dir, "repro_checkout_nil_pointer_test.go", "package checkout\n"); got != "checkout/repro_checkout_nil_pointer_test.go" {
		t.Errorf("root-level package checkout test: got %q", got)
	}
	if got := ResolveReproTestPath(dir, "checkout/repro_test.go", "package checkout_test\n"); got != "checkout/repro_test.go" {
		t.Errorf("correct location changed: got %q", got)
	}
	if got := ResolveReproTestPath(dir, "main_repro_test.go", "package main\n"); got != "main_repro_test.go" {
		t.Errorf("root main test changed: got %q", got)
	}
	if got := ResolveReproTestPath(dir, "repro_test.py", "package checkout\n"); got != "repro_test.py" {
		t.Errorf("non-Go test changed: got %q", got)
	}
}
