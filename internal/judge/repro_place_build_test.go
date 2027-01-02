package judge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRegisterReproInCMake(t *testing.T) {
	dir := t.TempDir()
	cmake := "cmake_minimum_required(VERSION 3.16)\nproject(rec_engine)\nadd_library(engine src/engine.cpp)\nenable_testing()\nadd_executable(test_engine tests/test_engine.cpp)\ntarget_link_libraries(test_engine engine)\nadd_test(NAME test_engine COMMAND test_engine)\n"
	if err := os.WriteFile(filepath.Join(dir, "CMakeLists.txt"), []byte(cmake), 0o644); err != nil {
		t.Fatal(err)
	}
	modFile, orig, changed := RegisterReproInBuildConfig(dir, "tests/repro_null_ptr.cpp")
	if !changed || modFile == "" || string(orig) != cmake {
		t.Fatalf("expected CMakeLists.txt registration, got changed=%v file=%s", changed, modFile)
	}
	updated, _ := os.ReadFile(modFile)
	s := string(updated)
	if !strings.Contains(s, "add_executable(repro_null_ptr tests/repro_null_ptr.cpp)") {
		t.Fatalf("missing add_executable in:\n%s", s)
	}
	if !strings.Contains(s, "target_link_libraries(repro_null_ptr engine)") {
		t.Fatalf("missing discovered target_link_libraries in:\n%s", s)
	}
	if !strings.Contains(s, "add_test(NAME repro_null_ptr COMMAND repro_null_ptr)") {
		t.Fatalf("missing add_test in:\n%s", s)
	}
}

func TestBinaryOnlyRustCratePlacementAndRegistration(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"search-api\"\nversion = \"0.1.0\"\n"), 0o644)
	mainRS := "fn main() {}\n"
	_ = os.WriteFile(filepath.Join(dir, "src", "main.rs"), []byte(mainRS), 0o644)

	resolved := ResolveReproTestPath(dir, "tests/repro_sort.rs", "#[test] fn t() {}")
	if resolved != "src/repro_sort.rs" {
		t.Fatalf("expected binary-only crate repro under src/repro_sort.rs, got %q", resolved)
	}
	modFile, orig, changed := RegisterReproInBuildConfig(dir, resolved)
	if !changed || string(orig) != mainRS {
		t.Fatalf("expected src/main.rs to be updated, got changed=%v", changed)
	}
	updated, _ := os.ReadFile(modFile)
	if !strings.Contains(string(updated), "#[cfg(test)]\nmod repro_sort;") {
		t.Fatalf("expected #[cfg(test)] mod repro_sort; in main.rs, got:\n%s", string(updated))
	}
}

func TestLibraryRustCrateStillUsesTestsDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname = \"mylib\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "src", "lib.rs"), []byte("pub fn hi() {}\n"), 0o644)

	resolved := ResolveReproTestPath(dir, "src/repro_foo.rs", "#[test] fn t() {}")
	if resolved != "tests/repro_foo.rs" {
		t.Fatalf("expected library crate repro to move to tests/repro_foo.rs, got %q", resolved)
	}
}
