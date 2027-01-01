package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OCILabels holds git source metadata discovered from an OCI image's config labels.
type OCILabels struct {
	Source   string
	Revision string
	RefName  string
}

// OCIInspector queries an OCI Distribution v2 registry for an image's config labels.
type OCIInspector struct {
	HTTPClient *http.Client
	// SchemeOverride lets tests target an http:// httptest.Server.
	SchemeOverride string
}

func NewOCIInspector() *OCIInspector {
	return &OCIInspector{
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
	}
}

// InspectImage parses an image reference and fetches org.opencontainers.image.* labels
// from the image's OCI config blob.
func (o *OCIInspector) InspectImage(ctx context.Context, image string) (OCILabels, error) {
	reg, repo, ref, err := parseImageRef(image)
	if err != nil {
		return OCILabels{}, err
	}
	client := o.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	scheme := "https"
	if o.SchemeOverride != "" {
		scheme = o.SchemeOverride
	} else if strings.HasPrefix(reg, "localhost") || strings.HasPrefix(reg, "127.0.0.1") {
		scheme = "http"
	}

	baseURL := fmt.Sprintf("%s://%s", scheme, reg)
	accept := strings.Join([]string{
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json",
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
	}, ", ")

	manifestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, ref)
	raw, bearer, err := o.fetchWithBearer(ctx, client, manifestURL, accept, "")
	if err != nil {
		return OCILabels{}, err
	}

	var mf struct {
		MediaType string `json:"mediaType"`
		Config    struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		return OCILabels{}, fmt.Errorf("decode manifest: %w", err)
	}

	if mf.Config.Digest == "" && len(mf.Manifests) > 0 {
		chosen := mf.Manifests[0].Digest
		for _, m := range mf.Manifests {
			if m.Platform.OS == "linux" && (m.Platform.Architecture == "amd64" || m.Platform.Architecture == "arm64") {
				chosen = m.Digest
				break
			}
		}
		if chosen == "" {
			return OCILabels{}, fmt.Errorf("manifest list had no usable digest")
		}
		subURL := fmt.Sprintf("%s/v2/%s/manifests/%s", baseURL, repo, chosen)
		raw, bearer, err = o.fetchWithBearer(ctx, client, subURL,
			"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json", bearer)
		if err != nil {
			return OCILabels{}, err
		}
		if err := json.Unmarshal(raw, &mf); err != nil {
			return OCILabels{}, fmt.Errorf("decode sub-manifest: %w", err)
		}
	}

	if mf.Config.Digest == "" {
		return OCILabels{}, fmt.Errorf("manifest missing config digest")
	}

	blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", baseURL, repo, mf.Config.Digest)
	cfgRaw, _, err := o.fetchWithBearer(ctx, client, blobURL, "application/vnd.oci.image.config.v1+json, application/json", bearer)
	if err != nil {
		return OCILabels{}, err
	}

	var imgCfg struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := json.Unmarshal(cfgRaw, &imgCfg); err != nil {
		return OCILabels{}, fmt.Errorf("decode image config: %w", err)
	}
	lbl := imgCfg.Config.Labels
	return OCILabels{
		Source:   strings.TrimSpace(lbl["org.opencontainers.image.source"]),
		Revision: strings.TrimSpace(lbl["org.opencontainers.image.revision"]),
		RefName:  strings.TrimSpace(lbl["org.opencontainers.image.ref.name"]),
	}, nil
}

func (o *OCIInspector) fetchWithBearer(ctx context.Context, client *http.Client, targetURL, accept, bearer string) ([]byte, string, error) {
	doReq := func(tok string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return client.Do(req)
	}

	resp, err := doReq(bearer)
	if err != nil {
		return nil, bearer, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("Www-Authenticate")
		_ = resp.Body.Close()
		tok, tErr := exchangeBearerToken(ctx, client, challenge)
		if tErr != nil || tok == "" {
			return nil, bearer, fmt.Errorf("registry auth failed: %v", tErr)
		}
		bearer = tok
		resp, err = doReq(bearer)
		if err != nil {
			return nil, bearer, err
		}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, bearer, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, bearer, fmt.Errorf("registry HTTP %d for %s", resp.StatusCode, targetURL)
	}
	return body, bearer, nil
}

func exchangeBearerToken(ctx context.Context, client *http.Client, challenge string) (string, error) {
	lower := strings.ToLower(strings.TrimSpace(challenge))
	if !strings.HasPrefix(lower, "bearer ") {
		return "", fmt.Errorf("unsupported auth challenge")
	}
	params := parseAuthParams(challenge[len("Bearer "):])
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("missing bearer realm")
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if svc := params["service"]; svc != "" {
		q.Set("service", svc)
	}
	if scope := params["scope"]; scope != "" {
		q.Set("scope", scope)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("token endpoint HTTP %d", resp.StatusCode)
	}
	var out struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", err
	}
	if out.Token != "" {
		return out.Token, nil
	}
	return out.AccessToken, nil
}

func parseAuthParams(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(k))] = strings.Trim(strings.TrimSpace(v), "\"")
	}
	return out
}

// parseImageRef splits an OCI image reference into (registry, repository, reference).
func parseImageRef(image string) (registry, repo, ref string, err error) {
	image = strings.TrimSpace(image)
	if image == "" {
		return "", "", "", fmt.Errorf("empty image reference")
	}
	if idx := strings.Index(image, "@"); idx >= 0 {
		ref = image[idx+1:]
		image = image[:idx]
	} else {
		lastSlash := strings.LastIndex(image, "/")
		colon := strings.LastIndex(image, ":")
		if colon > lastSlash {
			ref = image[colon+1:]
			image = image[:colon]
		} else {
			ref = "latest"
		}
	}
	parts := strings.Split(image, "/")
	if len(parts) == 1 {
		return "registry-1.docker.io", "library/" + parts[0], ref, nil
	}
	first := parts[0]
	if strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost" {
		if first == "docker.io" || first == "index.docker.io" {
			first = "registry-1.docker.io"
		}
		repo = strings.Join(parts[1:], "/")
		if first == "registry-1.docker.io" && !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
		return first, repo, ref, nil
	}
	return "registry-1.docker.io", strings.Join(parts, "/"), ref, nil
}
