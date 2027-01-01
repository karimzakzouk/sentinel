package resolver

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

var (
	reFullSHA  = regexp.MustCompile(`(?i)\b([0-9a-f]{40})\b`)
	reShortSHA = regexp.MustCompile(`(?i)(?:^|[-_.])([0-9a-f]{7,12})$`)
	rePureSHA  = regexp.MustCompile(`(?i)^[0-9a-f]{7,40}$`)
)

// ResolvedSource identifies the git repository, commit, and base branch for a running workload.
type ResolvedSource struct {
	RepoURL          string   `json:"repo_url"`
	Commit           string   `json:"commit"`
	CandidateCommits []string `json:"candidate_commits,omitempty"`
	BaseBranch       string   `json:"base_branch,omitempty"`
	Subdir           string   `json:"subdir,omitempty"`
	Method           string   `json:"method"` // "oci_label" | "oci_registry" | "attestation" | "gitops_revision" | "tag_heuristic" | "service_repo_map"
}

// Resolver combines all deterministic evidence sources (workload/pod annotations,
// OCI registry image config labels, attestations, GitOps sync metadata, image tags,
// and optional config overrides) into a ResolvedSource.
type Resolver struct {
	repoMap      map[string]config.RepoRef
	ociInspector *OCIInspector
}

func New(repoMap map[string]config.RepoRef) *Resolver {
	return &Resolver{
		repoMap:      repoMap,
		ociInspector: NewOCIInspector(),
	}
}

// WithOCIInspector overrides the OCI registry inspector (useful in tests or air-gapped setups).
func (r *Resolver) WithOCIInspector(o *OCIInspector) *Resolver {
	r.ociInspector = o
	return r
}

// Resolve is the synchronous entry point (kept for backward compatibility).
func (r *Resolver) Resolve(entity core.Entity, image string, recentChanges []core.Change) (ResolvedSource, error) {
	return r.ResolveWithContext(context.Background(), entity, image, recentChanges)
}

