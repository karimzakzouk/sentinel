// Package status describes which optional Sentinel capabilities are active and,
// for each one that is off, exactly how to turn it on. It is computed from the
// loaded configuration and the process environment, so it reflects what this
// installation can actually do rather than a static list.
package status

import (
	"fmt"
	"os"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/config"
)

// Feature is one optional capability.
type Feature struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Detail  string `json:"detail"`
	Enable  string `json:"enable,omitempty"`
}

// Report is the full capability report.
type Report struct {
	Mode     string    `json:"mode"`
	Storage  string    `json:"storage"`
	Features []Feature `json:"features"`
}

// Build computes the report for cfg.
func Build(cfg config.Config) Report {
	r := Report{Mode: cfg.Policy.DefaultMode, Storage: cfg.Storage.Driver}

	r.Features = append(r.Features, Feature{
		Name: "detection", Enabled: cfg.Detection.Enabled,
		Detail: "watches workloads, pods, events and logs in every namespace and opens incidents",
	})

	// LLM: which configured endpoints actually have their key present.
	eps := cfg.LLM.ResolvedEndpoints()
	var withKey, missing []string
	for _, ep := range eps {
		name := ep.Name
		if name == "" {
			name = ep.Model
		}
		if ep.APIKeyEnv == "" || os.Getenv(ep.APIKeyEnv) != "" {
			withKey = append(withKey, name)
		} else {
			missing = append(missing, fmt.Sprintf("%s (env %s is empty)", name, ep.APIKeyEnv))
		}
	}
	llm := Feature{Name: "llm_investigation_and_fixes"}
	if len(withKey) > 0 {
		llm.Enabled = true
		llm.Detail = "API key present for: " + strings.Join(withKey, ", ")
	} else {
		llm.Detail = "off: no LLM API key found"
		if len(missing) > 0 {
			llm.Detail += "; " + strings.Join(missing, "; ")
		}
		llm.Detail += ". Detection still works; incidents are escalated for a human instead of investigated, and no fix PRs are written"
		keyEnv := "OPENAI_API_KEY"
		if len(eps) > 0 && eps[0].APIKeyEnv != "" {
			keyEnv = eps[0].APIKeyEnv
		}
		llm.Enable = fmt.Sprintf("kubectl -n <sentinel-namespace> create secret generic sentinel-secrets --from-literal=%s=<key>, then helm upgrade sentinel <chart> -n <sentinel-namespace> --reuse-values --set secrets.envFrom={sentinel-secrets} (and configure llm.endpoints if not using the default provider)", keyEnv)
	}
	r.Features = append(r.Features, llm)

	forge := Feature{Name: "fix_pull_requests"}
	tokEnv := cfg.Forge.TokenEnv
	switch {
	case tokEnv != "" && os.Getenv(tokEnv) != "":
		forge.Enabled = true
		forge.Detail = fmt.Sprintf("forge token present in %s (provider %s)", tokEnv, cfg.Forge.Provider)
	case !llm.Enabled:
		forge.Detail = "off: needs an LLM key (see llm_investigation_and_fixes) and a git forge token"
		forge.Enable = fmt.Sprintf("after adding an LLM key, add --from-literal=%s=<token> to the sentinel-secrets Secret", orDefault(tokEnv, "GITHUB_TOKEN"))
	default:
		forge.Detail = fmt.Sprintf("off: no forge token in env %s; fixes can be written but no pull request can be opened", orDefault(tokEnv, "GITHUB_TOKEN"))
		forge.Enable = fmt.Sprintf("kubectl -n <sentinel-namespace> create secret generic sentinel-secrets --from-literal=%s=<token>, then helm upgrade sentinel <chart> -n <sentinel-namespace> --reuse-values --set secrets.envFrom={sentinel-secrets}", orDefault(tokEnv, "GITHUB_TOKEN"))
	}
	r.Features = append(r.Features, forge)

	n := Feature{Name: "notifications"}
	switch {
	case cfg.Notify.WebhookURL != "":
		n.Enabled = true
		n.Detail = "webhook configured"
	case cfg.Notify.SlackWebhookEnv != "" && os.Getenv(cfg.Notify.SlackWebhookEnv) != "":
		n.Enabled = true
		n.Detail = "Slack webhook present in " + cfg.Notify.SlackWebhookEnv
	default:
		n.Detail = "off: no webhook or Slack webhook configured; incidents are still visible in the API, CLI and dashboard"
		n.Enable = "helm upgrade sentinel <chart> -n <sentinel-namespace> --reuse-values --set notify.webhookURL=<url> (or set notify.slackWebhookEnv and put that variable in a mounted Secret)"
	}
	r.Features = append(r.Features, n)

	return r
}

// Lines renders the report as human-readable log lines.
func (r Report) Lines() []string {
	out := []string{fmt.Sprintf("mode=%s storage=%s", r.Mode, r.Storage)}
	for _, f := range r.Features {
		state := "OFF"
		if f.Enabled {
			state = "ON "
		}
		line := fmt.Sprintf("feature %s %s: %s", state, f.Name, f.Detail)
		if !f.Enabled && f.Enable != "" {
			line += " | enable: " + f.Enable
		}
		out = append(out, line)
	}
	return out
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
