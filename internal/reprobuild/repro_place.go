package reprobuild

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ResolveReproTestPath returns the path where a reproduction test must live to be compiled and
// executed by the repository's test runner:
//   - Go: a _test.go file must live in a directory whose non-test Go files declare the same package.
//   - Rust (Cargo): a .rs test file dropped under src/tests/ or src/ without a matching mod declaration
//     in src/lib.rs or src/main.rs is silently ignored by cargo test; Cargo automatically compiles and
//     runs every .rs file under tests/.
//
// Matching locations, non-matching languages, and ambiguous targets are returned unchanged.
func ResolveReproTestPath(repoDir, reproPath, content string) string {
	clean := filepath.ToSlash(filepath.Clean(reproPath))
	if strings.HasSuffix(clean, "_test.go") {
		return resolveGoReproPath(repoDir, clean, content)
	}
	if strings.HasSuffix(clean, ".rs") {
		return resolveRustReproPath(repoDir, clean)
	}
	return clean
}

// isBinaryOnlyRustCrate reports whether repoDir has a Cargo.toml with no library target
// (no src/lib.rs and no [lib] section in Cargo.toml). Integration tests under tests/ cannot
// import crate symbols from a binary-only crate; unit test modules must live under src/ and
// be declared with #[cfg(test)] mod <stem>; in the binary entry point.
func isBinaryOnlyRustCrate(repoDir string) bool {
	cargoBytes, err := os.ReadFile(filepath.Join(repoDir, "Cargo.toml"))
	if err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(repoDir, "src", "lib.rs")); err == nil {
		return false
	}
	low := strings.ToLower(string(cargoBytes))
	if strings.Contains(low, "[lib]") {
		return false
	}
	return true
}

// rustBinaryEntryPoint discovers the binary crate's entry file from Cargo.toml [[bin]] or src/main.rs.
func rustBinaryEntryPoint(repoDir string) string {
	if cargoBytes, err := os.ReadFile(filepath.Join(repoDir, "Cargo.toml")); err == nil {
		reBinPath := regexp.MustCompile(`(?m)^\s*path\s*=\s*"([^"]+\.rs)"`)
		if m := reBinPath.FindStringSubmatch(string(cargoBytes)); len(m) == 2 {
			p := filepath.ToSlash(filepath.Clean(m[1]))
			if _, err := os.Stat(filepath.Join(repoDir, filepath.FromSlash(p))); err == nil {
				return p
			}
		}
	}
	if _, err := os.Stat(filepath.Join(repoDir, "src", "main.rs")); err == nil {
		return "src/main.rs"
	}
	return ""
}

func resolveRustReproPath(repoDir, clean string) string {
	if _, err := os.Stat(filepath.Join(repoDir, "Cargo.toml")); err != nil {
		return clean
	}
	// Binary-only Rust crate: integration tests in tests/ cannot access crate::* symbols.
	// Place repro as a module inside src/ (registered via #[cfg(test)] mod <stem>; by RegisterReproInBuildConfig).
	if isBinaryOnlyRustCrate(repoDir) {
		base := sanitizeRustIdent(strings.TrimSuffix(filepath.Base(clean), ".rs")) + ".rs"
		return filepath.ToSlash(filepath.Join("src", base))
	}
	// Library crate: already in Cargo's integration tests directory.
	if strings.HasPrefix(clean, "tests/") && !strings.Contains(strings.TrimPrefix(clean, "tests/"), "/") {
		return clean
	}
	// Library crate: if placed inside src/ without a matching mod declaration, move to tests/<base>.rs.
	if strings.HasPrefix(clean, "src/") {
		stem := strings.TrimSuffix(filepath.Base(clean), ".rs")
		declared := false
		for _, entry := range []string{"src/lib.rs", "src/main.rs"} {
			b, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(entry)))
			if err == nil && strings.Contains(string(b), "mod "+stem) {
				declared = true
				break
			}
		}
		if !declared {
			return filepath.ToSlash(filepath.Join("tests", filepath.Base(clean)))
		}
	}
	return clean
}

