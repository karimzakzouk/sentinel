package ebpf

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type recordingSink struct {
	mu      sync.Mutex
	signals []core.Signal
}

func (r *recordingSink) UpsertEntity(context.Context, core.Entity) error     { return nil }
func (r *recordingSink) DeleteEntity(context.Context, core.EntityID) error   { return nil }
func (r *recordingSink) UpsertRelation(context.Context, core.Relation) error { return nil }
func (r *recordingSink) RecordChange(context.Context, core.Change) error     { return nil }
func (r *recordingSink) EmitSignal(_ context.Context, s core.Signal) error {
	r.mu.Lock()
	r.signals = append(r.signals, s)
	r.mu.Unlock()
	return nil
}

func (r *recordingSink) snapshot() []core.Signal {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]core.Signal, len(r.signals))
	copy(out, r.signals)
	return out
}

func TestParsePrometheusAndTargetInfoJoin(t *testing.T) {
	body := `# HELP target_info Target metadata
# TYPE target_info gauge
target_info{instance="10.0.0.5:8080",k8s_namespace_name="prod",k8s_deployment_name="payments-api",k8s_replicaset_name="payments-api-abc123",service_name="payments-api"} 1
http_server_request_duration_seconds_count{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="200"} 80
http_server_request_duration_seconds_count{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="502"} 20
http_server_request_duration_seconds_sum{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="200"} 1.6
http_server_request_duration_seconds_sum{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="502"} 0.4
http_server_request_duration_seconds_bucket{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="200",le="0.01"} 20
http_server_request_duration_seconds_bucket{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="200",le="0.05"} 78
http_server_request_duration_seconds_bucket{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="200",le="0.1"} 80
http_server_request_duration_seconds_bucket{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="200",le="+Inf"} 80
http_server_request_duration_seconds_bucket{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="502",le="0.05"} 20
http_server_request_duration_seconds_bucket{instance="10.0.0.5:8080",http_request_method="POST",http_route="/charge",http_response_status_code="502",le="+Inf"} 20
`

	samples := ParsePrometheusText(body)
	if len(samples) < 10 {
		t.Fatalf("expected >=10 samples, got %d", len(samples))
	}

	mapper := NewWorkloadMapper(nil, nil)
	tracker := newSeriesDeltaTracker()
	t0 := time.Now().UTC()

	// Scrape 0 seeds counters.
	acc0 := make(map[string]*workloadAccum)
	_, seeded := tracker.DeltaFromScrape("http://obi:8999/metrics", t0, samples, func(l map[string]string) (core.EntityID, string, string, bool) {
		return mapper.Resolve(context.Background(), l)
	}, nil, acc0)
	if !seeded || len(acc0) != 0 {
		t.Fatalf("expected initial scrape to seed without emitting deltas")
	}

	// Scrape 1 adds 10 more 200s and 10 more 502s over 5s.
	body2 := strings.ReplaceAll(body, "} 80", "} 90")
	body2 = strings.ReplaceAll(body2, "} 20", "} 30")
	acc1 := make(map[string]*workloadAccum)
	dt, seeded := tracker.DeltaFromScrape("http://obi:8999/metrics", t0.Add(5*time.Second), ParsePrometheusText(body2), func(l map[string]string) (core.EntityID, string, string, bool) {
		return mapper.Resolve(context.Background(), l)
	}, nil, acc1)
	if seeded {
		t.Fatalf("second scrape should not be marked seeded")
	}
	wins := finalizeWindows(acc1, dt, t0.Add(5*time.Second))
	if len(wins) != 1 {
		t.Fatalf("expected 1 window, got %d", len(wins))
	}
	w := wins[0]
	if w.EntityID != "k8s://prod/deployment/payments-api" {
		t.Fatalf("unexpected entityID: %s", w.EntityID)
	}
	if w.TotalRequests != 20 || w.ErrorRequests != 10 {
		t.Fatalf("expected 20 total / 10 errors, got %.0f / %.0f", w.TotalRequests, w.ErrorRequests)
	}
	if w.ErrorRate < 0.49 || w.ErrorRate > 0.51 {
		t.Fatalf("expected ~0.50 error rate, got %.3f", w.ErrorRate)
	}
	if w.TopErrorCode != "502" || w.TopErrorMethod != "POST" || w.TopErrorRoute != "/charge" {
		t.Fatalf("unexpected error metadata: code=%s method=%s route=%s", w.TopErrorCode, w.TopErrorMethod, w.TopErrorRoute)
	}
	if w.RequestRateRPS < 3.9 || w.RequestRateRPS > 4.1 {
		t.Fatalf("expected ~4.0 rps, got %.2f", w.RequestRateRPS)
	}
}

