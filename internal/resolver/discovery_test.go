package resolver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestOCIInspector_BearerAuthAndLabels(t *testing.T) {
	const cfgDigest = "sha256:abc123"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "tok-xyz"})
		case r.URL.Path == "/v2/org/app/manifests/v1.2.3":
			if r.Header.Get("Authorization") != "Bearer tok-xyz" {
				w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:org/app:pull"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mediaType": "application/vnd.oci.image.manifest.v1+json",
				"config":    map[string]string{"digest": cfgDigest},
			})
		case r.URL.Path == "/v2/org/app/blobs/"+cfgDigest:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"config": map[string]any{
					"Labels": map[string]string{
						"org.opencontainers.image.source":   "https://github.com/acme/payments",
						"org.opencontainers.image.revision": "deadbeef1234567890abcdef1234567890abcdef",
						"org.opencontainers.image.ref.name": "release",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	insp := &resolver.OCIInspector{HTTPClient: srv.Client(), SchemeOverride: "http"}
	r := resolver.New(nil).WithOCIInspector(insp)

	src, err := r.ResolveWithContext(context.Background(), core.Entity{ID: "k8s://prod/deployment/pay", Name: "pay"}, host+"/org/app:v1.2.3", nil)
	if err != nil {
		t.Fatalf("ResolveWithContext: %v", err)
	}
	if src.RepoURL != "https://github.com/acme/payments" || src.Commit != "deadbeef1234567890abcdef1234567890abcdef" || src.BaseBranch != "release" || src.Method != "oci_registry" {
		t.Fatalf("unexpected resolved source: %+v", src)
	}
}

func TestResolve_MergesGitOpsAndConfigOverride(t *testing.T) {
	r := resolver.New(map[string]config.RepoRef{
		"prod/web": {RepoURL: "https://gitlab.example.com/team/sub/web", Subdir: "services/web"},
	}).WithOCIInspector(nil)

	ent := core.Entity{ID: "k8s://prod/deployment/web", Scope: "prod", Name: "web"}
	changes := []core.Change{{
		Kind:     "gitops_sync",
		Revision: "1111111111111111111111111111111111111111",
		Labels: map[string]string{
			"repo_url":        "https://gitlab.example.com/other/web",
			"target_revision": "develop",
		},
	}}
	src, err := r.ResolveWithContext(context.Background(), ent, "img:v1-abcdef1", changes)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if src.RepoURL != "https://gitlab.example.com/team/sub/web" {
		t.Fatalf("expected config override repo URL to win, got %q", src.RepoURL)
	}
	if src.BaseBranch != "develop" || src.Subdir != "services/web" {
		t.Fatalf("expected merged baseBranch=develop & subdir=services/web, got %+v", src)
	}
	if len(src.CandidateCommits) != 2 || src.CandidateCommits[0] != "1111111111111111111111111111111111111111" || src.CandidateCommits[1] != "abcdef1" {
		t.Fatalf("expected candidate commits from gitops + tag heuristic, got %+v", src.CandidateCommits)
	}
}

func TestVerifyCommitExistsAndDiscoverRemoteHeadBranch(t *testing.T) {
	ctx := context.Background()
	bare := filepath.Join(t.TempDir(), "remote.git")
	work := filepath.Join(t.TempDir(), "work")
	clone := filepath.Join(t.TempDir(), "clone")

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	_ = os.MkdirAll(bare, 0o755)
	_ = os.MkdirAll(work, 0o755)
	run(bare, "init", "--bare", "-b", "trunk")
	run(work, "init", "-b", "trunk")
	_ = os.WriteFile(filepath.Join(work, "README.md"), []byte("hi\n"), 0o644)
	run(work, "add", ".")
	run(work, "commit", "-m", "init")
	sha := run(work, "rev-parse", "HEAD")
	run(work, "remote", "add", "origin", bare)
	run(work, "push", "-u", "origin", "trunk")
	run(bare, "symbolic-ref", "HEAD", "refs/heads/trunk")

	run(filepath.Dir(clone), "clone", bare, clone)

	if gotSHA, ok := resolver.VerifyCommitExists(ctx, clone, sha[:7]); !ok || gotSHA != sha {
		t.Fatalf("expected short SHA %s to verify as %s, got (%q, %v)", sha[:7], sha, gotSHA, ok)
	}
	if _, ok := resolver.VerifyCommitExists(ctx, clone, "0000000000000000000000000000000000000000"); ok {
		t.Fatalf("expected fake SHA to fail verification")
	}
	if branch := resolver.DiscoverRemoteHeadBranch(ctx, clone); branch != "trunk" {
		t.Fatalf("expected discovered remote HEAD branch 'trunk', got %q", branch)
	}
}
