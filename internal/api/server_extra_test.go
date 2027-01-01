package api_test

import (
	"strings"

	"context"
	"encoding/json"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/api"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

func TestAPI_AllEndpoints(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: t.TempDir() + "/api.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	led := ledger.New(st)
	g := graph.New(st)
	reg := plugin.NewRegistry()
	pol, _ := policy.NewCELEngine(policy.Preset("conservative", policy.ModeObserve))
	det := detect.New(config.DetectionConfig{Enabled: true}, st, g)
	inv := investigate.New(nil, g, reg, led, 4)
	act := actor.New(reg, pol, st, led, nil)
	ver := verify.New(config.VerificationConfig{}, st, led)
	eng := engine.New(st, led, g, det, inv, act, ver, notify.NoopNotifier{})
	defer func() { _ = eng.Close() }()

	_ = g.UpsertEntity(ctx, core.Entity{ID: "k8s://prod/deployment/web", Kind: "deployment", Name: "web", Scope: "prod"})
	_ = g.RecordChange(ctx, core.Change{ID: "chg-1", EntityID: "k8s://prod/deployment/web", Kind: "rollout", Summary: "v1->v2", OccurredAt: time.Now().UTC()})
	_ = st.SaveIncident(ctx, core.Incident{ID: "inc-1", EntityID: "k8s://prod/deployment/web", Scope: "prod", State: core.IncidentOpen, Title: "test", OpenedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()})
	_, _ = led.Record(ctx, "inc-1", "test", "opened", map[string]string{"k": "v"})

	srv := api.New(st, led, g, reg, eng)

	// 1. UI root + 404 on unknown path
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /nope status=%d", rec.Code)
	}

	// 2. Healthz
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status=%d", rec.Code)
	}

	// 3. List & Get incidents + 404 missing
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/incidents", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/incidents status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/incidents/inc-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/incidents/inc-1 status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/incidents/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing incident status=%d", rec.Code)
	}

	// 4. Entities, Changes, Actions, Ledger, Ledger Verify
	for _, path := range []string{
		"/api/v1/entities",
		"/api/v1/changes",
		"/api/v1/changes?entity_id=k8s://prod/deployment/web",
		"/api/v1/actions",
		"/api/v1/ledger?incident_id=inc-1",
		"/api/v1/ledger/verify",
	} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}

	// 5. Undo & Approve error paths (no action on inc-1)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/incidents/inc-1/undo", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST undo with no action status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/incidents/inc-1/approve", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST approve with no action status=%d", rec.Code)
	}

	// 6. Nil engine returns 503 on approve/undo
	srvNoEng := api.New(st, led, g, reg, nil)
	for _, path := range []string{"/api/v1/incidents/inc-1/approve", "/api/v1/incidents/inc-1/undo"} {
		rec = httptest.NewRecorder()
		srvNoEng.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST %s with nil engine status=%d", path, rec.Code)
		}
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if body["error"] == "" {
			t.Fatalf("expected error payload")
		}
	}
}

func TestSandboxAPIDisabledByDefaultAndRunsConfiguredDriverWhenEnabled(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, config.StorageConfig{Driver: "sqlite", DSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)

	disabled := httptest.NewServer(api.New(st, led, nil, nil, nil))
	defer disabled.Close()
	resp, err := http.Post(disabled.URL+"/api/v1/sandbox/runs", "application/json", strings.NewReader(`{"command":["/bin/sh","-c","echo hi"]}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("sandbox API must be disabled by default, got %d", resp.StatusCode)
	}

	enabled := httptest.NewServer(api.New(st, led, nil, nil, nil, api.SandboxAPI{Enabled: true, Driver: sandbox.NewLocal()}))
	defer enabled.Close()
	resp, err = http.Post(enabled.URL+"/api/v1/sandbox/runs", "application/json", strings.NewReader(`{"run_id":"t1","command":["/bin/sh","-c","echo sandbox-api-ok"]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Driver string `json:"driver"`
		Result struct {
			Stdout   string `json:"stdout"`
			ExitCode int    `json:"exit_code"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || out.Driver != "sandbox-local" || !strings.Contains(out.Result.Stdout, "sandbox-api-ok") {
		t.Fatalf("unexpected sandbox API response status=%d body=%+v", resp.StatusCode, out)
	}
}
