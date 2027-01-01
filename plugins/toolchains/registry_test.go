package toolchains

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultBundle_DetectsAllNineMarketlyLanguages(t *testing.T) {
	reg, err := DefaultRegistry(nil, nil)
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	cases := []struct {
		service  string
		marker   string
		wantName string
		wantCmd0 string
	}{
		{"search-api (Rust)", "Cargo.toml", "rust", "cargo"},
		{"analytics-worker (Ruby)", "Gemfile", "ruby", "bundle"},
		{"shipping-api (Java Maven)", "pom.xml", "java", "mvn"},
		{"user-api (TS/Node)", "package.json", "node", "npm"},
		{"recommendation-engine (C++)", "CMakeLists.txt", "cpp", "ctest"},
		{"checkout-api (Python pyproject)", "pyproject.toml", "python", "pytest"},
		{"notification-worker (Python reqs)", "requirements.txt", "python", "pytest"},
		{"payments-api (Go)", "go.mod", "go", "go"},
		{"inventory-api (Go)", "go.mod", "go", "go"},
	}
	for _, tc := range cases {
		t.Run(tc.service, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.marker), []byte("# marker\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			projects, err := reg.ResolveForPaths(dir, nil)
			if err != nil {
				t.Fatalf("ResolveForPaths: %v", err)
			}
			if len(projects) != 1 {
				t.Fatalf("got %d projects, want 1", len(projects))
			}
			if projects[0].Toolchain.Metadata.Name != tc.wantName {
				t.Fatalf("toolchain = %q, want %q", projects[0].Toolchain.Metadata.Name, tc.wantName)
			}
			if len(projects[0].Toolchain.Spec.TestCommands) == 0 || projects[0].Toolchain.Spec.TestCommands[0][0] != tc.wantCmd0 {
				t.Fatalf("test_commands = %v, want cmd[0]=%q", projects[0].Toolchain.Spec.TestCommands, tc.wantCmd0)
			}
			if projects[0].Source != "builtin" {
				t.Fatalf("source = %q, want builtin", projects[0].Source)
			}
		})
	}
}

func TestRegistry_UserAddedLanguageViaConfigOnly(t *testing.T) {
	yamlCfg := []byte(`
apiVersion: sentinel.io/v1alpha1
kind: ToolchainDefinition
metadata:
  name: elixir
spec:
  priority: 95
  markers:
    - mix.exs
  test_commands:
    - ["mix", "test"]
  test_file_globs:
    - "**/test/**/*_test.exs"
  skip_patterns:
    - '(?i)@tag\s+:skip'
  sandbox_image: "elixir:1.17-alpine"
`)
	parsed, err := ParseYAML(yamlCfg)
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	reg, err := DefaultRegistry(parsed, nil)
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "mix.exs"), []byte("defmodule App.MixProject do end\n"), 0o644)

	projects, err := reg.ResolveForPaths(dir, []string{"lib/app.ex"})
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects=%+v err=%v", projects, err)
	}
	if projects[0].Toolchain.Metadata.Name != "elixir" || projects[0].Source != "cluster" {
		t.Fatalf("got name=%q source=%q, want elixir/cluster", projects[0].Toolchain.Metadata.Name, projects[0].Source)
	}
	if !projects[0].Toolchain.IsTestFile("test/app_test.exs") {
		t.Fatalf("expected test/app_test.exs to match elixir test_file_globs")
	}
	if !projects[0].Toolchain.MatchesSkipPattern("@tag :skip") {
		t.Fatalf("expected @tag :skip to match elixir skip_patterns")
	}
}

