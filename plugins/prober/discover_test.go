package prober_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/prober"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDiscoverTargets_FromPodProbesAnnotationsAndServiceMonitor(t *testing.T) {
	ctx := context.Background()
	dep1 := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "prod"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"app": "api"},
					Annotations: map[string]string{"prometheus.io/scrape": "true", "prometheus.io/port": "9090", "prometheus.io/path": "/prom"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "api",
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8080)},
							},
						},
					}},
				},
			},
		},
	}
	svc1 := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "api-svc", Namespace: "prod"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "api"},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080)},
				{Name: "metrics", Port: 9090, TargetPort: intstr.FromInt(9090)},
			},
		},
	}

	sts2 := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "prod"},
		Spec: appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "worker"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "worker",
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{Path: "/live", Port: intstr.FromInt(8081)},
							},
						},
					}},
				},
			},
		},
	}
	svc2 := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-svc", Namespace: "prod", Labels: map[string]string{"monitor": "worker"}},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "worker"},
			Ports:    []corev1.ServicePort{{Name: "http", Port: 8081, TargetPort: intstr.FromInt(8081)}},
		},
	}
	smGVR := schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}
	sm := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "monitoring.coreos.com/v1",
			"kind":       "ServiceMonitor",
			"metadata":   map[string]any{"name": "worker-sm", "namespace": "prod"},
			"spec": map[string]any{
				"selector":  map[string]any{"matchLabels": map[string]any{"monitor": "worker"}},
				"endpoints": []any{map[string]any{"port": "http", "path": "/custom-metrics"}},
			},
		},
	}

	kc := fake.NewSimpleClientset(dep1, svc1, sts2, svc2)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		smGVR: "ServiceMonitorList",
	}, sm)

	targets := prober.DiscoverTargets(ctx, kc, dyn, "prod", nil)
	if len(targets) != 2 {
		t.Fatalf("expected 2 discovered targets, got %+v", targets)
	}
	byID := map[string]config.ProbeTargetConfig{}
	for _, tg := range targets {
		byID[tg.EntityID] = tg
	}
	if api := byID["k8s://prod/deployment/api"]; api.URL != "http://api-svc.prod.svc.cluster.local:80/healthz" || api.MetricsURL != "http://api-svc.prod.svc.cluster.local:9090/prom" {
		t.Fatalf("unexpected api target: %+v", api)
	}
	if wk := byID["k8s://prod/statefulset/worker"]; wk.URL != "http://worker-svc.prod.svc.cluster.local:8081/live" || wk.MetricsURL != "http://worker-svc.prod.svc.cluster.local:8081/custom-metrics" {
		t.Fatalf("unexpected worker target: %+v", wk)
	}
}

func TestEmpiricalTrafficCounterDiscovery_NonStandardCounterName(t *testing.T) {
	ctx := context.Background()
	var customHits atomic.Int64
	customHits.Store(100)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			customHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/metrics":
			_, _ = fmt.Fprintf(w, "# TYPE go_goroutines gauge\ngo_goroutines 42\n# TYPE acme_checkout_orders_total counter\nacme_checkout_orders_total{env=\"prod\"} %d\n", customHits.Load())
		}
	}))
	defer srv.Close()

	p := prober.New(50 * time.Millisecond)
	eid := core.EntityID("k8s://prod/deployment/checkout")
	p.AddTarget(config.ProbeTargetConfig{
		EntityID:   string(eid),
		URL:        srv.URL + "/healthz",
		MetricsURL: srv.URL + "/metrics",
		Interval:   50 * time.Millisecond,
	})

	// First snapshot captures initial baseline counters.
	_ = p.CollectSnapshot(ctx, nil, eid)
	// Simulate real external user traffic incrementing the non-standard counter.
	customHits.Add(20)
	time.Sleep(80 * time.Millisecond)
	// Second snapshot empirically observes acme_checkout_orders_total moving and computes RPS > 0!
	snap := p.CollectSnapshot(ctx, nil, eid)
	if snap.ObservedTrafficRPS <= 0 {
		t.Fatalf("expected empirical counter discovery to measure RPS > 0 for acme_checkout_orders_total, got %v", snap.ObservedTrafficRPS)
	}
}