func TestWorkloadMapperOwnerReferences(t *testing.T) {
	kc := fake.NewSimpleClientset(
		&appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "payments-api-7f8b",
				Namespace: "shop",
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "Deployment", Name: "payments-api"},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "payments-api-7f8b-xyz",
				Namespace: "shop",
				Labels:    map[string]string{"pod-template-hash": "7f8b"},
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "ReplicaSet", Name: "payments-api-7f8b"},
				},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ledger-0",
				Namespace: "shop",
				OwnerReferences: []metav1.OwnerReference{
					{Kind: "StatefulSet", Name: "ledger"},
				},
			},
		},
	)

	mapper := NewWorkloadMapper(kc, []string{"kube-system"})

	eid, ns, rev, ok := mapper.Resolve(context.Background(), map[string]string{
		"k8s_namespace_name": "shop",
		"k8s_pod_name":       "payments-api-7f8b-xyz",
	})
	if !ok || eid != "k8s://shop/deployment/payments-api" || ns != "shop" || rev != "7f8b" {
		t.Fatalf("unexpected pod->rs->deployment mapping: ok=%v eid=%s ns=%s rev=%s", ok, eid, ns, rev)
	}

	eid2, _, _, ok2 := mapper.Resolve(context.Background(), map[string]string{
		"k8s_namespace_name": "shop",
		"k8s_pod_name":       "ledger-0",
	})
	if !ok2 || eid2 != "k8s://shop/statefulset/ledger" {
		t.Fatalf("unexpected statefulset mapping: ok=%v eid=%s", ok2, eid2)
	}

	_, _, _, okEx := mapper.Resolve(context.Background(), map[string]string{
		"k8s_namespace_name":  "kube-system",
		"k8s_deployment_name": "coredns",
	})
	if okEx {
		t.Fatalf("excluded namespace kube-system should not map")
	}
}

