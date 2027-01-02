package fixpath

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestExtractFailingRequestSkipsPodSpecProbePaths(t *testing.T) {
	rt := &discovery.WorkloadRuntimeSpec{
		ReadinessPath: "/ready",
		LivenessPath:  "/health",
	}
	inc := core.Incident{
		ID: "inc-probe-skip",
		Signals: []core.Signal{
			{Kind: core.SignalMetricSample, Name: "http.error", Labels: map[string]string{"http.method": "GET", "http.route": "/ready", "http.status_code": "500"}},
		},
	}
	// /ready is a PodSpec readiness probe and no SignalProbeFailure exists -> must NOT be replayed.
	if got := ExtractFailingRequestWithRuntime(inc, "", failureid.FailureIdentity{}, rt, nil); got != nil {
		t.Fatalf("expected nil when only PodSpec probe path /ready appeared without probe failure, got %+v", got)
	}
	// When a real non-probe route also exists, select the non-probe route.
	inc.Signals = append(inc.Signals, core.Signal{
		Kind: core.SignalMetricSample, Name: "ebpf.http", Labels: map[string]string{"http.method": "POST", "http.route": "/checkout", "http.status_code": "500"},
	})
	got := ExtractFailingRequestWithRuntime(inc, "", failureid.FailureIdentity{}, rt, nil)
	if got == nil || got.Method != "POST" || got.Path != "/checkout" {
		t.Fatalf("expected POST /checkout, got %+v", got)
	}
	// When the incident explicitly has a SignalProbeFailure on /ready and no non-probe route, allow it.
	probeInc := core.Incident{
		ID: "inc-probe-only",
		Signals: []core.Signal{
			{Kind: core.SignalProbeFailure, Name: "probe.ready", Labels: map[string]string{"url": "http://svc:8000/ready", "status_code": "503"}},
		},
	}
	gotProbe := ExtractFailingRequestWithRuntime(probeInc, "", failureid.FailureIdentity{}, rt, nil)
	if gotProbe == nil || gotProbe.Path != "/ready" || gotProbe.Source != "probe" {
		t.Fatalf("expected explicit probe failure /ready, got %+v", gotProbe)
	}
}

func TestWaitForRequestEvidenceStreamsLateEBPF(t *testing.T) {
	calls := 0
	baseInc := core.Incident{ID: "inc-stream"}
	recipe := &discovery.FrozenRecipe{
		ReplayRecipe: &discovery.ReplayRecipe{StartCommand: []string{"./srv"}, Port: 8080},
	}
	refresh := func(ctx context.Context) core.Incident {
		calls++
		if calls >= 2 {
			return core.Incident{
				ID: "inc-stream",
				Signals: []core.Signal{
					{Kind: core.SignalMetricSample, Name: "ebpf.http", Labels: map[string]string{"http.method": "POST", "http.route": "/quote", "http.status_code": "500"}},
				},
			}
		}
		return baseInc
	}
	start := time.Now()
	inc, req := WaitForRequestEvidence(context.Background(), baseInc, "", failureid.FailureIdentity{}, recipe, refresh, 500*time.Millisecond, 25*time.Millisecond)
	if req == nil || req.Method != "POST" || req.Path != "/quote" {
		t.Fatalf("expected streamed POST /quote, got %+v (calls=%d)", req, calls)
	}
	if len(inc.Signals) != 1 {
		t.Fatalf("expected refreshed incident signals, got %d", len(inc.Signals))
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Fatalf("expected early return once evidence arrived, took %v", time.Since(start))
	}
}

