package discovery

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

func TestParseDockerfileImage_PrefersBuilderStageOverRuntime(t *testing.T) {
	cases := []struct {
		name, df, want string
	}{
		{
			name: "go builder + alpine runtime",
			df:   "FROM golang:1.22-alpine AS builder\nRUN go build\nFROM alpine:3.20 AS runtime\n",
			want: "golang:1.22-alpine",
		},
		{
			name: "maven builder + jre runtime",
			df:   "FROM maven:3.9-eclipse-temurin-21 AS builder\nFROM eclipse-temurin:21-jre AS runtime\n",
			want: "maven:3.9-eclipse-temurin-21",
		},
		{
			name: "arg expansion + platform flag",
			df:   "ARG RUBY_VER=3.3\nFROM --platform=linux/amd64 ruby:${RUBY_VER}-slim AS build\nFROM debian:bookworm-slim\n",
			want: "ruby:3.3-slim",
		},
		{
			name: "unnamed multi-stage prefers first non-scratch",
			df:   "FROM rust:1.78-bookworm\nFROM debian:bookworm-slim\n",
			want: "rust:1.78-bookworm",
		},
	}
	for _, c := range cases {
		if got := parseDockerfileImage(c.df); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestParseDockerfileBuilderSetup_ExtractsOSPackagesOnlyFromBuilder(t *testing.T) {
	df := strings.Join([]string{
		"FROM ruby:3.3-slim AS builder",
		"RUN apt-get update \\",
		"    && apt-get install -y --no-install-recommends build-essential libpq-dev \\",
		"    && rm -rf /var/lib/apt/lists/*",
		"RUN bundle install",
		"FROM ruby:3.3-slim AS runtime",
		"RUN apt-get update && apt-get install -y libpq5",
	}, "\n")
	setup := parseDockerfileBuilderSetup(df)
	if len(setup) != 1 {
		t.Fatalf("expected 1 builder OS setup command, got %d: %v", len(setup), setup)
	}
	if !strings.Contains(strings.Join(setup[0], " "), "build-essential libpq-dev") {
		t.Fatalf("unexpected setup command: %v", setup[0])
	}
}

func TestParseGitHubActionsWorkflow_CollectsSetupAndRanksTestsAheadOfLinters(t *testing.T) {
	wf := strings.Join([]string{
		"name: CI",
		"jobs:",
		"  test:",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - uses: actions/checkout@v4",
		"      - uses: ruby/setup-ruby@v1",
		"        with:",
		"          ruby-version: \"3.3\"",
		"          bundler-cache: true",
		"      - name: RuboCop",
		"        run: bundle exec rubocop --fail-level warning || true",
		"      - name: Test",
		"        run: bundle exec rspec spec --format documentation",
	}, "\n")
	cands := parseGitHubActionsWorkflow(".github/workflows/ci.yml", wf, "ruby:3.3-slim", [][]string{{"sh", "-c", "apt-get install -y build-essential"}})
	if len(cands) < 2 {
		t.Fatalf("expected at least 2 candidates, got %d", len(cands))
	}
	if strings.Join(cands[0].TestCommand, " ") != "bundle exec rspec spec --format documentation" {
		t.Fatalf("expected rspec first, got %v", cands[0].TestCommand)
	}
	if len(cands[0].SetupCommands) != 2 {
		t.Fatalf("expected dockerfile setup + bundle install, got %v", cands[0].SetupCommands)
	}
	if cands[1].TestCommand[0] != "sh" || cands[1].TestCommand[1] != "-c" {
		t.Fatalf("expected shell-operator command wrapped in sh -c, got %v", cands[1].TestCommand)
	}
}

type fakeNoTestsSandbox struct {
	exitCode int
	out      string
}

func (f *fakeNoTestsSandbox) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "sandbox-k8s", Version: "3.0.0", Capabilities: []string{"sandbox"}}
}
func (f *fakeNoTestsSandbox) Health(context.Context) error { return nil }
func (f *fakeNoTestsSandbox) Close() error                 { return nil }
func (f *fakeNoTestsSandbox) Run(_ context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	return core.SandboxRunResult{RunID: req.RunID, ExitCode: f.exitCode, Stdout: f.out}, nil
}

func TestVerifyCandidate_AcceptsJestNoTestsExitOne(t *testing.T) {
	d := New(&fakeNoTestsSandbox{
		exitCode: 1,
		out:      "No tests found, exiting with code 1\nRun with --passWithNoTests to exit with code 0",
	}, nil, nil)
	ok, cnt, _, reason, _ := d.verifyCandidate(context.Background(), "inc-1-disc-0", t.TempDir(), RecipeCandidate{
		TestCommand:  []string{"npm test"},
		SandboxImage: "node:20-alpine",
	}, 10*time.Second)
	if !ok || cnt != 0 {
		t.Fatalf("expected Jest exit=1 no-tests to verify with baseline 0, got ok=%v cnt=%d reason=%q", ok, cnt, reason)
	}
}