// ResolveWithContext gathers repo, commit, base branch, and subdir across all evidence sources,
// preserving priority order while filling in missing fields from lower-priority sources.
func (r *Resolver) ResolveWithContext(ctx context.Context, entity core.Entity, image string, recentChanges []core.Change) (ResolvedSource, error) {
	var out ResolvedSource
	addCommit := func(sha, method string) {
		sha = strings.TrimSpace(sha)
		if sha == "" {
			return
		}
		for _, existing := range out.CandidateCommits {
			if strings.EqualFold(existing, sha) {
				return
			}
		}
		out.CandidateCommits = append(out.CandidateCommits, sha)
		if out.Commit == "" {
			out.Commit = sha
			if out.Method == "" {
				out.Method = method
			}
		}
	}
	setRepo := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && out.RepoURL == "" {
			out.RepoURL = u
		}
	}
	setBaseBranch := func(b string) {
		b = strings.TrimSpace(b)
		b = strings.TrimPrefix(b, "refs/heads/")
		if b == "" || strings.EqualFold(b, "HEAD") || rePureSHA.MatchString(b) {
			return
		}
		if out.BaseBranch == "" {
			out.BaseBranch = b
		}
	}
	setSubdir := func(d string) {
		d = strings.TrimSpace(d)
		if d != "" && out.Subdir == "" {
			out.Subdir = d
		}
	}

	// Optional explicit config override (service_repo_map): explicit override for RepoURL/BaseBranch/Subdir,
	// while still discovering the exact Commit from runtime evidence.
	cfgRef, hasCfgRef := r.lookupRef(entity)
	if hasCfgRef {
		setRepo(cfgRef.RepoURL)
		setBaseBranch(cfgRef.BaseBranch)
		setSubdir(cfgRef.Subdir)
	}

	// Step 1: OCI & standard workload/pod-template annotations.
	if rev := entity.Annotations["org.opencontainers.image.revision"]; rev != "" {
		addCommit(rev, "oci_label")
	}
	setRepo(entity.Annotations["org.opencontainers.image.source"])
	setBaseBranch(entity.Annotations["org.opencontainers.image.ref.name"])
	if rev := entity.Annotations["sentinel.io/git-commit"]; rev != "" {
		addCommit(rev, "oci_label")
	}
	setRepo(entity.Annotations["sentinel.io/git-repo"])
	setBaseBranch(entity.Annotations["sentinel.io/base-branch"])

	// Step 2: Signed build attestation / SLSA provenance annotations.
	for _, k := range []string{"slsa.dev/provenance-commit", "cosign.sigstore.dev/commit", "git.commit"} {
		if rev := entity.Annotations[k]; rev != "" {
			addCommit(rev, "attestation")
		}
	}
	setRepo(entity.Annotations["slsa.dev/provenance-repo"])

	// Step 3: GitOps revision and source metadata (from recent Changes or entity annotations).
	for _, c := range recentChanges {
		if c.Kind == "gitops_sync" {
			if c.Revision != "" {
				addCommit(c.Revision, "gitops_revision")
			}
			if c.Labels != nil {
				setRepo(c.Labels["repo_url"])
				setBaseBranch(c.Labels["target_revision"])
				setSubdir(c.Labels["path"])
			}
		}
	}
	if rev := entity.Annotations["sentinel.io/gitops-revision"]; rev != "" {
		addCommit(rev, "gitops_revision")
	}
	setRepo(entity.Annotations["sentinel.io/gitops-repo"])
	setBaseBranch(entity.Annotations["sentinel.io/gitops-target-revision"])

	// Step 4: OCI Registry image config labels (only when RepoURL or Commit is still missing).
	if r.ociInspector != nil && image != "" && (out.RepoURL == "" || out.Commit == "") {
		if lbl, err := r.ociInspector.InspectImage(ctx, image); err == nil {
			if lbl.Revision != "" {
				addCommit(lbl.Revision, "oci_registry")
			}
			setRepo(lbl.Source)
			setBaseBranch(lbl.RefName)
		}
	}

	// Step 5: Image tag / CI heuristic (full or short git SHA in tag).
	if tag := extractTag(image); tag != "" {
		if m := reFullSHA.FindStringSubmatch(tag); len(m) == 2 {
			addCommit(m[1], "tag_heuristic")
		} else if m := reShortSHA.FindStringSubmatch(tag); len(m) == 2 {
			addCommit(m[1], "tag_heuristic")
		}
	}

	if out.Method == "" && hasCfgRef {
		out.Method = "service_repo_map"
	}

	if out.RepoURL == "" && out.Commit == "" {
		return ResolvedSource{}, fmt.Errorf("could not resolve git repo/commit for entity %s (image %q); configure service_repo_map or add OCI labels", entity.ID, image)
	}
	return out, nil
}

// VerifyCommitExists checks that commit resolves to a real git commit object inside repoDir
// using "git cat-file -e <commit>^{commit}" and returns its canonical 40-char SHA.
func VerifyCommitExists(ctx context.Context, repoDir, commit string) (string, bool) {
	commit = strings.TrimSpace(commit)
	if commit == "" {
		return "", false
	}
	check := exec.CommandContext(ctx, "git", "-C", repoDir, "cat-file", "-e", commit+"^{commit}")
	if err := check.Run(); err != nil {
		return "", false
	}
	out, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--verify", commit+"^{commit}").Output()
	if err != nil {
		return commit, true
	}
	return strings.TrimSpace(string(out)), true
}

// DiscoverRemoteHeadBranch discovers the remote's default branch from a cloned repo's
// origin/HEAD symbolic ref (or falls back to "git ls-remote --symref origin HEAD").
func DiscoverRemoteHeadBranch(ctx context.Context, repoDir string) string {
	if out, err := exec.CommandContext(ctx, "git", "-C", repoDir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD").Output(); err == nil {
		b := strings.TrimSpace(string(out))
		b = strings.TrimPrefix(b, "origin/")
		if b != "" && b != "HEAD" {
			return b
		}
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", repoDir, "ls-remote", "--symref", "origin", "HEAD").Output(); err == nil {
		return parseSymrefHead(string(out))
	}
	return ""
}

func parseSymrefHead(lsRemoteOut string) string {
	for _, line := range strings.Split(lsRemoteOut, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ref:") && strings.HasSuffix(line, "\tHEAD") {
			ref := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "ref:"), "\tHEAD"))
			if strings.HasPrefix(ref, "refs/heads/") {
				return strings.TrimPrefix(ref, "refs/heads/")
			}
		}
	}
	return ""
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

func extractTag(image string) string {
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
