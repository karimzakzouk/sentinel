package api

import (
	"net/http"

	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func (s *Server) handlePolicySuggestions(w http.ResponseWriter, r *http.Request) {
	var entities []core.Entity
	if s.graph != nil {
		entities = s.graph.ListEntities()
	}
	var current policy.PolicySet
	if s.policySnapshot != nil {
		current = s.policySnapshot()
	}
	suggestions := policy.SuggestFromEntities(entities, current)
	if r.URL.Query().Get("format") == "yaml" {
		yml, err := policy.FormatSuggestionsYAML(suggestions)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(yml))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"auto_applied": false,
		"note":         "Advisory policy suggestions discovered from live topology. Review and apply explicitly via SentinelPolicy CR or policy config.",
		"suggestions":  suggestions,
	})
}
