package forge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

type PullRequestInput struct {
	Owner            string
	Repo             string
	Title            string
	Body             string
	HeadBranch       string
	BaseBranch       string
	Draft            bool
	VerificationTier core.VerificationTier
}

type PullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
}

// Client is the swappable Git Forge interface (GitHub, GitLab, Gitea/Forgejo, Bitbucket).
type Client interface {
	CreatePullRequest(ctx context.Context, in PullRequestInput) (PullRequest, error)
}

// DiscoveryClient is an optional extension implemented by HTTPClient for per-repo
// forge auto-detection and default-branch queries.
type DiscoveryClient interface {
	ForRepo(ctx context.Context, repoURL string) *HTTPClient
	DefaultBranch(ctx context.Context, owner, repo string) (string, error)
	Provider() string
}

type HTTPClient struct {
	provider        string
	explicitProv    string
	explicitBaseURL string
	baseURL         string
	token           string
	httpClient      *http.Client
}

func NewHTTPClient(cfg config.ForgeConfig) *HTTPClient {
	explicitProv := strings.ToLower(strings.TrimSpace(cfg.Provider))
	prov := explicitProv
	if prov == "" || prov == "auto" {
		prov = "github"
	}
	if prov == "forgejo" {
		prov = "gitea"
	}
	explicitBase := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	baseURL := explicitBase
	if baseURL == "" {
		baseURL = defaultBaseURLFor(prov, "")
	}
	tok := ""
	if cfg.TokenEnv != "" {
		tok = os.Getenv(cfg.TokenEnv)
	}
	return &HTTPClient{
		provider:        prov,
		explicitProv:    explicitProv,
		explicitBaseURL: explicitBase,
		baseURL:         baseURL,
		token:           tok,
		httpClient:      &http.Client{Timeout: 30 * time.Second},
	}
}

// WithHTTPClient injects a custom HTTP client (useful in unit tests).
func (c *HTTPClient) WithHTTPClient(hc *http.Client) *HTTPClient {
	if hc != nil {
		c.httpClient = hc
	}
	return c
}

func (c *HTTPClient) Provider() string { return c.provider }
func (c *HTTPClient) BaseURL() string  { return c.baseURL }

// ForRepo returns a client configured for repoURL by auto-detecting the forge
// from the remote host and API probing (while honoring explicit provider/base_url overrides).
func (c *HTTPClient) ForRepo(ctx context.Context, repoURL string) *HTTPClient {
	prov, base := DetectForge(ctx, repoURL, c.explicitProv, c.explicitBaseURL, c.token, c.httpClient)
	return &HTTPClient{
		provider:        prov,
		explicitProv:    c.explicitProv,
		explicitBaseURL: c.explicitBaseURL,
		baseURL:         base,
		token:           c.token,
		httpClient:      c.httpClient,
	}
}

