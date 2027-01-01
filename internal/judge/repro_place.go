package judge

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// ResolveReproTestPath returns the path where a reproduction test must live to be compiled with the
// code it tests. A Go test file is only built as part of the package declared by its package clause;
// when the proposed location's directory belongs to a different package (e.g. a `package checkout`
// test dropped at a module root whose package is `main`), `go test` fails with "found packages" and
// the defect is never exercised. In that case the file is placed in the unique directory whose
// non-test Go files declare the same package (using the _test variant when the test is external).
// Non-Go tests, matching locations, and ambiguous targets are returned unchanged.
func ResolveReproTestPath(repoDir, reproPath, content string) string {
	clean := filepath.ToSlash(filepath.Clean(reproPath))
	if !strings.HasSuffix(clean, "_test.go") {
		return clean
	}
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
