package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

const dashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>Sentinel v3</title>
<style>
  body { font-family: system-ui, sans-serif; margin: 2rem; background: #0f172a; color: #e2e8f0; }
  h1 { margin: 0 0 0.5rem; }
  .muted { color: #94a3b8; font-size: 0.9rem; }
  .card { background: #1e293b; border: 1px solid #334155; border-radius: 8px; padding: 1rem; margin: 1rem 0; }
  pre { overflow-x: auto; font-size: 0.85rem; }
</style>
</head>
<body>
  <h1>Sentinel v3</h1>
  <div class="muted">Always-on AI engineer — Notice &rarr; Think &rarr; Permit &rarr; Act &rarr; Prove &rarr; Fix &rarr; Record</div>
  <div class="card"><h3>Incidents</h3><pre id="incidents">Loading...</pre></div>
  <div class="card"><h3>Audit Ledger Integrity</h3><pre id="ledger">Loading...</pre></div>
  <script>
    fetch('/api/v1/incidents').then(r=>r.json()).then(d=>document.getElementById('incidents').textContent=JSON.stringify(d,null,2));
    fetch('/api/v1/ledger/verify').then(r=>r.json()).then(d=>document.getElementById('ledger').textContent=JSON.stringify(d,null,2));
  </script>
</body>
</html>`

type Server struct {
	store          store.Store
	ledger         *ledger.Ledger
	graph          *graph.Graph
	registry       *plugin.Registry
	engine         *engine.Engine
	mux            *http.ServeMux
	sandbox        SandboxAPI
	policySnapshot func() policy.PolicySet
	statusReport   func() any
}

// SandboxAPI configures the optional sandbox execution endpoint.
type SandboxAPI struct {
	Enabled bool
	Driver  plugin.SandboxPlugin
}

func New(st store.Store, led *ledger.Ledger, g *graph.Graph, reg *plugin.Registry, eng *engine.Engine, sbx ...SandboxAPI) *Server {
	s := &Server{store: st, ledger: led, graph: g, registry: reg, engine: eng, mux: http.NewServeMux()}
	if len(sbx) > 0 {
		s.sandbox = sbx[0]
	}
	s.mux.HandleFunc("GET /", s.handleUI)
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/v1/incidents", s.handleListIncidents)
	s.mux.HandleFunc("GET /api/v1/incidents/{id}", s.handleGetIncident)
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/approve", s.handleApproveIncident)
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/undo", s.handleUndoIncident)
	s.mux.HandleFunc("POST /api/v1/incidents/{id}/resolve-without-code-fix", s.handleResolveWithoutCodeFix)
	s.mux.HandleFunc("GET /api/v1/deferred-fixes", s.handleDeferredFixes)
	s.mux.HandleFunc("GET /api/v1/entities", s.handleListEntities)
	s.mux.HandleFunc("GET /api/v1/changes", s.handleListChanges)
	s.mux.HandleFunc("GET /api/v1/actions", s.handleListActions)
	s.mux.HandleFunc("GET /api/v1/ledger", s.handleListLedger)
	s.mux.HandleFunc("GET /api/v1/ledger/verify", s.handleVerifyLedger)
	s.mux.HandleFunc("POST /api/v1/sandbox/runs", s.handleSandboxRun)
	s.mux.HandleFunc("GET /api/v1/policy/suggestions", s.handlePolicySuggestions)
	return s
}

// WithStatusReport attaches the capability report served at GET /api/v1/status.
func (s *Server) WithStatusReport(fn func() any) *Server {
	s.statusReport = fn
	return s
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	if s.statusReport == nil {
		writeJSON(w, http.StatusOK, map[string]any{"status": "unknown"})
		return
	}
	writeJSON(w, http.StatusOK, s.statusReport())
}

// WithPolicySnapshot attaches a reader for the active PolicySet so suggestions omit already-configured rules.
func (s *Server) WithPolicySnapshot(fn func() policy.PolicySet) *Server {
	s.policySnapshot = fn
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(dashboardHTML))
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{"status": "ok", "version": "3.0.0-alpha"}
	if s.registry != nil {
		pluginHealth := make(map[string]string)
		for name, err := range s.registry.HealthAll(r.Context()) {
			if err != nil {
				pluginHealth[name] = err.Error()
			} else {
				pluginHealth[name] = "ok"
			}
		}
		if len(pluginHealth) > 0 {
			resp["plugins"] = pluginHealth
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListIncidents(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListIncidents(r.Context(), 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"incidents": list})
}

func (s *Server) handleGetIncident(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	inc, err := s.store.GetIncident(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, inc)
}

func (s *Server) handleApproveIncident(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine unavailable"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	inc, err := s.engine.ApproveIncident(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, inc)
}

func (s *Server) handleUndoIncident(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine unavailable"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	inc, err := s.engine.UndoIncident(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, inc)
}

func (s *Server) handleListEntities(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"entities": s.graph.ListEntities()})
}

func (s *Server) handleListChanges(w http.ResponseWriter, r *http.Request) {
	entityID := core.EntityID(strings.TrimSpace(r.URL.Query().Get("entity_id")))
	since := time.Now().UTC().Add(-24 * time.Hour)
	list, err := s.store.ListChanges(r.Context(), entityID, since, 100)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"changes": list})
}

func (s *Server) handleListActions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"actions": s.registry.ListActions()})
}

func (s *Server) handleListLedger(w http.ResponseWriter, r *http.Request) {
	incID := r.URL.Query().Get("incident_id")
	entries, err := s.store.ListLedger(r.Context(), incID, 200)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleVerifyLedger(w http.ResponseWriter, r *http.Request) {
	n, err := s.ledger.VerifyChain(r.Context())
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"valid": false, "checked": n, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"valid": true, "entries": n})
}

// handleSandboxRun executes a command through Sentinel's configured sandbox driver.
// It is disabled unless sandbox.api_enabled is true, because it runs caller-supplied commands.
func (s *Server) handleSandboxRun(w http.ResponseWriter, r *http.Request) {
	if !s.sandbox.Enabled || s.sandbox.Driver == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sandbox API disabled (set sandbox.api_enabled=true)"})
		return
	}
	var req core.SandboxRunRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid sandbox request: " + err.Error()})
		return
	}
	if len(req.Command) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "command must not be empty"})
		return
	}
	res, err := s.sandbox.Driver.Run(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"driver": s.sandbox.Driver.Info().Name, "result": res})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
