package codemap

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodemap_RealFixturesZeroFalseSyntaxErrors(t *testing.T) {
	repos := []string{
		"/workspace/sentinel-v3-fixtures/sentinel-fixture",
		"/workspace/sentinel-v3-fixtures/sentinel-fixture-py",
		"/workspace/sentinel-v3-fixtures/sentinel-fixture-ts",
		"/workspace/sentinel-v3-fixtures/sentinel-fixture-multifile-go",
		"/workspace/sentinel-v3-fixtures/sentinel-fixture-logic-py",
		"/workspace/sentinel-v3-fixtures/sentinel-fixture-regression-ts",
	}
	for _, r := range repos {
		if _, err := os.Stat(r); err != nil {
			continue // skip in CI where /workspace/sentinel-v3-fixtures does not exist
		}
		rm, err := Build(r)
		if err != nil {
			t.Fatalf("%s: Build error: %v", r, err)
		}
		if len(rm.Symbols) == 0 {
			t.Errorf("%s: expected symbols > 0, got 0", r)
		}
		for _, f := range rm.Files {
			b, err := os.ReadFile(filepath.Join(r, f))
			if err != nil {
				continue
			}
			sr := CheckSyntax(f, b)
			if sr.Supported && !sr.Valid {
				t.Errorf("%s/%s (%s): false syntax error: %s", filepath.Base(r), f, sr.Language, sr.FormatErrors())
			}
		}
		t.Logf("%s: files=%d symbols=%d refs=%d", filepath.Base(r), len(rm.Files), len(rm.Symbols), len(rm.References))
	}
}
