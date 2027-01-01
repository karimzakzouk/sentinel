package toolchains

import (
	"bytes"
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

//go:embed definitions/*.yaml
var builtinFS embed.FS

// ToolchainDefinition is a declarative YAML definition of how to detect, test,
// and anti-gaming-audit a language or build system. Zero language tables live in Go code.
type ToolchainDefinition struct {
	APIVersion string            `yaml:"apiVersion" json:"apiVersion"`
	Kind       string            `yaml:"kind" json:"kind"`
	Metadata   ToolchainMetadata `yaml:"metadata" json:"metadata"`
	Spec       ToolchainSpec     `yaml:"spec" json:"spec"`
}

type ToolchainMetadata struct {
	Name string `yaml:"name" json:"name"`
}

type DependencyCacheSpec struct {
	Env                  map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Paths                []string          `yaml:"paths,omitempty" json:"paths,omitempty"`
	OfflineErrorPatterns []string          `yaml:"offline_error_patterns,omitempty" json:"offline_error_patterns,omitempty"`
}

type ToolchainSpec struct {
	Priority        int                 `yaml:"priority,omitempty" json:"priority,omitempty"`
	Markers         []string            `yaml:"markers" json:"markers"`
	TestCommands    [][]string          `yaml:"test_commands" json:"test_commands"`
	TestFileGlobs   []string            `yaml:"test_file_globs,omitempty" json:"test_file_globs,omitempty"`
	SkipPatterns    []string            `yaml:"skip_patterns,omitempty" json:"skip_patterns,omitempty"`
	SandboxImage    string              `yaml:"sandbox_image,omitempty" json:"sandbox_image,omitempty"`
	DependencyCache DependencyCacheSpec `yaml:"dependency_cache,omitempty" json:"dependency_cache,omitempty"`
}

// RepoConfig represents an optional repo-level .sentinel.yaml / .sentinel.yml file.
// Repo-declared config has highest precedence, beating cluster config and the default bundle.
type RepoConfig struct {
	Toolchain       string              `yaml:"toolchain,omitempty" json:"toolchain,omitempty"`
	TestCommand     []string            `yaml:"test_command,omitempty" json:"test_command,omitempty"`
	TestCommands    [][]string          `yaml:"test_commands,omitempty" json:"test_commands,omitempty"`
	TestFileGlobs   []string            `yaml:"test_file_globs,omitempty" json:"test_file_globs,omitempty"`
	SkipPatterns    []string            `yaml:"skip_patterns,omitempty" json:"skip_patterns,omitempty"`
	SandboxImage    string              `yaml:"sandbox_image,omitempty" json:"sandbox_image,omitempty"`
	DependencyCache DependencyCacheSpec `yaml:"dependency_cache,omitempty" json:"dependency_cache,omitempty"`
}

// ResolvedProject identifies a concrete subproject directory inside a repository
// and the effective ToolchainDefinition governing it.
type ResolvedProject struct {
	Subdir    string // relative to repoDir ("." for repo root)
	Toolchain ToolchainDefinition
	Source    string // "repo" | "cluster" | "builtin"
}

// Registry holds ordered ToolchainDefinitions with precedence:
// repo .sentinel.yaml > cluster/user overrides > embedded default bundle.
type Registry struct {
	defs    []ToolchainDefinition
	sources map[string]string // name -> "builtin" | "cluster"
}

// LoadBuiltin parses the embedded default YAML bundle (plugins/toolchains/definitions/*.yaml).
func LoadBuiltin() ([]ToolchainDefinition, error) {
	entries, err := builtinFS.ReadDir("definitions")
	if err != nil {
		return nil, err
	}
	var all []ToolchainDefinition
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := builtinFS.ReadFile("definitions/" + e.Name())
		if err != nil {
			return nil, err
		}
		parsed, err := ParseYAML(b)
		if err != nil {
			return nil, fmt.Errorf("builtin toolchain %s: %w", e.Name(), err)
		}
		all = append(all, parsed...)
	}
	return all, nil
}

// LoadDir reads all *.yaml and *.yml ToolchainDefinition files from dir.
func LoadDir(dir string) ([]ToolchainDefinition, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var all []ToolchainDefinition
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		parsed, err := ParseYAML(b)
		if err != nil {
			return nil, fmt.Errorf("toolchain file %s: %w", e.Name(), err)
		}
		all = append(all, parsed...)
	}
	return all, nil
}

// ParseYAML decodes one or more YAML documents into ToolchainDefinitions.
func ParseYAML(data []byte) ([]ToolchainDefinition, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var out []ToolchainDefinition
	for {
		var td ToolchainDefinition
		err := dec.Decode(&td)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(td.Metadata.Name) == "" {
			continue
		}
		out = append(out, td)
	}
	return out, nil
}

