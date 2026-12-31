package forge_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/forge"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestForgeProvidersAndBodyFormatting(t *testing.T) {
	bodyA := forge.FormatPRBody(core.TierASealedDifferential, "sum", "rc", "tr", "proof")
	if !strings.Contains(bodyA, "Tier A") {
		t.Fatalf("expected Tier A badge: %s", bodyA)
	}
	bodyB := forge.FormatPRBody(core.TierBExternalCIOrReplay, "sum", "rc", "tr", "proof")
	if !strings.Contains(bodyB, "Tier B") {
		t.Fatalf("expected Tier B badge: %s", bodyB)
	}

	for _, prov := range []string{"github", "gitlab", "gitea"} {
		t.Run(prov, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
				if prov == "gitlab" {
					_, _ = w.Write([]byte(`{"iid":12,"web_url":"https://gitlab.example/mr/12"}`))
				} else {
					_, _ = w.Write([]byte(`{"number":12,"html_url":"https://git.example/pr/12"}`))
				}
			}))
			defer srv.Close()

			c := forge.NewHTTPClient(config.ForgeConfig{Provider: prov, BaseURL: srv.URL})
			pr, err := c.CreatePullRequest(context.Background(), forge.PullRequestInput{
				Owner: "acme", Repo: "app", Title: "Fix", HeadBranch: "fix/1", VerificationTier: core.TierASealedDifferential,
			})
			if err != nil || pr.Number != 12 || pr.URL == "" {
				t.Fatalf("%s failed: pr=%+v err=%v", prov, pr, err)
			}
		})
	}
}
