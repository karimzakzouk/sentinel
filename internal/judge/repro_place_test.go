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

func TestResolveReproTestPathWithTests_UsesExistingTestDirectory(t *testing.T) {
	dir := t.TempDir()
	// Mirrors user-api (Jest) where existing tests live in src/__tests__/ or tests/ and model guessed test/repro/
	got := ResolveReproTestPathWithTests(dir, "test/repro/pool_reuse.test.ts", "import { pool } from '../src/db';", []string{"tests/server.test.ts", "tests/db.test.ts"})
	if got != "tests/pool_reuse.test.ts" {
		t.Fatalf("got %q, want tests/pool_reuse.test.ts", got)
	}
	// Already in existing test directory stays unchanged.
	got2 := ResolveReproTestPathWithTests(dir, "tests/pool_reuse.test.ts", "import { pool } from '../src/db';", []string{"tests/server.test.ts"})
	if got2 != "tests/pool_reuse.test.ts" {
		t.Fatalf("got %q, want tests/pool_reuse.test.ts", got2)
	}
}

func TestIsOfflineBuildStep(t *testing.T) {
	if !isOfflineBuildStep([]string{"cmake", "-S", ".", "-B", "build"}) {
		t.Fatal("cmake configure must run as offline build step")
	}
	if !isOfflineBuildStep([]string{"cmake", "--build", "build"}) {
		t.Fatal("cmake --build must run as offline build step")
	}
	if isOfflineBuildStep([]string{"pip", "install", "-r", "requirements.txt"}) {
		t.Fatal("pip install must not run offline")
	}
	if isOfflineBuildStep([]string{"npm", "ci"}) {
		t.Fatal("npm ci must not run offline")
	}
}

func TestResolveReproTestPathWithTests_DoesNotUndoCargoPlacement(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"search-api\"\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "src", "lib.rs"), []byte("pub fn hi() {}\n"), 0o644)
	// Mirrors search-api in eval 53249321468: recipe discovered src/main.rs as a test file.
	// ResolveReproTestPathWithTests must NOT pull tests/search_query_none.rs back into src/.
	got := ResolveReproTestPathWithTests(dir, "src/search_query_none.rs", "#[test]\nfn t() {}", []string{"src/main.rs"})
	if got != "tests/search_query_none.rs" {
		t.Fatalf("got %q, want tests/search_query_none.rs", got)
	}
}