func sanitizeRustIdent(s string) string {
	var b strings.Builder
	for i, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	res := b.String()
	if res == "" || (res[0] >= '0' && res[0] <= '9') {
		res = "repro_" + res
	}
	return res
}

// RegisterReproInBuildConfig registers a newly added reproduction test file in build systems
// that explicitly enumerate test sources instead of auto-discovering by directory:
//   - CMake (CMakeLists.txt): discovers link libraries from existing test targets and appends
//     add_executable + target_link_libraries + add_test for the repro source.
//   - Binary-only Rust crate: appends "#[cfg(test)] mod <stem>;" to src/main.rs (or [[bin]] path).
//
// Returns (modifiedAbsPath, originalBytes, changed) so callers (e.g. Stage 2 cleanup) can restore cleanly.
func RegisterReproInBuildConfig(wsDir, reproRelPath string) (string, []byte, bool) {
	clean := filepath.ToSlash(filepath.Clean(reproRelPath))
	ext := strings.ToLower(filepath.Ext(clean))

	// Case 1: C/C++ repro in a CMake repo whose CMakeLists.txt enumerates test targets.
	if ext == ".cpp" || ext == ".cc" || ext == ".cxx" || ext == ".c" {
		cmakePath := filepath.Join(wsDir, "CMakeLists.txt")
		raw, err := os.ReadFile(cmakePath)
		if err != nil {
			return "", nil, false
		}
		text := string(raw)
		if strings.Contains(text, clean) || strings.Contains(text, filepath.Base(clean)) {
			return "", nil, false
		}
		targetName := sanitizeCMakeTarget(strings.TrimSuffix(filepath.Base(clean), ext))
		libs := discoverCMakeTestLinkLibs(text)
		var snippet strings.Builder
		snippet.WriteString("\n# Sentinel auto-registered reproduction test\n")
		snippet.WriteString(fmt.Sprintf("add_executable(%s %s)\n", targetName, clean))
		if len(libs) > 0 {
			snippet.WriteString(fmt.Sprintf("target_link_libraries(%s %s)\n", targetName, strings.Join(libs, " ")))
		}
		snippet.WriteString(fmt.Sprintf("add_test(NAME %s COMMAND %s)\n", targetName, targetName))
		if err := os.WriteFile(cmakePath, []byte(text+snippet.String()), 0o644); err != nil {
			return "", nil, false
		}
		return cmakePath, raw, true
	}

	// Case 2: Binary-only Rust crate where repro lives at src/<stem>.rs.
	if ext == ".rs" && strings.HasPrefix(clean, "src/") && isBinaryOnlyRustCrate(wsDir) {
		entryRel := rustBinaryEntryPoint(wsDir)
		if entryRel == "" || entryRel == clean {
			return "", nil, false
		}
		entryAbs := filepath.Join(wsDir, filepath.FromSlash(entryRel))
		raw, err := os.ReadFile(entryAbs)
		if err != nil {
			return "", nil, false
		}
		stem := strings.TrimSuffix(filepath.Base(clean), ".rs")
		text := string(raw)
		if strings.Contains(text, "mod "+stem+";") {
			return "", nil, false
		}
		addition := fmt.Sprintf("\n#[cfg(test)]\nmod %s;\n", stem)
		if err := os.WriteFile(entryAbs, []byte(text+addition), 0o644); err != nil {
			return "", nil, false
		}
		return entryAbs, raw, true
	}

	return "", nil, false
}

func sanitizeCMakeTarget(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	res := b.String()
	if res == "" {
		res = "sentinel_repro_test"
	}
	return res
}