func TestGoldenBaselineErrorSpikeLatencyAndDecoy(t *testing.T) {
	tr := NewGoldenBaselineTracker(SensitivityPolicy{
		MinWarmupWindows:      3,
		MinRequestsPerWindow:  5,
		ZeroBaselineErrorRate: 0.05,
		LatencyMultiplier:     3.0,
		ConsecutiveAnomalies:  2,
	})
	now := time.Now().UTC()

	// Warm up both payments-api and healthy decoy with 3 clean windows.
	for i := 0; i < 3; i++ {
		if a := tr.Observe(GoldenSignalWindow{
			EntityID:       "k8s://prod/deployment/payments-api",
			Namespace:      "prod",
			Protocol:       "http",
			RevisionHint:   "rs-v1",
			TotalRequests:  20,
			ErrorRequests:  0,
			RequestRateRPS: 4.0,
			ErrorRate:      0.0,
			P95LatencyMs:   15.0,
			ObservedAt:     now.Add(time.Duration(i) * 5 * time.Second),
		}, false); len(a) != 0 {
			t.Fatalf("unexpected warmup anomaly: %+v", a)
		}
		if a := tr.Observe(GoldenSignalWindow{
			EntityID:       "k8s://prod/deployment/decoy-api",
			Namespace:      "prod",
			Protocol:       "http",
			RevisionHint:   "rs-d1",
			TotalRequests:  20,
			ErrorRequests:  0,
			RequestRateRPS: 4.0,
			ErrorRate:      0.0,
			P95LatencyMs:   12.0,
			ObservedAt:     now.Add(time.Duration(i) * 5 * time.Second),
		}, false); len(a) != 0 {
			t.Fatalf("unexpected decoy warmup anomaly: %+v", a)
		}
	}

	// Deploy v2 on payments-api that silently returns 502s.
	var fired []GoldenAnomaly
	for i := 0; i < 2; i++ {
		fired = tr.Observe(GoldenSignalWindow{
			EntityID:       "k8s://prod/deployment/payments-api",
			Namespace:      "prod",
			Protocol:       "http",
			RevisionHint:   "rs-v2",
			TotalRequests:  20,
			ErrorRequests:  10,
			TopErrorCode:   "502",
			TopErrorMethod: "GET",
			TopErrorRoute:  "/pay",
			RequestRateRPS: 4.0,
			ErrorRate:      0.5,
			P95LatencyMs:   18.0,
			ObservedAt:     now.Add(time.Duration(3+i) * 5 * time.Second),
		}, true)
		// Healthy decoy continues with 0% errors — must never fire.
		decoyA := tr.Observe(GoldenSignalWindow{
			EntityID:       "k8s://prod/deployment/decoy-api",
			Namespace:      "prod",
			Protocol:       "http",
			RevisionHint:   "rs-d1",
			TotalRequests:  20,
			ErrorRequests:  0,
			RequestRateRPS: 4.0,
			ErrorRate:      0.0,
			P95LatencyMs:   14.0,
			ObservedAt:     now.Add(time.Duration(3+i) * 5 * time.Second),
		}, false)
		if len(decoyA) != 0 {
			t.Fatalf("healthy decoy must not trigger anomaly: %+v", decoyA)
		}
	}
	if len(fired) != 1 || fired[0].Kind != "error_rate_spike" || !fired[0].NewRevision {
		t.Fatalf("expected error_rate_spike with NewRevision=true, got %+v", fired)
	}

	// Latency regression on decoy-api (12ms -> 80ms across 2 windows).
	var latFired []GoldenAnomaly
	for i := 0; i < 2; i++ {
		latFired = tr.Observe(GoldenSignalWindow{
			EntityID:       "k8s://prod/deployment/decoy-api",
			Namespace:      "prod",
			Protocol:       "http",
			RevisionHint:   "rs-d2",
			TotalRequests:  20,
			ErrorRequests:  0,
			RequestRateRPS: 4.0,
			ErrorRate:      0.0,
			P95LatencyMs:   80.0,
			ObservedAt:     now.Add(time.Duration(5+i) * 5 * time.Second),
		}, true)
	}
	if len(latFired) != 1 || latFired[0].Kind != "latency_regression" {
		t.Fatalf("expected latency_regression, got %+v", latFired)
	}
}

func TestColdStartAlreadyBrokenServiceNotFoldedIntoBaseline(t *testing.T) {
	tr := NewGoldenBaselineTracker(SensitivityPolicy{
		MinWarmupWindows:     3,
		MinRequestsPerWindow: 5,
		ColdStartErrorRate:   0.25,
		ConsecutiveAnomalies: 2,
	})
	now := time.Now().UTC()
	var got []GoldenAnomaly
	for i := 0; i < 2; i++ {
		got = tr.Observe(GoldenSignalWindow{
			EntityID:       "k8s://prod/deployment/broken-on-boot",
			Namespace:      "prod",
			Protocol:       "http",
			TotalRequests:  10,
			ErrorRequests:  8,
			TopErrorCode:   "502",
			RequestRateRPS: 2.0,
			ErrorRate:      0.8,
			ObservedAt:     now.Add(time.Duration(i) * 5 * time.Second),
		}, false)
	}
	if len(got) != 1 || got[0].Kind != "error_rate_spike" {
		t.Fatalf("expected cold-start anomaly, got %+v", got)
	}
}

