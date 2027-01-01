package forge_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/forge"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestParseRepoURL_SubgroupsAndSSH(t *testing.T) {
	cases := []struct {
		url   string
		owner string
		repo  string
		host  string
	}{
		{"https://gitlab.example.com/org/team/sub/payments.git", "org/team/sub", "payments", "gitlab.example.com"},
		{"git@github.com:acme/api.git", "acme", "api", "github.com"},
		{"ssh://git@gitea.local:2222/ops/infra", "ops", "infra", "gitea.local:2222"},
	}
	for _, tc := range cases {
		ref, err := forge.ParseRepoURL(tc.url)
		if err != nil {
			t.Fatalf("ParseRepoURL(%q): %v", tc.url, err)
		}
		if ref.Owner != tc.owner || ref.Repo != tc.repo || ref.Host != tc.host {
			t.Fatalf("ParseRepoURL(%q) = %+v, want owner=%q repo=%q host=%q", tc.url, ref, tc.owner, tc.repo, tc.host)
		}
	}
}

func TestGitAuthHeader_Formats(t *testing.T) {
	check := func(prov, tok, wantPlain string) {
		t.Helper()
		hdr := forge.GitAuthHeader(prov, tok)
		want := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(wantPlain))
		if hdr != want {
			t.Fatalf("GitAuthHeader(%q) = %q, want %q", prov, hdr, want)
		}
	}
	check("github", "tok1", "x-access-token:tok1")
	check("gitlab", "tok2", "oauth2:tok2")
	check("gitea", "tok3", "token:tok3")
	check("bitbucket", "tok4", "x-token-auth:tok4")
	check("bitbucket", "user:apppass", "user:apppass")
}

func TestDetectForge_ProbesSelfHostedGitLabAndGiteaAndBitbucket(t *testing.T) {
	ctx := context.Background()

	// 1. Self-hosted GitLab with subgroup MR + default_branch
	var gotGitLabPath string
	glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/version":
			w.Header().Set("X-Gitlab-Meta", "1")
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "17.0", "revision": "abc"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.RawPath, "/api/v4/projects/"):
			_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "develop"})
		case r.Method == http.MethodPost && strings.Contains(r.URL.RawPath, "/merge_requests"):
			gotGitLabPath = r.URL.RawPath
			_ = json.NewEncoder(w).Encode(map[string]any{"iid": 42, "web_url": "https://gl/mr/42"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer glSrv.Close()

	baseClient := forge.NewHTTPClient(config.ForgeConfig{Provider: "auto"}).WithHTTPClient(glSrv.Client())
	glClient := baseClient.ForRepo(ctx, glSrv.URL+"/org/team/payments.git")
	if glClient.Provider() != "gitlab" {
		t.Fatalf("expected gitlab, got %q", glClient.Provider())
	}
	br, err := glClient.DefaultBranch(ctx, "org/team", "payments")
	if err != nil || br != "develop" {
		t.Fatalf("expected gitlab default_branch=develop, got (%q, %v)", br, err)
	}
	pr, err := glClient.CreatePullRequest(ctx, forge.PullRequestInput{
		Owner: "org/team", Repo: "payments", Title: "fix", HeadBranch: "fix/1", BaseBranch: br, VerificationTier: core.TierASealedDifferential,
	})
	if err != nil || pr.Number != 42 {
		t.Fatalf("gitlab MR failed: %+v err=%v", pr, err)
	}
	if !strings.Contains(gotGitLabPath, "org%2Fteam%2Fpayments") {
		t.Fatalf("expected URL-encoded GitLab subgroup path, got %q", gotGitLabPath)
	}

	// 2. Self-hosted Forgejo/Gitea
	gtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			w.Header().Set("X-Forgejo-Version", "7.0")
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "7.0"})
			return
		}
		http.NotFound(w, r)
	}))
	defer gtSrv.Close()

	gtClient := baseClient.ForRepo(ctx, gtSrv.URL+"/ops/svc")
	if gtClient.Provider() != "gitea" || gtClient.BaseURL() != gtSrv.URL+"/api/v1" {
		t.Fatalf("expected gitea detection, got prov=%q base=%q", gtClient.Provider(), gtClient.BaseURL())
	}

	// 3. Bitbucket PR + mainbranch
	bbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/2.0/repositories/ws/app":
			_ = json.NewEncoder(w).Encode(map[string]any{"mainbranch": map[string]string{"name": "master"}})
		case r.Method == http.MethodPost && r.URL.Path == "/2.0/repositories/ws/app/pullrequests":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 9, "links": map[string]any{"html": map[string]string{"href": "https://bb/pr/9"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer bbSrv.Close()

	bbClient := forge.NewHTTPClient(config.ForgeConfig{Provider: "bitbucket", BaseURL: bbSrv.URL + "/2.0"}).WithHTTPClient(bbSrv.Client())
	bbBr, err := bbClient.DefaultBranch(ctx, "ws", "app")
	if err != nil || bbBr != "master" {
		t.Fatalf("expected bitbucket mainbranch=master, got (%q, %v)", bbBr, err)
	}
	bbPR, err := bbClient.CreatePullRequest(ctx, forge.PullRequestInput{
		Owner: "ws", Repo: "app", Title: "fix", HeadBranch: "fix/1", BaseBranch: bbBr,
	})
	if err != nil || bbPR.Number != 9 || bbPR.URL != "https://bb/pr/9" {
		t.Fatalf("bitbucket PR failed: %+v err=%v", bbPR, err)
	}
}
