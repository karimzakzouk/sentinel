package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/spf13/cobra"
)

func newIncidentsCommand(cfgPath *string) *cobra.Command {
	var apiURL string
	var asJSON bool
	var limit int
	client := &http.Client{Timeout: 15 * time.Second}

	endpoint := func() string {
		if apiURL != "" {
			return strings.TrimRight(apiURL, "/")
		}
		return strings.TrimRight(os.Getenv("SENTINEL_API_URL"), "/")
	}
	openStore := func(cmd *cobra.Command) (store.Store, error) {
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return nil, err
		}
		return store.Open(cmd.Context(), cfg.Storage)
	}
	request := func(cmd *cobra.Command, method, path string, out any) error {
		req, err := http.NewRequestWithContext(cmd.Context(), method, endpoint()+path, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
	printIncidents := func(cmd *cobra.Command, list []core.Incident) error {
		if asJSON {
			if list == nil {
				list = []core.Incident{}
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(list)
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "ID\tENTITY\tSTATE\tFIX STATUS")
		for _, inc := range list {
			status := inc.FixStatus
			if status == "" {
				status = "-"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", inc.ID, inc.EntityID, inc.State, status)
		}
		return w.Flush()
	}

	cmd := &cobra.Command{
		Use:   "incidents [incident-id]",
		Short: "List incidents and their fix status, including fixes waiting for LLM quota",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var list []core.Incident
			if endpoint() != "" {
				if len(args) == 1 {
					var inc core.Incident
					if err := request(cmd, http.MethodGet, "/api/v1/incidents/"+url.PathEscape(args[0]), &inc); err != nil {
						return err
					}
					list = append(list, inc)
				} else {
					var payload struct {
						Incidents []core.Incident `json:"incidents"`
					}
					if err := request(cmd, http.MethodGet, "/api/v1/incidents", &payload); err != nil {
						return err
					}
					list = payload.Incidents
				}
				return printIncidents(cmd, list)
			}
			st, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			if len(args) == 1 {
				inc, err := st.GetIncident(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				list = append(list, inc)
			} else {
				list, err = st.ListIncidents(cmd.Context(), limit)
				if err != nil {
					return err
				}
			}
			return printIncidents(cmd, list)
		},
	}
	cmd.PersistentFlags().StringVar(&apiURL, "api", "", "Sentinel API base URL (default $SENTINEL_API_URL; otherwise reads the configured store)")
	cmd.PersistentFlags().BoolVar(&asJSON, "json", false, "Print incidents as JSON")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum number of incidents to list from the store")

	resolve := &cobra.Command{
		Use:   "resolve-without-code-fix <incident-id>",
		Short: "Mark an incident resolved because it needs no code fix, canceling any pending fix",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var inc core.Incident
			if endpoint() != "" {
				if err := request(cmd, http.MethodPost, "/api/v1/incidents/"+url.PathEscape(args[0])+"/resolve-without-code-fix", &inc); err != nil {
					return err
				}
			} else {
				st, err := openStore(cmd)
				if err != nil {
					return err
				}
				defer func() { _ = st.Close() }()
				inc, err = engine.ResolveIncidentWithoutCodeFix(cmd.Context(), st, args[0])
				if err != nil {
					return err
				}
			}
			return printIncidents(cmd, []core.Incident{inc})
		},
	}
	cmd.AddCommand(resolve)
	return cmd
}