// discoverCMakeTestLinkLibs inspects CMakeLists.txt for existing add_test / target_link_libraries
// declarations so a newly registered repro target links against the exact same project libraries.
func discoverCMakeTestLinkLibs(cmake string) []string {
	reAddTest := regexp.MustCompile(`(?i)add_test\s*\([^)]*COMMAND\s+([^\s)]+)`)
	testTargets := map[string]bool{}
	for _, m := range reAddTest.FindAllStringSubmatch(cmake, -1) {
		if len(m) == 2 {
			testTargets[strings.TrimSpace(m[1])] = true
		}
	}
	reLink := regexp.MustCompile(`(?is)target_link_libraries\s*\(\s*([^\s)]+)\s+([^)]+)\)`)
	var fallback []string
	for _, m := range reLink.FindAllStringSubmatch(cmake, -1) {
		if len(m) != 3 {
			continue
		}
		target := strings.TrimSpace(m[1])
		tokens := strings.Fields(m[2])
		if len(tokens) == 0 {
			continue
		}
		if testTargets[target] || strings.Contains(strings.ToLower(target), "test") {
			return tokens
		}
		if len(fallback) == 0 {
			fallback = tokens
		}
	}
	return fallback
}

func resolveGoReproPath(repoDir, clean, content string) string {
	declared := goPackageName(content)
	if declared == "" {
		return clean
	}
	base := strings.TrimSuffix(declared, "_test")
	dir := filepath.ToSlash(filepath.Dir(clean))
	if dirPkgs := dirPackageNames(filepath.Join(repoDir, filepath.FromSlash(dir)), clean); len(dirPkgs) == 0 || dirPkgs[base] {
		return clean
	}
	var targets []string
	_ = filepath.WalkDir(repoDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != repoDir && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil || goPackageName(string(b)) != base {
			return nil
		}
		rel, _ := filepath.Rel(repoDir, filepath.Dir(p))
		rel = filepath.ToSlash(rel)
		for _, t := range targets {
			if t == rel {
				return nil
			}
		}
		targets = append(targets, rel)
		return nil
	})
	if len(targets) != 1 {
		return clean
	}
	return filepath.ToSlash(filepath.Join(targets[0], filepath.Base(clean)))
}

func goPackageName(src string) string {
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.PackageClauseOnly)
	if err != nil || f.Name == nil {
		return ""
	}
	return f.Name.Name
}

func dirPackageNames(dir, excludeRel string) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if n := goPackageName(string(b)); n != "" {
			out[strings.TrimSuffix(n, "_test")] = true
		}
	}
	_ = excludeRel
	return out
}

// ResolveReproTestPathWithTests resolves a candidate reproduction test path using both
// language-level rules (Go package dir, Cargo tests/) and the repository's own discovered
// test files: if the candidate sits in a directory containing no existing tests while all
// existing tests of the same extension live in a single directory, place it alongside them
// so the repo's runner config (Jest roots/transforms, pytest testpaths, RSpec spec/, etc.)
// discovers and transforms it identically.
func ResolveReproTestPathWithTests(repoDir, reproPath, content string, existingTests []string) string {
	resolved := ResolveReproTestPath(repoDir, reproPath, content)
	// Go package placement and Cargo integration tests (tests/*.rs) are governed by compiler rules.
	if strings.HasSuffix(resolved, "_test.go") || strings.HasSuffix(resolved, ".rs") || len(existingTests) == 0 {
		return resolved
	}
	ext := strings.ToLower(filepath.Ext(resolved))
	if ext == "" {
		return resolved
	}
	curDir := filepath.ToSlash(filepath.Dir(resolved))
	extDirs := map[string]bool{}
	for _, tf := range existingTests {
		tfClean := filepath.ToSlash(filepath.Clean(tf))
		if strings.ToLower(filepath.Ext(tfClean)) == ext {
			d := filepath.ToSlash(filepath.Dir(tfClean))
			extDirs[d] = true
		}
	}
	if len(extDirs) == 0 || extDirs[curDir] {
		return resolved
	}
	if len(extDirs) == 1 {
		for onlyDir := range extDirs {
			if onlyDir == "." {
				return filepath.Base(resolved)
			}
			return filepath.ToSlash(filepath.Join(onlyDir, filepath.Base(resolved)))
		}
	}
	return resolved
}
