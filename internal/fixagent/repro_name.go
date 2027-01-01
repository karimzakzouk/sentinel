package fixagent

import (
	"path/filepath"
	"strings"
)

type nameConvention struct {
	prefix string // e.g. "test_"
	suffix string // e.g. "_test", ".test", ".spec" (applied to the stem)
}

func conventionOf(base string) (nameConvention, string, bool) {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	switch {
	case strings.HasSuffix(stem, "_test"):
		return nameConvention{suffix: "_test"}, ext, true
	case strings.HasPrefix(stem, "test_") || stem == "test":
		return nameConvention{prefix: "test_"}, ext, true
	case strings.HasSuffix(stem, ".test"):
		return nameConvention{suffix: ".test"}, ext, true
	case strings.HasSuffix(stem, ".spec"):
		return nameConvention{suffix: ".spec"}, ext, true
	}
	return nameConvention{}, ext, false
}

func matchesConvention(base string, c nameConvention) bool {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if c.prefix != "" && !strings.HasPrefix(stem, c.prefix) {
		return false
	}
	if c.suffix != "" && !strings.HasSuffix(stem, c.suffix) {
		return false
	}
	return c.prefix != "" || c.suffix != ""
}

// conformReproTestName renames a proposed reproduction test so that it follows the
// naming convention of the repository's existing test files with the same extension.
// The convention is learned from those files, not from a language table. If the
// proposal already matches, or no convention can be learned, the path is unchanged.
func conformReproTestName(reproPath string, frozen map[string]bool) string {
	if len(frozen) == 0 {
		return reproPath
	}
	dir := filepath.ToSlash(filepath.Dir(reproPath))
	base := filepath.Base(reproPath)
	ext := filepath.Ext(base)

	type key struct {
		c   nameConvention
		ext string
	}
	counts := map[key]int{}
	sameDir := map[key]int{}
	for f, ok := range frozen {
		if !ok {
			continue
		}
		c, e, learned := conventionOf(filepath.Base(f))
		if !learned {
			continue
		}
		k := key{c, e}
		counts[k]++
		if filepath.ToSlash(filepath.Dir(f)) == dir {
			sameDir[k]++
		}
	}
	if len(counts) == 0 {
		return reproPath
	}
	pool := counts
	if len(sameDir) > 0 {
		pool = sameDir
	}
	// Prefer conventions for the same extension.
	best := key{}
	bestN := 0
	for k, n := range pool {
		if k.ext != ext {
			continue
		}
		if n > bestN || (n == bestN && (k.c.suffix+k.c.prefix) < (best.c.suffix+best.c.prefix)) {
			best, bestN = k, n
		}
	}
	if bestN == 0 {
		for k, n := range counts {
			if k.ext != ext {
				continue
			}
			if n > bestN {
				best, bestN = k, n
			}
		}
	}
	if bestN == 0 {
		return reproPath
	}
	if matchesConvention(base, best.c) {
		return reproPath
	}
	stem := strings.TrimSuffix(base, ext)
	newBase := best.c.prefix + stem + best.c.suffix + ext
	if dir == "." || dir == "" {
		return newBase
	}
	return dir + "/" + newBase
}
