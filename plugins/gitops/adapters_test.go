package gitops_test

import (
	"context"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func TestDynamicPatchClientFluxPauseAndResume(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}

	ks := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata": map[string]any{
				"name":      "apps",
				"namespace": "flux-system",
			},
			"spec": map[string]any{
				"suspend": false,
			},
		},
	}

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		gvr: "KustomizationList",
	}, ks)

	adapters, err := gitops.LoadBuiltinAdapters()
	if err != nil {
		t.Fatal(err)
	}
	eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

	entity := core.Entity{
		ID:     "k8s://prod/deployment/checkout",
		Kind:   "deployment",
		Name:   "checkout",
		Scope:  "prod",
		Labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "apps", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"},
	}

	tok, err := eng.PauseIfManaged(ctx, entity)
	if err != nil || tok == nil || tok.AdapterName != "flux-kustomization" {
		t.Fatalf("pause flux failed: tok=%+v err=%v", tok, err)
	}
	got, err := dyn.Resource(gvr).Namespace("flux-system").Get(ctx, "apps", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if susp, _, _ := unstructured.NestedBool(got.Object, "spec", "suspend"); !susp {
		t.Fatalf("expected spec.suspend=true after pause, got %v", got.Object)
	}

	if err := eng.Resume(ctx, tok); err != nil {
		t.Fatalf("resume flux failed: %v", err)
	}
	gotAfter, _ := dyn.Resource(gvr).Namespace("flux-system").Get(ctx, "apps", metav1.GetOptions{})
	if susp, _, _ := unstructured.NestedBool(gotAfter.Object, "spec", "suspend"); susp {
		t.Fatalf("expected spec.suspend=false after resume, got %v", gotAfter.Object)
	}
}

func makeArgoApp(name, targetNS, targetDep string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":      name,
				"namespace": "argocd",
			},
			"spec": map[string]any{
				"syncPolicy": map[string]any{
					"automated": map[string]any{"prune": true, "selfHeal": true},
				},
			},
			"status": map[string]any{
				"resources": []any{
					map[string]any{
						"group":     "apps",
						"kind":      "Deployment",
						"namespace": targetNS,
						"name":      targetDep,
					},
				},
			},
		},
	}
}

func TestArgoCDAdapter_AllTrackingMethodsAndHelmNonCollision(t *testing.T) {
	ctx := context.Background()
	gvr := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	adapters, err := gitops.LoadBuiltinAdapters()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		entity core.Entity
	}{
		{
			name: "annotation_tracking_argo3",
			entity: core.Entity{
				ID:    "k8s://bb-argocd/deployment/argo-app",
				Kind:  "deployment",
				Scope: "bb-argocd",
				Name:  "argo-app",
				Annotations: map[string]string{
					"argocd.argoproj.io/tracking-id": "bb-argo-app:apps/Deployment:bb-argocd/argo-app",
				},
			},
		},
		{
			name: "label_tracking_argo2_default",
			entity: core.Entity{
				ID:    "k8s://bb-argocd/deployment/argo-app",
				Kind:  "deployment",
				Scope: "bb-argocd",
				Name:  "argo-app",
				Labels: map[string]string{
					"app.kubernetes.io/instance": "bb-argo-app",
				},
			},
		},
		{
			name: "status_resources_fallback_no_labels_or_annotations",
			entity: core.Entity{
				ID:    "k8s://bb-argocd/deployment/argo-app",
				Kind:  "deployment",
				Scope: "bb-argocd",
				Name:  "argo-app",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
				gvr: "ApplicationList",
			}, makeArgoApp("bb-argo-app", "bb-argocd", "argo-app"))
			eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

			tok, err := eng.PauseIfManaged(ctx, tc.entity)
			if err != nil || tok == nil || tok.AdapterName != "argocd" || tok.Name != "bb-argo-app" || tok.Namespace != "argocd" {
				t.Fatalf("pause argocd (%s) failed: tok=%+v err=%v", tc.name, tok, err)
			}
			got, err := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "bb-argo-app", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if auto, found, _ := unstructured.NestedMap(got.Object, "spec", "syncPolicy", "automated"); found && len(auto) > 0 {
				t.Fatalf("expected spec.syncPolicy.automated paused (nil), got %+v", auto)
			}

			if err := eng.Resume(ctx, tok); err != nil {
				t.Fatalf("resume argocd (%s) failed: %v", tc.name, err)
			}
			gotAfter, _ := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "bb-argo-app", metav1.GetOptions{})
			if selfHeal, _, _ := unstructured.NestedBool(gotAfter.Object, "spec", "syncPolicy", "automated", "selfHeal"); !selfHeal {
				t.Fatalf("expected spec.syncPolicy.automated.selfHeal=true after resume, got %+v", gotAfter.Object)
			}
		})
	}

	t.Run("helm_workload_with_instance_label_does_not_match_argocd", func(t *testing.T) {
		scheme := runtime.NewScheme()
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			gvr: "ApplicationList",
		})
		eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

		helmEntity := core.Entity{
			ID:    "k8s://prod/deployment/my-chart",
			Kind:  "deployment",
			Scope: "prod",
			Name:  "my-chart",
			Labels: map[string]string{
				"app.kubernetes.io/instance":   "my-helm-release",
				"app.kubernetes.io/managed-by": "Helm",
			},
		}
		tok, err := eng.PauseIfManaged(ctx, helmEntity)
		if err != nil {
			t.Fatalf("unexpected error for helm workload: %v", err)
		}
		if tok != nil {
			t.Fatalf("expected nil pause token for non-Argo Helm workload, got %+v", tok)
		}
	})
}