func TestHonestDegradationReasons(t *testing.T) {
	// 1. Disabled by config
	f := false
	pDisabled := New(config.EBPFConfig{Enabled: &f}, nil)
	if err := pDisabled.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP signal unavailable:") {
		t.Fatalf("expected honest unavailable error when disabled, got %v", err)
	}

	// 2. CrashLoopBackOff agent pod (e.g. missing BTF / CAP_BPF)
	kcCrash := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sentinel-ebpf-node1",
			Namespace: "sentinel-system",
			Labels: map[string]string{
				"app.kubernetes.io/component": "ebpf-agent",
				"app.kubernetes.io/part-of":   "sentinel",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "obi",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason:  "CrashLoopBackOff",
							Message: "kernel BTF not found",
						},
					},
				},
			},
		},
	})
	pCrash := New(config.EBPFConfig{AgentNamespace: "sentinel-system"}, kcCrash)
	pCrash.ScrapeOnce(context.Background(), nil)
	err := pCrash.Health(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP signal unavailable:") || !strings.Contains(err.Error(), "CrashLoopBackOff") {
		t.Fatalf("expected CrashLoopBackOff degradation reason, got %v", err)
	}

	// 3. Unschedulable DaemonSet (e.g. GKE Autopilot / PodSecurity Admission)
	kcAutopilot := fake.NewSimpleClientset(&appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sentinel-ebpf",
			Namespace: "sentinel-system",
			Labels: map[string]string{
				"app.kubernetes.io/component": "ebpf-agent",
				"app.kubernetes.io/part-of":   "sentinel",
			},
		},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 0},
	})
	pAuto := New(config.EBPFConfig{AgentNamespace: "sentinel-system"}, kcAutopilot)
	pAuto.ScrapeOnce(context.Background(), nil)
	err = pAuto.Health(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP signal unavailable:") || !strings.Contains(err.Error(), "scheduled 0 pods") {
		t.Fatalf("expected Autopilot/0-pods degradation reason, got %v", err)
	}
}

func TestEndToEndScrapeToDetectorAndVerifierEnrichment(t *testing.T) {
	var mu sync.Mutex
	okCount := 0
	errCount := 0
	rsName := "payments-v1"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		ok := okCount
		ec := errCount
		rs := rsName
		mu.Unlock()
		fmt.Fprintf(w, `target_info{instance="10.1.0.2:8080",k8s_namespace_name="prod",k8s_deployment_name="payments-api",k8s_replicaset_name="%s"} 1`+"\n", rs)
		fmt.Fprintf(w, `http_server_request_duration_seconds_count{instance="10.1.0.2:8080",http_request_method="GET",http_route="/pay",http_response_status_code="200"} %d`+"\n", ok)
		if ec > 0 {
			fmt.Fprintf(w, `http_server_request_duration_seconds_count{instance="10.1.0.2:8080",http_request_method="GET",http_route="/pay",http_response_status_code="502"} %d`+"\n", ec)
		}
	}))
	defer srv.Close()

	cfg := config.EBPFConfig{
		StaticTargets:         []string{srv.URL},
		ScrapeInterval:        time.Second,
		MinWarmupWindows:      2,
		MinRequestsPerWindow:  5,
		ZeroBaselineErrorRate: 0.05,
		ConsecutiveAnomalies:  1,
	}
	p := New(cfg, nil)
	sink := &recordingSink{}

	// Scrape 0: seed.
	p.ScrapeOnce(context.Background(), sink)
	if err := p.Health(context.Background()); err != nil {
		t.Fatalf("expected healthy plugin after scrape, got %v", err)
	}

	// 2 healthy warmup windows (10 x 200 each).
	for i := 0; i < 2; i++ {
		mu.Lock()
		okCount += 10
		mu.Unlock()
		p.ScrapeOnce(context.Background(), sink)
	}

	// Rollout v2 with silent 502s (10 x 502).
	mu.Lock()
	rsName = "payments-v2"
	errCount += 10
	mu.Unlock()
	p.ScrapeOnce(context.Background(), sink)

	// Verify anomaly signal was emitted and accepted by Detector as golden_signal_anomaly.
	det := detect.New(config.Default().Detection, nil, nil)
	foundAnomaly := false
	for _, sig := range sink.snapshot() {
		if sig.Labels["baseline_anomaly"] == "true" {
			d, err := det.Evaluate(context.Background(), sig)
			if err != nil {
				t.Fatalf("detector error: %v", err)
			}
			if d == nil || d.Kind != "golden_signal_anomaly" {
				t.Fatalf("expected golden_signal_anomaly detection, got %+v", d)
			}
			if sig.Labels["new_revision"] != "true" || sig.Labels["status_code"] != "502" {
				t.Fatalf("expected new_revision=true and status_code=502, got %+v", sig.Labels)
			}
			foundAnomaly = true
		}
	}
	if !foundAnomaly {
		t.Fatalf("expected baseline anomaly signal to be emitted")
	}

	// Verify Verifier snapshot enrichment provides real measured RPS without /metrics.
	snap := verify.Snapshot{ReadyEndpoints: 1, DesiredEndpoints: 1}
	if !p.EnrichSnapshot("k8s://prod/deployment/payments-api", &snap) {
		t.Fatalf("expected EnrichSnapshot to populate traffic")
	}
	if snap.ObservedTrafficRPS <= 0 || len(snap.PreErrorSamples) == 0 || len(snap.PostErrorSamples) == 0 {
		t.Fatalf("expected positive RPS and error samples, got %+v", snap)
	}
}

