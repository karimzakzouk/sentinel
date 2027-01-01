package forge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// RepoRef is a parsed git repository reference preserving multi-segment namespaces
// (such as GitLab subgroups: group/subgroup/repo).
type RepoRef struct {
	Scheme string
	Host   string
	Origin string // e.g. "https://gitlab.example.com"
	Owner  string // e.g. "org" or "org/team/subteam"
	Repo   string // e.g. "payments"
}

// ParseRepoURL parses HTTPS, HTTP, SSH (ssh://...), or SCP-style (git@host:a/b/c.git) repo URLs.
func ParseRepoURL(repoURL string) (RepoRef, error) {
	raw := strings.TrimSpace(repoURL)
	if raw == "" {
		return RepoRef{}, fmt.Errorf("empty repository URL")
	}

	var scheme, host, path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return RepoRef{}, fmt.Errorf("parse repo url %q: %w", repoURL, err)
		}
		scheme = strings.ToLower(u.Scheme)
		host = u.Host
		path = u.Path
	} else if at := strings.Index(raw, "@"); at >= 0 {
		// SCP-style: git@host:owner/sub/repo.git
		rest := raw[at+1:]
		colon := strings.Index(rest, ":")
		if colon < 0 {
			return RepoRef{}, fmt.Errorf("invalid scp repo url %q", repoURL)
		}
		scheme = "https"
		host = rest[:colon]
		path = rest[colon+1:]
	} else {
		return RepoRef{}, fmt.Errorf("unsupported repo url format %q", repoURL)
	}

	if scheme == "ssh" || scheme == "git" {
		scheme = "https"
	}
	trimmed := strings.Trim(strings.TrimSuffix(path, ".git"), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 {
		return RepoRef{}, fmt.Errorf("cannot extract owner/repo from %q", repoURL)
	}
	repo := parts[len(parts)-1]
	owner := strings.Join(parts[:len(parts)-1], "/")
	origin := ""
	if host != "" {
		origin = fmt.Sprintf("%s://%s", scheme, host)
	}
	return RepoRef{
		Scheme: scheme,
		Host:   strings.ToLower(host),
		Origin: origin,
		Owner:  owner,
		Repo:   repo,
	}, nil
}

// GitAuthHeader returns the full HTTP Authorization header value for git clone/push
// tailored to each forge's credential convention.
func GitAuthHeader(provider, token string) string {
	if token == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gitlab":
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+token))
	case "gitea", "forgejo":
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("token:"+token))
	case "bitbucket":
		if strings.Contains(token, ":") {
			return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(token))
		}
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-token-auth:"+token))
	default: // github
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
	}
}

// DetectForge determines the forge provider ("github", "gitlab", "gitea", "bitbucket")
// and API base URL for repoURL. Explicit config overrides take precedence; otherwise
// well-known hosts are matched and self-hosted origins are probed via their API endpoints.
func DetectForge(ctx context.Context, repoURL, explicitProvider, explicitBaseURL, token string, client *http.Client) (provider, baseURL string) {
	prov := strings.ToLower(strings.TrimSpace(explicitProvider))
	if prov == "forgejo" {
		prov = "gitea"
	}
	base := strings.TrimRight(strings.TrimSpace(explicitBaseURL), "/")

	ref, err := ParseRepoURL(repoURL)
	if prov != "" && prov != "auto" {
		if base == "" {
			base = defaultBaseURLFor(prov, ref.Origin)
		}
		return prov, base
	}

	if err == nil {
		hostOnly := ref.Host
		if idx := strings.Index(hostOnly, ":"); idx >= 0 {
			hostOnly = hostOnly[:idx]
		}
		switch hostOnly {
		case "github.com":
			return "github", firstNonEmpty(base, "https://api.github.com")
		case "gitlab.com":
			return "gitlab", firstNonEmpty(base, "https://gitlab.com/api/v4")
		case "bitbucket.org":
			return "bitbucket", firstNonEmpty(base, "https://api.bitbucket.org/2.0")
		case "gitea.com", "codeberg.org":
			return "gitea", firstNonEmpty(base, ref.Origin+"/api/v1")
		}
		// Self-hosted or custom origin: probe API endpoints deterministically.
		if ref.Origin != "" {
			if p, b := probeForgeOrigin(ctx, ref.Origin, token, client); p != "" {
				return p, firstNonEmpty(base, b)
			}
		}
	}

	return "github", firstNonEmpty(base, "https://api.github.com")
}

func defaultBaseURLFor(prov, origin string) string {
	switch prov {
	case "gitlab":
		if origin != "" && !strings.Contains(origin, "gitlab.com") {
			return origin + "/api/v4"
		}
		return "https://gitlab.com/api/v4"
	case "gitea", "forgejo":
		if origin != "" {
			return origin + "/api/v1"
		}
		return "https://gitea.com/api/v1"
	case "bitbucket":
		if origin != "" && !strings.Contains(origin, "bitbucket.org") {
			return origin + "/2.0"
		}
		return "https://api.bitbucket.org/2.0"
	default:
		if origin != "" && !strings.Contains(origin, "github.com") {
			return origin + "/api/v3"
		}
		return "https://api.github.com"
	}
}

func probeForgeOrigin(ctx context.Context, origin, token string, client *http.Client) (string, string) {
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	probe := func(path string, authHeader string) (int, http.Header, []byte, error) {
		pCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(pCtx, http.MethodGet, origin+path, nil)
		if err != nil {
			return 0, nil, nil, err
		}
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, resp.Header, body, nil
	}

	// 1. GitLab: /api/v4/version (or X-Gitlab-Meta header)
	glAuth := ""
	if token != "" {
		glAuth = "Bearer " + token
	}
	if status, hdr, body, err := probe("/api/v4/version", glAuth); err == nil {
		if hdr.Get("X-Gitlab-Meta") != "" || (status == 200 && hasJSONKeys(body, "version", "revision")) || (status == 401 && strings.Contains(strings.ToLower(string(body)), "gitlab")) {
			return "gitlab", origin + "/api/v4"
		}
	}

	// 2. Gitea / Forgejo: /api/v1/version
	gtAuth := ""
	if token != "" {
		gtAuth = "token " + token
	}
	if status, hdr, body, err := probe("/api/v1/version", gtAuth); err == nil {
		if hdr.Get("X-Gitea-Version") != "" || hdr.Get("X-Forgejo-Version") != "" || (status == 200 && hasJSONKeys(body, "version")) {
			return "gitea", origin + "/api/v1"
		}
	}

	// 3. GitHub Enterprise: /api/v3/meta or /api/v3
	ghAuth := ""
	if token != "" {
		ghAuth = "Bearer " + token
	}
	if status, hdr, body, err := probe("/api/v3/meta", ghAuth); err == nil {
		if hdr.Get("X-GitHub-Request-Id") != "" || (status == 200 && (hasJSONKeys(body, "verifiable_password_authentication") || hasJSONKeys(body, "current_user_url"))) {
			return "github", origin + "/api/v3"
		}
	}

	// 4. Bitbucket: /2.0/repositories
	if status, hdr, body, err := probe("/2.0/repositories", ""); err == nil {
		if strings.Contains(strings.ToLower(hdr.Get("Server")), "bitbucket") || (status == 200 && hasJSONKeys(body, "values", "pagelen")) {
			return "bitbucket", origin + "/2.0"
		}
	}

	return "", ""
}

func hasJSONKeys(body []byte, keys ...string) bool {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return false
	}
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