func TestArgoCDResume_PreservesExactSyncPolicy(t *testing.T) {
	ctx := context.Background()
	gvr := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	adapters, err := gitops.LoadBuiltinAdapters()
	if err != nil {
		t.Fatal(err)
	}
	entity := core.Entity{
		ID:    "k8s://prod/deployment/checkout",
		Kind:  "deployment",
		Scope: "prod",
		Name:  "checkout",
		Annotations: map[string]string{
			"argocd.argoproj.io/tracking-id": "checkout-app:apps/Deployment:prod/checkout",
		},
	}

	t.Run("automated_sync_off_stays_off", func(t *testing.T) {
		app := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata":   map[string]any{"name": "checkout-app", "namespace": "argocd"},
				"spec": map[string]any{
					"syncPolicy": map[string]any{
						"syncOptions": []any{"CreateNamespace=true"},
					},
				},
			},
		}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			gvr: "ApplicationList",
		}, app)
		eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

		tok, err := eng.PauseIfManaged(ctx, entity)
		if err != nil || tok == nil {
			t.Fatalf("pause failed: tok=%+v err=%v", tok, err)
		}
		if !tok.AlreadyPaused {
			t.Fatalf("expected AlreadyPaused=true when automated sync is off, got %+v", tok)
		}
		if err := eng.Resume(ctx, tok); err != nil {
			t.Fatalf("resume failed: %v", err)
		}
		got, err := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "checkout-app", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if auto, found, _ := unstructured.NestedMap(got.Object, "spec", "syncPolicy", "automated"); found && len(auto) > 0 {
			t.Fatalf("resume unexpectedly enabled automated sync: %+v", auto)
		}
	})

	t.Run("prune_false_restored_verbatim", func(t *testing.T) {
		app := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "argoproj.io/v1alpha1",
				"kind":       "Application",
				"metadata":   map[string]any{"name": "checkout-app", "namespace": "argocd"},
				"spec": map[string]any{
					"syncPolicy": map[string]any{
						"automated": map[string]any{
							"prune":      false,
							"selfHeal":   true,
							"allowEmpty": false,
						},
					},
				},
			},
		}
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			gvr: "ApplicationList",
		}, app)
		eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

		tok, err := eng.PauseIfManaged(ctx, entity)
		if err != nil || tok == nil || tok.AlreadyPaused {
			t.Fatalf("pause failed: tok=%+v err=%v", tok, err)
		}
		paused, _ := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "checkout-app", metav1.GetOptions{})
		if auto, found, _ := unstructured.NestedMap(paused.Object, "spec", "syncPolicy", "automated"); found && len(auto) > 0 {
			t.Fatalf("expected automated paused, got %+v", auto)
		}

		if err := eng.Resume(ctx, tok); err != nil {
			t.Fatalf("resume failed: %v", err)
		}
		got, err := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "checkout-app", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		prune, foundPrune, _ := unstructured.NestedBool(got.Object, "spec", "syncPolicy", "automated", "prune")
		selfHeal, foundSelfHeal, _ := unstructured.NestedBool(got.Object, "spec", "syncPolicy", "automated", "selfHeal")
		allowEmpty, foundAllowEmpty, _ := unstructured.NestedBool(got.Object, "spec", "syncPolicy", "automated", "allowEmpty")
		if !foundPrune || prune != false || !foundSelfHeal || selfHeal != true || !foundAllowEmpty || allowEmpty != false {
			t.Fatalf("resume did not restore original syncPolicy verbatim: %+v", got.Object)
		}
	})
}
