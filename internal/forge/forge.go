package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

// Client is the swappable Git Forge interface (GitHub, GitLab, Gitea).
type Client interface {
	CreatePullRequest(ctx context.Context, in PullRequestInput) (PullRequest, error)
}

type HTTPClient struct {
	provider   string
	baseURL    string
	token      string
	httpClient *http.Client
}

func NewHTTPClient(cfg config.ForgeConfig) *HTTPClient {
	prov := strings.ToLower(cfg.Provider)
	if prov == "" {
		prov = "github"
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		switch prov {
		case "gitlab":
			baseURL = "https://gitlab.com/api/v4"
		case "gitea":
			baseURL = "https://gitea.com/api/v1"
		default:
			baseURL = "https://api.github.com"
		}
	}
	tok := ""
	if cfg.TokenEnv != "" {
		tok = os.Getenv(cfg.TokenEnv)
	}
	return &HTTPClient{
		provider:   prov,
		baseURL:    baseURL,
		token:      tok,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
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
		authHdr  string
	)
	switch c.provider {
	case "gitlab":
		project := fmt.Sprintf("%s%%2F%s", in.Owner, in.Repo)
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
		authHdr = "Bearer " + c.token
	case "gitea":
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.baseURL, in.Owner, in.Repo)
		payload = map[string]any{
			"title": in.Title,
			"body":  in.Body,
			"head":  in.HeadBranch,
			"base":  in.BaseBranch,
		}
		authHdr = "token " + c.token
	default: // github
		endpoint = fmt.Sprintf("%s/repos/%s/%s/pulls", c.baseURL, in.Owner, in.Repo)
		payload = map[string]any{
			"title": in.Title,
			"body":  in.Body,
			"head":  in.HeadBranch,
			"base":  in.BaseBranch,
			"draft": in.Draft,
		}
		authHdr = "Bearer " + c.token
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
	if c.token != "" {
		req.Header.Set("Authorization", authHdr)
	}
	if c.provider == "github" {
		req.Header.Set("Accept", "application/vnd.github+json")
	}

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
		HTMLURL string `json:"html_url"`
		WebURL  string `json:"web_url"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return PullRequest{}, err
	}
	pr := PullRequest{Number: out.Number, URL: out.HTMLURL}
	if pr.Number == 0 {
		pr.Number = out.IID
	}
	if pr.URL == "" {
		pr.URL = out.WebURL
	}
	return pr, nil
}
