package kubernetes

import (
	"context"
	"strings"
	"testing"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/pkg/core"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestInspectWorkloadDependencies_RealMarketlyClusterSpecs(t *testing.T) {
	kc := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "marketly-db-credentials", Namespace: "marketly"},
			Data: map[string][]byte{
				"checkout-url": []byte("postgresql://marketly:SUPER-SECRET-PROD-PW@postgres.marketly.svc.cluster.local:5432/checkout"),
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "marketly-redis-credentials", Namespace: "marketly"},
			Data: map[string][]byte{
				"url": []byte("redis://:REDIS-SECRET-PW@redis.marketly.svc.cluster.local:6379/0"),
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: "marketly"},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "postgres"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "postgres", Image: "postgres:16-alpine"}},
					},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: "marketly"},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "postgres"},
				Ports:    []corev1.ServicePort{{Port: 5432}},
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "marketly"},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "redis"}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "redis", Image: "redis:7-alpine"}},
					},
				},
			},
		},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "marketly"},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": "redis"},
				Ports:    []corev1.ServicePort{{Port: 6379}},
			},
		},
		&appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "checkout-api", Namespace: "marketly"},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "app",
							Image: "ghcr.io/marketly-org/checkout-api:sha-c1a7098",
							Env: []corev1.EnvVar{{
								Name: "CHECKOUT_DATABASE_URL",
								ValueFrom: &corev1.EnvVarSource{
									SecretKeyRef: &corev1.SecretKeySelector{
										LocalObjectReference: corev1.LocalObjectReference{Name: "marketly-db-credentials"},
										Key:                  "checkout-url",
									},
								},
							}},
						}},
					},
				},
			},
		},
	)

	cctx := InspectWorkloadDependencies(context.Background(), kc, core.EntityID("k8s://marketly/deployment/checkout-api"))
	if cctx == nil {
		t.Fatal("expected non-nil ClusterDependencyContext")
	}
	hint := cctx.SecretHints["CHECKOUT_DATABASE_URL"]
	if strings.Contains(hint, "SUPER-SECRET-PROD-PW") {
		t.Fatalf("real secret password leaked into SecretHints: %q", hint)
	}
	if !strings.Contains(hint, "postgres.marketly.svc.cluster.local:5432/checkout") {
		t.Fatalf("expected sanitized topology hint, got %q", hint)
	}

	plan := discovery.DiscoverDependenciesWithCluster(t.TempDir(), cctx)
	if len(plan.Services) != 1 || plan.Services[0].Name != "postgres" || plan.Services[0].Image != "postgres:16-alpine" {
		t.Fatalf("expected postgres:16-alpine sidecar, got %+v", plan.Services)
	}
	if got := plan.Env["CHECKOUT_DATABASE_URL"]; !strings.Contains(got, "127.0.0.1:5432/checkout") || strings.Contains(got, "SUPER-SECRET-PROD-PW") {
		t.Fatalf("unexpected sandbox CHECKOUT_DATABASE_URL: %q", got)
	}
}