func TestSynthesizeBodiesFromOpenAPI(t *testing.T) {
	dir := t.TempDir()
	spec := `openapi: 3.0.0
paths:
  /charge:
    post:
      requestBody:
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/ChargeReq'
components:
  schemas:
    ChargeReq:
      type: object
      properties:
        amount:
          type: number
          example: 19.99
        currency:
          type: string
          default: USD
`
	if err := os.WriteFile(filepath.Join(dir, "openapi.yaml"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	bodies := SynthesizeBodiesFromOpenAPI(dir, "POST", "/charge")
	if len(bodies) != 1 || !strings.Contains(bodies[0], "19.99") || !strings.Contains(bodies[0], "USD") {
		t.Fatalf("unexpected OpenAPI synthesized bodies: %+v", bodies)
	}
}

func TestTryDeterministicReplaySynthesizesBodyAndBurst(t *testing.T) {
	dir := t.TempDir()
	spec := `openapi: 3.0.0
paths:
  /charge:
    post:
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                amount:
                  type: number
                  example: 10.5
`
	_ = os.WriteFile(filepath.Join(dir, "openapi.yaml"), []byte(spec), 0o644)

	inc := core.Incident{
		ID: "inc-body-synth",
		Signals: []core.Signal{
			{Kind: core.SignalMetricSample, Name: "ebpf.http", Labels: map[string]string{"http.method": "POST", "http.route": "/charge", "http.status_code": "500"}},
		},
	}
	recipe := &discovery.FrozenRecipe{
		ReplayRecipe: &discovery.ReplayRecipe{StartCommand: []string{"./srv"}, Port: 8080},
	}
	calls := 0
	repro, reason := TryDeterministicReplay(context.Background(), nil, recipe, inc, "", failureid.FailureIdentity{}, dir, func(ctx context.Context, cmd []string) (int, string, error) {
		calls++
		script := strings.Join(cmd, " ")
		if strings.Contains(script, "10.5") {
			return 1, "SENTINEL_REPLAY_HTTP POST /charge -> HTTP 500", nil
		}
		return 0, "SENTINEL_REPLAY_HTTP POST /charge -> HTTP 400", nil
	})
	if repro == nil || reason != "" {
		t.Fatalf("expected synthesized body to reproduce 500, got repro=%v reason=%q calls=%d", repro, reason, calls)
	}
	if !strings.Contains(repro.Request.Body, "10.5") {
		t.Fatalf("expected locked synthesized body, got %q", repro.Request.Body)
	}

	// Time/load-dependent burst replay test
	oomInc := core.Incident{
		ID: "inc-oom",
		Signals: []core.Signal{
			{Kind: core.SignalKind("oom_kill"), Name: "oom", Message: "OOMKilled exit code 137"},
			{Kind: core.SignalMetricSample, Name: "ebpf.http", Labels: map[string]string{"http.method": "GET", "http.route": "/users", "http.status_code": "500"}},
		},
	}
	burstRepro, burstReason := TryDeterministicReplay(context.Background(), nil, recipe, oomInc, "", failureid.FailureIdentity{}, dir, func(ctx context.Context, cmd []string) (int, string, error) {
		script := strings.Join(cmd, " ")
		if strings.Contains(script, "SENTINEL_REPLAY_BURST") {
			return 1, "SENTINEL_REPLAY_BURST server crashed after 12 requests", nil
		}
		return 0, "SENTINEL_REPLAY_HTTP GET /users -> HTTP 200", nil
	})
	if burstRepro == nil || burstReason != "" {
		t.Fatalf("expected burst replay to reproduce OOM crash, got repro=%v reason=%q", burstRepro, burstReason)
	}
}

type fakeCriticProvider struct{ reply string }

func (f *fakeCriticProvider) Name() string { return "fake" }
func (f *fakeCriticProvider) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	return llm.ChatResponse{Message: llm.Message{Content: f.reply}}, nil
}

func TestRankPassingCandidatesPrefersFewerHunksAndCriticVetoesUnrelatedHunks(t *testing.T) {
	oneHunk := "diff --git a/a.go b/a.go\n@@ -1,3 +1,3 @@\n-old\n+new\n"
	twoHunks := "diff --git a/a.go b/a.go\n@@ -1,3 +1,3 @@\n-old\n+new\n@@ -20,3 +20,4 @@\n+unrelatedValidation()\n"
	ranked := RankPassingCandidates([]EvaluatedCandidate{
		{Candidate: RepairCandidate{Index: 0, CodePatch: twoHunks}, DiffFingerprint: "fp2", DiffLines: 3},
		{Candidate: RepairCandidate{Index: 1, CodePatch: oneHunk}, DiffFingerprint: "fp1", DiffLines: 2},
	})
	if ranked[0].Candidate.Index != 1 {
		t.Fatalf("expected 1-hunk minimal candidate first, got index %d", ranked[0].Candidate.Index)
	}
	veto, reason, err := RunRootCauseCritic(context.Background(), &fakeCriticProvider{
		reply: "VERDICT: VETO\nREASON: second hunk adds unrelated to_zip validation not evidenced by the incident",
	}, "NPE on null from_zip", "null check missing on from_zip", "test", twoHunks)
	if err != nil || !veto || !strings.Contains(reason, "unrelated") {
		t.Fatalf("expected critic veto for unrelated hunk, got veto=%v reason=%q err=%v", veto, reason, err)
	}
}

func TestSyntheticMonitorExcludedAndNormalTrafficRetainedForLoadReplay(t *testing.T) {
	rt := &discovery.WorkloadRuntimeSpec{ReadinessPath: "/ready", LivenessPath: "/health"}
	inc := core.Incident{
		ID: "inc-user-oom",
		Signals: []core.Signal{
			{Kind: core.SignalProbeFailure, Name: "http_probe_failure", Labels: map[string]string{"url": "http://user-api:8080/ready"}, Message: "synthetic probe http://user-api:8080/ready failing"},
			{Kind: core.SignalHardFailure, Name: "CrashLoopBackOff", Message: "OOMKilled exit code 137"},
			{Kind: core.SignalMetricSample, Name: "http.request_rate", Labels: map[string]string{"source": "ebpf", "top_method": "POST", "top_route": "/auth/login"}},
		},
	}
	got := ExtractFailingRequestWithRuntime(inc, "", failureid.FailureIdentity{}, rt, nil)
	if got == nil || got.Method != "POST" || got.Path != "/auth/login" || got.Source != "ebpf_traffic" {
		t.Fatalf("expected normal eBPF traffic POST /auth/login (not synthetic /ready), got %+v", got)
	}
	// Without normal traffic, synthetic probe must still NOT be replayed.
	incNoTraffic := core.Incident{
		ID:      "inc-synth-only",
		Signals: inc.Signals[:1],
	}
	if got2 := ExtractFailingRequestWithRuntime(incNoTraffic, "", failureid.FailureIdentity{}, rt, nil); got2 != nil {
		t.Fatalf("expected nil for Sentinel synthetic probe failure, got %+v", got2)
	}
}
