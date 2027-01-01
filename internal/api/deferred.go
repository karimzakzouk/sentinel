package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func (s *Server) handleResolveWithoutCodeFix(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var inc core.Incident
	var err error
	if s.engine != nil {
		inc, err = s.engine.ResolveWithoutCodeFix(r.Context(), id)
	} else {
		inc, err = engine.ResolveIncidentWithoutCodeFix(r.Context(), s.store, id)
	}
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, inc)
}

// handleDeferredFixes returns scheduling metadata only; stored logs and entities are not exposed.
func (s *Server) handleDeferredFixes(w http.ResponseWriter, r *http.Request) {
	ds, ok := s.store.(store.DeferredFixStore)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "store does not support deferred fixes"})
		return
	}
	jobs, err := ds.ListDeferredFixes(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type item struct {
		IncidentID  string        `json:"incident_id"`
		EntityID    core.EntityID `json:"entity_id"`
		Commit      string        `json:"commit"`
		Status      string        `json:"status"`
		NextRetryAt time.Time     `json:"next_retry_at"`
		ExpiresAt   time.Time     `json:"expires_at"`
		Retries     int           `json:"retries"`
	}
	out := make([]item, 0, len(jobs))
	for _, d := range jobs {
		status := "waiting for LLM quota until " + d.NextRetryAt.UTC().Format(time.RFC3339)
		if inc, err := s.store.GetIncident(r.Context(), d.IncidentID); err == nil && inc.FixStatus != "" {
			status = inc.FixStatus
		}
		out = append(out, item{IncidentID: d.IncidentID, EntityID: d.Incident.EntityID, Commit: d.CommitSHA, Status: status, NextRetryAt: d.NextRetryAt, ExpiresAt: d.ExpiresAt, Retries: d.Retries})
	}
	writeJSON(w, http.StatusOK, map[string]any{"deferred_fixes": out})
}
