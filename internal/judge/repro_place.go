package judge

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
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

func resolveRustReproPath(repoDir, clean string) string {
	if _, err := os.Stat(filepath.Join(repoDir, "Cargo.toml")); err != nil {
		return clean
	}
	// Already in Cargo's integration tests directory.
	if strings.HasPrefix(clean, "tests/") && !strings.Contains(strings.TrimPrefix(clean, "tests/"), "/") {
		return clean
	}
	// If placed inside src/ (e.g. src/tests/repro.rs or src/repro_test.rs), Cargo will NOT compile
	// it unless declared with "mod <stem>;" in lib.rs or main.rs. Move to tests/<base>.rs.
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
