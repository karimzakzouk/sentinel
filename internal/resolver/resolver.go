package resolver

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

var (
	reFullSHA  = regexp.MustCompile(`(?i)\b([0-9a-f]{40})\b`)
	reShortSHA = regexp.MustCompile(`(?i)(?:^|[-_.])([0-9a-f]{7,12})$`)
)

// ResolvedSource identifies the git repository and commit for a running workload.
type ResolvedSource struct {
	RepoURL    string `json:"repo_url"`
	Commit     string `json:"commit"`
	BaseBranch string `json:"base_branch,omitempty"`
	Subdir     string `json:"subdir,omitempty"`
	Method     string `json:"method"` // "oci_label" | "attestation" | "gitops_revision" | "tag_heuristic" | "service_repo_map"
}

// Resolver implements the 5-step Image -> Git Commit resolver chain so missing OCI labels never break Sentinel.
type Resolver struct {
	repoMap map[string]config.RepoRef
}

func New(repoMap map[string]config.RepoRef) *Resolver {
	return &Resolver{repoMap: repoMap}
}

func (r *Resolver) Resolve(entity core.Entity, image string, recentChanges []core.Change) (ResolvedSource, error) {
	// Step 1: OCI image annotations.
	if rev := entity.Annotations["org.opencontainers.image.revision"]; rev != "" {
		repo := entity.Annotations["org.opencontainers.image.source"]
		if repo == "" {
			repo = r.lookupRepo(entity)
		}
		return ResolvedSource{RepoURL: repo, Commit: rev, Method: "oci_label"}, nil
	}

	// Step 2: Signed build attestation / SLSA provenance annotations.
	for _, k := range []string{"slsa.dev/provenance-commit", "cosign.sigstore.dev/commit"} {
		if rev := entity.Annotations[k]; rev != "" {
			repo := entity.Annotations["slsa.dev/provenance-repo"]
			if repo == "" {
				repo = r.lookupRepo(entity)
			}
			return ResolvedSource{RepoURL: repo, Commit: rev, Method: "attestation"}, nil
		}
	}

	// Step 3: GitOps revision (from recent Change or entity annotation).
	for _, c := range recentChanges {
		if c.Kind == "gitops_sync" && c.Revision != "" {
			return ResolvedSource{RepoURL: r.lookupRepo(entity), Commit: c.Revision, Method: "gitops_revision"}, nil
		}
	}
	if rev := entity.Annotations["sentinel.io/gitops-revision"]; rev != "" {
		return ResolvedSource{RepoURL: r.lookupRepo(entity), Commit: rev, Method: "gitops_revision"}, nil
	}

	// Step 4: Image tag / CI heuristic (full or short git SHA in tag).
	if tag := extractTag(image); tag != "" {
		if m := reFullSHA.FindStringSubmatch(tag); len(m) == 2 {
			return ResolvedSource{RepoURL: r.lookupRepo(entity), Commit: m[1], Method: "tag_heuristic"}, nil
		}
		if m := reShortSHA.FindStringSubmatch(tag); len(m) == 2 {
			return ResolvedSource{RepoURL: r.lookupRepo(entity), Commit: m[1], Method: "tag_heuristic"}, nil
		}
	}

	// Step 5: Explicit user ServiceRepoMap fallback.
	if ref, ok := r.lookupRef(entity); ok {
		return ResolvedSource{
			RepoURL:    ref.RepoURL,
			BaseBranch: ref.BaseBranch,
			Subdir:     ref.Subdir,
			Method:     "service_repo_map",
		}, nil
	}

	return ResolvedSource{}, fmt.Errorf("could not resolve git repo/commit for entity %s (image %q); configure service_repo_map", entity.ID, image)
}

func (r *Resolver) lookupRef(e core.Entity) (config.RepoRef, bool) {
	if r.repoMap == nil {
		return config.RepoRef{}, false
	}
	for _, key := range []string{string(e.ID), e.Scope + "/" + e.Name, e.Name} {
		if ref, ok := r.repoMap[key]; ok {
			return ref, true
		}
	}
	return config.RepoRef{}, false
}

func (r *Resolver) lookupRepo(e core.Entity) string {
	if ref, ok := r.lookupRef(e); ok {
		return ref.RepoURL
	}
	return ""
}

func extractTag(image string) string {
	// Strip digest if present
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	lastSlash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon > lastSlash {
		return image[colon+1:]
	}
	return ""
}
