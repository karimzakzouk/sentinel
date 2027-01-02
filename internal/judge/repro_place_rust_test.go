package judge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveReproTestPath_RustCargoIntegration(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"search-api\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "lib.rs"), []byte("pub fn hi() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := ResolveReproTestPath(dir, "src/tests/repro_search.rs", "#[test]\nfn it_works() {}")
	if got != "tests/repro_search.rs" {
		t.Fatalf("got %q, want tests/repro_search.rs", got)
	}
	// Already in tests/ stays unchanged
	got2 := ResolveReproTestPath(dir, "tests/repro_search.rs", "#[test]\nfn it_works() {}")
	if got2 != "tests/repro_search.rs" {
		t.Fatalf("got %q, want tests/repro_search.rs", got2)
	}
}
