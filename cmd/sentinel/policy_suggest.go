package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/spf13/cobra"
)

func newPolicyCommand() *cobra.Command {
	var apiURL string
	var asJSON bool
	var asYAML bool

	suggestCmd := &cobra.Command{
		Use:   "suggest",
		Short: "Fetch advisory policy suggestions discovered from live cluster topology for explicit approval",
		RunE: func(cmd *cobra.Command, _ []string) error {
			base := strings.TrimRight(apiURL, "/")
			if base == "" {
				base = strings.TrimRight(os.Getenv("SENTINEL_API_URL"), "/")
			}
			if base == "" {
				base = "http://127.0.0.1:8080"
			}
			endpoint := base + "/api/v1/policy/suggestions"
			if asYAML {
				endpoint += "?format=yaml"
			}
			client := &http.Client{Timeout: 15 * time.Second}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, endpoint, nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fmt.Errorf("GET %s: HTTP %d", endpoint, resp.StatusCode)
			}
			if asYAML {
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					return err
				}
				_, _ = cmd.OutOrStdout().Write(raw)
				return nil
			}
			var payload struct {
				AutoApplied bool                `json:"auto_applied"`
				Note        string              `json:"note"`
				Suggestions []policy.Suggestion `json:"suggestions"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(payload)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Note: %s (auto_applied=%v)\n\n", payload.Note, payload.AutoApplied)
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "CATEGORY\tSCOPE\tRULE\tEFFECT\tREASON")
			for _, s := range payload.Suggestions {
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.Category, s.Scope, s.RecommendedRule.Name, s.RecommendedRule.Effect, s.Reason)
			}
			return w.Flush()
		},
	}
	suggestCmd.Flags().StringVar(&apiURL, "api-url", "", "Sentinel API base URL (default $SENTINEL_API_URL or http://127.0.0.1:8080)")
	suggestCmd.Flags().BoolVar(&asJSON, "json", false, "Output suggestions as JSON")
	suggestCmd.Flags().BoolVar(&asYAML, "yaml", false, "Output suggestions as reviewable PolicySet YAML")

	root := &cobra.Command{
		Use:   "policy",
		Short: "Inspect advisory policy suggestions (never auto-applied)",
	}
	root.AddCommand(suggestCmd)
	return root
}
