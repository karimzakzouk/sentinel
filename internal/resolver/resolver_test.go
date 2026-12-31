package resolver_test

import (
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestResolverAllFiveStepsAndFailure(t *testing.T) {
	r := resolver.New(map[string]config.RepoRef{
		"prod/app": {RepoURL: "https://github.com/acme/app", BaseBranch: "main"},
	})

	cases := []struct {
		name       string
		entity     core.Entity
		image      string
		changes    []core.Change
		wantMethod string
		wantErr    bool
	}{
		{
			name:       "1_oci",
			entity:     core.Entity{Name: "app", Scope: "prod", Annotations: map[string]string{"org.opencontainers.image.revision": "aaaa1111"}},
			image:      "acme/app:latest",
			wantMethod: "oci_label",
		},
		{
			name:       "2_attestation",
			entity:     core.Entity{Name: "app", Scope: "prod", Annotations: map[string]string{"slsa.dev/provenance-commit": "bbbb2222"}},
			image:      "acme/app:latest",
			wantMethod: "attestation",
		},
		{
			name:       "3_gitops_change",
			entity:     core.Entity{Name: "app", Scope: "prod"},
			image:      "acme/app:latest",
			changes:    []core.Change{{Kind: "gitops_sync", Revision: "cccc3333"}},
			wantMethod: "gitops_revision",
		},
		{
			name:       "4_tag_sha",
			entity:     core.Entity{Name: "app", Scope: "prod"},
			image:      "ghcr.io/acme/app:v1.2.3-deadbeef@sha256:1234",
			wantMethod: "tag_heuristic",
		},
		{
			name:       "5_repo_map",
			entity:     core.Entity{Name: "app", Scope: "prod"},
			image:      "acme/app:latest",
			wantMethod: "service_repo_map",
		},
		{
			name:    "6_unresolved_error",
			entity:  core.Entity{ID: "k8s://other/deployment/mystery", Name: "mystery", Scope: "other"},
			image:   "acme/mystery:latest",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Resolve(tc.entity, tc.image, tc.changes)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil || got.Method != tc.wantMethod {
				t.Fatalf("got %+v err=%v want method=%s", got, err, tc.wantMethod)
			}
		})
	}
}