// DefaultRegistry loads the embedded default YAML bundle and layers optional cluster/user overrides on top.
// Cluster/user definitions with the same metadata.name override the builtin; new names extend the registry.
func DefaultRegistry(clusterOverrides []ToolchainDefinition, extraDirs []string) (*Registry, error) {
	builtins, err := LoadBuiltin()
	if err != nil {
		return nil, err
	}
	cluster := append([]ToolchainDefinition(nil), clusterOverrides...)
	for _, dir := range extraDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		loaded, err := LoadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("load toolchain dir %s: %w", dir, err)
		}
		cluster = append(cluster, loaded...)
	}
	return NewRegistry(builtins, cluster), nil
}

// NewRegistry constructs a Registry where cluster definitions override builtins by name
// and have priority tie-break preference over builtins.
func NewRegistry(builtins, cluster []ToolchainDefinition) *Registry {
	byName := make(map[string]ToolchainDefinition, len(builtins)+len(cluster))
	sources := make(map[string]string, len(builtins)+len(cluster))
	for _, d := range builtins {
		if d.Metadata.Name == "" {
			continue
		}
		byName[d.Metadata.Name] = d
		sources[d.Metadata.Name] = "builtin"
	}
	for _, d := range cluster {
		if d.Metadata.Name == "" {
			continue
		}
		byName[d.Metadata.Name] = d
		sources[d.Metadata.Name] = "cluster"
	}
	defs := make([]ToolchainDefinition, 0, len(byName))
	for _, d := range byName {
		defs = append(defs, d)
	}
	sort.SliceStable(defs, func(i, j int) bool {
		si := sources[defs[i].Metadata.Name] == "cluster"
		sj := sources[defs[j].Metadata.Name] == "cluster"
		if si != sj {
			return si // cluster overrides beat builtins at equal or unspecified priority
		}
		if defs[i].Spec.Priority != defs[j].Spec.Priority {
			return defs[i].Spec.Priority > defs[j].Spec.Priority
		}
		return defs[i].Metadata.Name < defs[j].Metadata.Name
	})
	return &Registry{defs: defs, sources: sources}
}

func (r *Registry) Definitions() []ToolchainDefinition {
	if r == nil {
		return nil
	}
	out := make([]ToolchainDefinition, len(r.defs))
	copy(out, r.defs)
	return out
}

// ResolveForPaths resolves subproject toolchains for a list of changed paths (relative to repoDir).
// For polyglot monorepos, each changed path walks up to its nearest enclosing subproject root
// (marked by .sentinel.yaml/.sentinel.yml or any registered toolchain marker).
// If changedPaths is empty, resolves against repoDir itself.
func (r *Registry) ResolveForPaths(repoDir string, changedPaths []string) ([]ResolvedProject, error) {
	if len(changedPaths) == 0 {
		if rp, ok, err := r.resolveDir(repoDir, "."); err != nil {
			return nil, err
		} else if ok {
			return []ResolvedProject{rp}, nil
		}
		return nil, nil
	}

	seen := make(map[string]bool)
	var projects []ResolvedProject
	for _, rawPath := range changedPaths {
		clean := filepath.Clean(filepath.FromSlash(strings.TrimSpace(rawPath)))
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
			continue
		}
		dir := filepath.Dir(clean)
		for {
			rp, ok, err := r.resolveDir(repoDir, dir)
			if err != nil {
				return nil, err
			}
			if ok {
				key := filepath.ToSlash(rp.Subdir) + "::" + rp.Toolchain.Metadata.Name
				if !seen[key] {
					seen[key] = true
					projects = append(projects, rp)
				}
				break
			}
			if dir == "." || dir == string(filepath.Separator) || dir == "" {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if len(projects) == 0 {
		if rp, ok, err := r.resolveDir(repoDir, "."); err != nil {
			return nil, err
		} else if ok {
			return []ResolvedProject{rp}, nil
		}
	}
	return projects, nil
}

func (r *Registry) resolveDir(repoDir, relDir string) (ResolvedProject, bool, error) {
	absDir := repoDir
	if relDir != "." && relDir != "" {
		absDir = filepath.Join(repoDir, relDir)
	}
	normSubdir := filepath.ToSlash(filepath.Clean(relDir))
	if normSubdir == "" {
		normSubdir = "."
	}

	// Base match from cluster/builtin registry.
	var matched *ToolchainDefinition
	matchedSource := ""
	if r != nil {
		for i := range r.defs {
			if dirMatchesMarkers(absDir, r.defs[i].Spec.Markers) {
				cp := r.defs[i]
				matched = &cp
				matchedSource = r.sources[cp.Metadata.Name]
				break
			}
		}
	}

	// Precedence 1: repo-declared .sentinel.yaml / .sentinel.yml in this directory.
	repoCfg, hasRepoCfg, err := loadRepoConfig(absDir)
	if err != nil {
		return ResolvedProject{}, false, err
	}
	if hasRepoCfg {
		base := ToolchainDefinition{
			APIVersion: "sentinel.io/v1alpha1",
			Kind:       "ToolchainDefinition",
			Metadata:   ToolchainMetadata{Name: "repo-declared"},
		}
		if repoCfg.Toolchain != "" && r != nil {
			for _, d := range r.defs {
				if d.Metadata.Name == repoCfg.Toolchain {
					base = d
					break
				}
			}
		} else if matched != nil {
			base = *matched
		}
		if len(repoCfg.TestCommand) > 0 {
			base.Spec.TestCommands = [][]string{repoCfg.TestCommand}
		} else if len(repoCfg.TestCommands) > 0 {
			base.Spec.TestCommands = repoCfg.TestCommands
		}
		if len(repoCfg.TestFileGlobs) > 0 {
			base.Spec.TestFileGlobs = repoCfg.TestFileGlobs
		}
		if len(repoCfg.SkipPatterns) > 0 {
			base.Spec.SkipPatterns = repoCfg.SkipPatterns
		}
		if repoCfg.SandboxImage != "" {
			base.Spec.SandboxImage = repoCfg.SandboxImage
		}
		if len(repoCfg.DependencyCache.Env) > 0 {
			base.Spec.DependencyCache.Env = repoCfg.DependencyCache.Env
		}
		if len(repoCfg.DependencyCache.OfflineErrorPatterns) > 0 {
			base.Spec.DependencyCache.OfflineErrorPatterns = repoCfg.DependencyCache.OfflineErrorPatterns
		}
		return ResolvedProject{Subdir: normSubdir, Toolchain: base, Source: "repo"}, true, nil
	}

	if matched != nil {
		return ResolvedProject{Subdir: normSubdir, Toolchain: *matched, Source: matchedSource}, true, nil
	}
	return ResolvedProject{}, false, nil
}

func loadRepoConfig(absDir string) (RepoConfig, bool, error) {
	for _, name := range []string{".sentinel.yaml", ".sentinel.yml"} {
		p := filepath.Join(absDir, name)
		b, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return RepoConfig{}, false, err
		}
		var rc RepoConfig
		if err := yaml.Unmarshal(b, &rc); err != nil {
			return RepoConfig{}, false, fmt.Errorf("parse %s: %w", p, err)
		}
		return rc, true, nil
	}
	return RepoConfig{}, false, nil
}

func dirMatchesMarkers(absDir string, markers []string) bool {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return false
	}
	for _, marker := range markers {
		marker = strings.TrimSpace(marker)
		if marker == "" {
			continue
		}
		if strings.Contains(marker, "/") {
			if _, err := os.Stat(filepath.Join(absDir, filepath.FromSlash(marker))); err == nil {
				return true
			}
			continue
		}
		for _, e := range entries {
			if ok, _ := filepath.Match(marker, e.Name()); ok {
				return true
			}
		}
	}
	return false
}