// DefaultBranch queries the forge API for the repository's default branch.
func (c *HTTPClient) DefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	var endpoint string
	switch c.provider {
	case "gitlab":
		project := url.PathEscape(owner + "/" + repo)
		endpoint = fmt.Sprintf("%s/projects/%s", c.baseURL, project)
	case "bitbucket":
		endpoint = fmt.Sprintf("%s/repositories/%s/%s", c.baseURL, owner, repo)
	default: // github, gitea/forgejo
		endpoint = fmt.Sprintf("%s/repos/%s/%s", c.baseURL, owner, repo)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	c.applyAuth(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("forge %s default_branch HTTP %d", c.provider, resp.StatusCode)
	}
	var out struct {
		DefaultBranch string `json:"default_branch"`
		MainBranch    struct {
			Name string `json:"name"`
		} `json:"mainbranch"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.DefaultBranch != "" {
		return out.DefaultBranch, nil
	}
	return out.MainBranch.Name, nil
}

// FormatPRBody stamps the honest VerificationTier clearly at the top of every PR.
func FormatPRBody(tier core.VerificationTier, summary, rootCause, trigger, proofNotes string) string {
	tierLabel := "Tier C — Draft / Unverified (manual review required)"
	switch tier {
	case core.TierASealedDifferential:
		tierLabel = "Tier A — Sealed Differential Proof (base fails with incident signature, patch passes, frozen repo tests pass, diff critic clean)"
	case core.TierBExternalCIOrReplay:
		tierLabel = "Tier B — Sealed Differential + External CI / Traffic Replay Proof"
	}
	return fmt.Sprintf("## Sentinel Verification Tier\n**%s**\n\n## Summary\n%s\n\n## Triggering Change vs. Root Cause\n- **Trigger:** %s\n- **Root Cause Defect:** %s\n\n## Sandbox Proof\n%s\n",
		tierLabel, summary, trigger, rootCause, proofNotes)
}

func (c *HTTPClient) CreatePullRequest(ctx context.Context, in PullRequestInput) (PullRequest, error) {
	if in.BaseBranch == "" {
		in.BaseBranch = "main"
	}
	// Tier C (unverified) MUST always be opened as a Draft PR.
	if in.VerificationTier == core.TierCDraftUnverified {
		in.Draft = true
	}

	var (
		endpoint string
		payload  map[string]any
	)
	switch c.provider {
	case "gitlab":
		// url.PathEscape encodes all "/" including multi-level GitLab subgroups (org/team/sub/repo).
		project := url.PathEscape(in.Owner + "/" + in.Repo)
		endpoint = fmt.Sprintf("%s/projects/%s/merge_requests", c.baseURL, project)
		title := in.Title
		if in.Draft && !strings.HasPrefix(title, "Draft: ") {
			title = "Draft: " + title
		}
		payload = map[string]any{
			"title":         title,
			"description":   in.Body,
			"source_branch": in.HeadBranch,
			"target_branch": in.BaseBranch,
		}
	case "gitea", "forgejo":
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.baseURL, in.Owner, in.Repo)
		title := in.Title
		if in.Draft && !strings.HasPrefix(title, "WIP:") && !strings.HasPrefix(title, "Draft:") {
			title = "WIP: " + title
		}
		payload = map[string]any{
			"title": title,
			"body":  in.Body,
			"head":  in.HeadBranch,
			"base":  in.BaseBranch,
		}
	case "bitbucket":
		endpoint = fmt.Sprintf("%s/repositories/%s/%s/pullrequests", c.baseURL, in.Owner, in.Repo)
		payload = map[string]any{
			"title":       in.Title,
			"description": in.Body,
			"draft":       in.Draft,
			"source":      map[string]any{"branch": map[string]any{"name": in.HeadBranch}},
			"destination": map[string]any{"branch": map[string]any{"name": in.BaseBranch}},
		}
	default: // github
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.baseURL, in.Owner, in.Repo)
		payload = map[string]any{
			"title": in.Title,
			"body":  in.Body,
			"head":  in.HeadBranch,
			"base":  in.BaseBranch,
			"draft": in.Draft,
		}
	}

	b, err := json.Marshal(payload)
	if err != nil {
		return PullRequest{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return PullRequest{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuth(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return PullRequest{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return PullRequest{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PullRequest{}, fmt.Errorf("forge %s HTTP %d: %s", c.provider, resp.StatusCode, string(raw))
	}
	var out struct {
		Number  int    `json:"number"`
		IID     int    `json:"iid"`
		ID      int    `json:"id"`
		HTMLURL string `json:"html_url"`
		WebURL  string `json:"web_url"`
		Links   struct {
			HTML struct {
				Href string `json:"href"`
			} `json:"html"`
		} `json:"links"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return PullRequest{}, err
	}
	pr := PullRequest{Number: out.Number, URL: out.HTMLURL}
	if pr.Number == 0 {
		pr.Number = out.IID
	}
	if pr.Number == 0 {
		pr.Number = out.ID
	}
	if pr.URL == "" {
		pr.URL = out.WebURL
	}
	if pr.URL == "" {
		pr.URL = out.Links.HTML.Href
	}
	return pr, nil
}

func (c *HTTPClient) applyAuth(req *http.Request) {
	if c.provider == "github" {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	if c.token == "" {
		return
	}
	switch c.provider {
	case "gitea", "forgejo":
		req.Header.Set("Authorization", "token "+c.token)
	case "bitbucket":
		if strings.Contains(c.token, ":") {
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.token)))
		} else {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
	default: // github, gitlab
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}