func TestRegistry_Precedence_RepoBeatsClusterBeatsBuiltin(t *testing.T) {
	clusterOverride := []ToolchainDefinition{{
		APIVersion: "sentinel.io/v1alpha1",
		Kind:       "ToolchainDefinition",
		Metadata:   ToolchainMetadata{Name: "python"},
		Spec: ToolchainSpec{
			Priority:     90,
			Markers:      []string{"pyproject.toml"},
			TestCommands: [][]string{{"uv", "run", "pytest"}},
			SandboxImage: "ghcr.io/org/python-uv:3.12",
		},
	}}
	reg, err := DefaultRegistry(clusterOverride, nil)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte("[project]\nname=\"svc\"\n"), 0o644)

	// 1. Without .sentinel.yaml -> cluster override beats builtin
	p1, err := reg.ResolveForPaths(dir, []string{"app/main.py"})
	if err != nil || len(p1) != 1 {
		t.Fatalf("p1=%+v err=%v", p1, err)
	}
	if p1[0].Source != "cluster" || p1[0].Toolchain.Spec.TestCommands[0][0] != "uv" {
		t.Fatalf("expected cluster override (uv), got source=%q cmds=%v", p1[0].Source, p1[0].Toolchain.Spec.TestCommands)
	}

	// 2. With .sentinel.yaml -> repo config beats cluster override
	_ = os.WriteFile(filepath.Join(dir, ".sentinel.yaml"), []byte("test_command: [\"make\", \"unit-test\"]\nsandbox_image: \"custom/py:1\"\n"), 0o644)
	p2, err := reg.ResolveForPaths(dir, []string{"app/main.py"})
	if err != nil || len(p2) != 1 {
		t.Fatalf("p2=%+v err=%v", p2, err)
	}
	if p2[0].Source != "repo" || p2[0].Toolchain.Spec.TestCommands[0][0] != "make" || p2[0].Toolchain.Spec.SandboxImage != "custom/py:1" {
		t.Fatalf("expected repo override (make), got source=%q cmds=%v img=%q", p2[0].Source, p2[0].Toolchain.Spec.TestCommands, p2[0].Toolchain.Spec.SandboxImage)
	}
}

func TestRegistry_PolyglotMonorepo(t *testing.T) {
	reg, err := DefaultRegistry(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "services", "payments", "pkg"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "services", "checkout", "app"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "services", "payments", "go.mod"), []byte("module payments\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "services", "checkout", "pyproject.toml"), []byte("[project]\nname=\"checkout\"\n"), 0o644)

	// Touching only Go subproject
	goOnly, err := reg.ResolveForPaths(root, []string{"services/payments/pkg/handler.go"})
	if err != nil || len(goOnly) != 1 || goOnly[0].Subdir != "services/payments" || goOnly[0].Toolchain.Metadata.Name != "go" {
		t.Fatalf("goOnly = %+v, err=%v", goOnly, err)
	}

	// Touching both subprojects resolves both independently
	both, err := reg.ResolveForPaths(root, []string{
		"services/payments/pkg/handler.go",
		"services/checkout/app/clients.py",
	})
	if err != nil || len(both) != 2 {
		t.Fatalf("both = %+v, err=%v", both, err)
	}
	got := map[string]string{}
	for _, p := range both {
		got[p.Subdir] = p.Toolchain.Metadata.Name
	}
	if got["services/payments"] != "go" || got["services/checkout"] != "python" {
		t.Fatalf("unexpected monorepo resolution: %+v", got)
	}
}

func TestMatchGlob_ProperGlobNotSubstrings(t *testing.T) {
	reg, err := DefaultRegistry(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	shouldMatch := []string{
		"pkg/handler_test.go",
		"tests/test_checkout.py",
		"test_root.py",
		"app/service_test.py",
		"src/components/Button.test.tsx",
		"src/__tests__/login.ts",
		"tests/integration.rs",
		"src/test/java/com/acme/QuoteTest.java",
		"spec/workers/payment_spec.rb",
		"tests/cache_test.cpp",
	}
	for _, p := range shouldMatch {
		if !reg.IsTestFile(p) {
			t.Errorf("expected %q to match as test file", p)
		}
	}
	shouldNotMatch := []string{
		"src/latest_handler.py",
		"app/contest_service.py",
		"pkg/attest_go.go",
		"src/protest.ts",
		"src/main/java/com/acme/Testimony.java",
	}
	for _, p := range shouldNotMatch {
		if reg.IsTestFile(p) {
			t.Errorf("expected %q NOT to match as test file (no substring matching)", p)
		}
	}
}