type stubSelfTraffic struct {
	rps   float64
	paths []string
}

func (s stubSelfTraffic) OwnProbeRPS(core.EntityID) float64 { return s.rps }
func (s stubSelfTraffic) MetricsPaths(core.EntityID) []string { return s.paths }

func TestDiscoveredProbePathExclusionAndSelfProbeSubtraction(t *testing.T) {
	kc := fake.NewSimpleClientset(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web-silenced", Namespace: "bb-auto"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"prometheus.io/path": "/custom-metrics"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8081)},
							},
						},
					}},
				},
			},
		},
	})

	scrapeNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		scrapeNum++
		n := scrapeNum * 10
		fmt.Fprintf(w, `target_info{instance="10.0.0.9:8081",k8s_namespace_name="bb-auto",k8s_deployment_name="web-silenced"} 1`+"\n")
		// Only kubelet readiness probe (/healthz), prometheus scrape (/custom-metrics), and prober (/stats) — zero user traffic!
		fmt.Fprintf(w, `http_server_request_duration_seconds_count{instance="10.0.0.9:8081",http_request_method="GET",http_route="/healthz",http_response_status_code="200"} %d`+"\n", n)
		fmt.Fprintf(w, `http_server_request_duration_seconds_count{instance="10.0.0.9:8081",http_request_method="GET",http_route="/custom-metrics",http_response_status_code="200"} %d`+"\n", n)
		fmt.Fprintf(w, `http_server_request_duration_seconds_count{instance="10.0.0.9:8081",http_request_method="GET",http_route="/stats",http_response_status_code="200"} %d`+"\n", n)
	}))
	defer srv.Close()

	p := New(config.EBPFConfig{
		StaticTargets:  []string{srv.URL},
		ScrapeInterval: time.Second,
	}, kc).WithSelfTrafficProvider(stubSelfTraffic{rps: 0.5, paths: []string{"/stats"}})

	sink := &recordingSink{}
	p.ScrapeOnce(context.Background(), sink) // seed
	p.ScrapeOnce(context.Background(), sink) // delta window: all routes excluded -> 0 user traffic!

	snap := verify.Snapshot{ReadyEndpoints: 1, DesiredEndpoints: 1}
	if p.EnrichSnapshot("k8s://bb-auto/deployment/web-silenced", &snap) && snap.ObservedTrafficRPS > 0 {
		t.Fatalf("expected 0 user RPS when only probe/metrics paths receive traffic, got %.2f", snap.ObservedTrafficRPS)
	}

	// Also verify EnrichSnapshot never overrides a Prober-verified RequireTraffic=true zero RPS.
	p.tracker.Observe(GoldenSignalWindow{
		EntityID:       "k8s://bb-auto/deployment/web-silenced",
		Namespace:      "bb-auto",
		Protocol:       "http",
		TotalRequests:  10,
		RequestRateRPS: 2.5,
		ObservedAt:     time.Now().UTC(),
	}, false)
	verifiedZero := verify.Snapshot{ReadyEndpoints: 1, DesiredEndpoints: 1, RequireTraffic: true, ObservedTrafficRPS: 0}
	p.EnrichSnapshot("k8s://bb-auto/deployment/web-silenced", &verifiedZero)
	if verifiedZero.ObservedTrafficRPS != 0 {
		t.Fatalf("expected EnrichSnapshot to preserve Prober-verified 0 RPS when RequireTraffic=true, got %.2f", verifiedZero.ObservedTrafficRPS)
	}
}
