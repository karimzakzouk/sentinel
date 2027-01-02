package fixpath

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestCorrelateDeploy_RespectsObserveMode(t *testing.T) {
	inc := core.Incident{
		ID: "inc-1",
		Investigation: &core.InvestigationResult{
			TriggerChange: &core.Change{
				Kind:    "rollout",
				Summary: "Rollout payments:v1 -> payments:v2",
				Before:  map[string]any{"images": "payments:v1", "revision": "aaa111"},
				After:   map[string]any{"images": "payments:v2", "revision": "bbb222"},
			},
		},
	}
	rec := CorrelateDeploy(inc, "diff --git a/charge.go", "", "aaa111", "payments:v2", []string{"payments:v1"}, "observe")
	if rec == nil || !rec.Recommended {
		t.Fatalf("expected rollback recommendation, got %+v", rec)
	}
	if rec.Action != "recommend_only" {
		t.Fatalf("observe mode must set recommend_only, got %q", rec.Action)
	}
	if rec.ToRevision != "aaa111" || rec.ToImage != "payments:v1" {
		t.Fatalf("unexpected rollback target: %+v", rec)
	}

	recAuto := CorrelateDeploy(inc, "diff", "", "aaa111", "payments:v2", nil, "autonomous")
	if recAuto == nil || recAuto.Action != "eligible_for_rollback" {
		t.Fatalf("autonomous mode should be eligible_for_rollback, got %+v", recAuto)
	}

	// Uncorrelated incident returns nil
	none := CorrelateDeploy(core.Incident{ID: "inc-2"}, "", "", "", "payments:v2", []string{"payments:v2"}, "autonomous")
	if none != nil {
		t.Fatalf("expected nil for uncorrelated incident, got %+v", none)
	}
}

func TestExtractFailingRequest_EBPFAndLogs(t *testing.T) {
	inc := core.Incident{
		Signals: []core.Signal{{
			Name: "ebpf_http_5xx",
			Labels: map[string]string{
				"source":      "ebpf",
				"http.method": "POST",
				"http.route":  "/charge",
				"http.status": "502",
			},
		}},
	}
	req := ExtractFailingRequest(inc, "", failureid.FailureIdentity{})
	if req == nil || req.Method != "POST" || req.Path != "/charge" || req.StatusCode != 502 || req.Source != "ebpf" {
		t.Fatalf("unexpected extracted eBPF request: %+v", req)
	}

	req2 := ExtractFailingRequest(core.Incident{}, "ERROR POST /checkout -> 504 timeout", failureid.FailureIdentity{})
	if req2 == nil || req2.Method != "POST" || req2.Path != "/checkout" || req2.StatusCode != 504 {
		t.Fatalf("unexpected extracted log request: %+v", req2)
	}
}

func TestTryDeterministicReplay(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM python:3.12\nCMD [\"python\", \"app.py\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inc := core.Incident{
		Signals: []core.Signal{{
			Name:   "ebpf_http_5xx",
			Labels: map[string]string{"http.method": "GET", "http.route": "/search?q=shoe", "http.status": "500"},
		}},
	}
	repro, reason := TryDeterministicReplay(context.Background(), nil, nil, inc, "", failureid.FailureIdentity{}, dir, func(_ context.Context, cmd []string) (int, string, error) {
		return 1, "SENTINEL_REPLAY: GET /search?q=shoe -> HTTP 500\nInternal Server Error", nil
	})
	if repro == nil || reason != "" {
		t.Fatalf("expected deterministic repro, got repro=%+v reason=%q", repro, reason)
	}
	if !strings.Contains(strings.Join(repro.Command, " "), "/search?q=shoe") {
		t.Fatalf("command missing route: %v", repro.Command)
	}

	// Standalone startup failure cleanly falls back to Stage 2
	repro2, reason2 := TryDeterministicReplay(context.Background(), nil, nil, inc, "", failureid.FailureIdentity{}, dir, func(_ context.Context, cmd []string) (int, string, error) {
		return 1, "SENTINEL_REPLAY: server exited prematurely\nconnection refused postgres:5432", nil
	})
	if repro2 != nil || reason2 == "" {
		t.Fatalf("expected clean fallback when server cannot start standalone, got repro=%+v reason=%q", repro2, reason2)
	}
}