// IsTestFile checks whether relPath matches any test_file_globs across the registry.
func (r *Registry) IsTestFile(relPath string) bool {
	if r == nil {
		return false
	}
	for _, d := range r.defs {
		if d.IsTestFile(relPath) {
			return true
		}
	}
	return false
}

// IsTestFile checks whether relPath matches any of this toolchain's test_file_globs.
func (t ToolchainDefinition) IsTestFile(relPath string) bool {
	for _, g := range t.Spec.TestFileGlobs {
		if MatchGlob(g, relPath) {
			return true
		}
	}
	return false
}

// MatchesSkipPattern checks whether text matches any of this toolchain's skip_patterns.
func (t ToolchainDefinition) MatchesSkipPattern(text string) bool {
	for _, pat := range t.Spec.SkipPatterns {
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// MatchesSkipPattern checks whether text matches any skip_pattern across the registry.
func (r *Registry) MatchesSkipPattern(text string) bool {
	if r == nil {
		return false
	}
	for _, d := range r.defs {
		if d.MatchesSkipPattern(text) {
			return true
		}
	}
	return false
}

// MatchesOfflineError checks whether output matches any configured offline_error_patterns.
func (t ToolchainDefinition) MatchesOfflineError(out string) bool {
	lower := strings.ToLower(out)
	for _, pat := range t.Spec.DependencyCache.OfflineErrorPatterns {
		if pat != "" && strings.Contains(lower, strings.ToLower(pat)) {
			return true
		}
	}
	return false
}

// MatchGlob performs proper path-segment glob matching supporting '**', '*', and '?'.
// Never falls back to substring matching.
func MatchGlob(pattern, target string) bool {
	p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(pattern)))
	t := filepath.ToSlash(filepath.Clean(strings.TrimSpace(target)))
	t = strings.TrimPrefix(t, "./")
	p = strings.TrimPrefix(p, "./")
	pSegs := strings.Split(p, "/")
	tSegs := strings.Split(t, "/")
	return matchSegments(pSegs, tSegs)
}

func matchSegments(pSegs, tSegs []string) bool {
	for len(pSegs) > 0 {
		if pSegs[0] == "**" {
			// '**' matches zero or more path segments.
			rest := pSegs[1:]
			if len(rest) == 0 {
				return true
			}
			for i := 0; i <= len(tSegs); i++ {
				if matchSegments(rest, tSegs[i:]) {
					return true
				}
			}
			return false
		}
		if len(tSegs) == 0 {
			return false
		}
		ok, err := filepath.Match(pSegs[0], tSegs[0])
		if err != nil || !ok {
			return false
		}
		pSegs = pSegs[1:]
		tSegs = tSegs[1:]
	}
	return len(tSegs) == 0
}
