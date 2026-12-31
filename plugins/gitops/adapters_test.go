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

func TestArgoCDAdapter_TrackingIDAnnotation(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	gvr := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

	app := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Application",
			"metadata": map[string]any{
				"name":      "bb-argo-app",
				"namespace": "argocd",
			},
			"spec": map[string]any{
				"syncPolicy": map[string]any{
					"automated": map[string]any{"prune": true, "selfHeal": true},
				},
			},
		},
	}

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		gvr: "ApplicationList",
	}, app)

	adapters, err := gitops.LoadBuiltinAdapters()
	if err != nil {
		t.Fatal(err)
	}
	eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

	entity := core.Entity{
		ID:    "k8s://bb-argocd/deployment/argo-app",
		Kind:  "deployment",
		Scope: "bb-argocd",
		Name:  "argo-app",
		Annotations: map[string]string{
			"argocd.argoproj.io/tracking-id": "bb-argo-app:apps/Deployment:bb-argocd/argo-app",
		},
	}

	tok, err := eng.PauseIfManaged(ctx, entity)
	if err != nil || tok == nil || tok.AdapterName != "argocd" || tok.Name != "bb-argo-app" || tok.Namespace != "argocd" {
		t.Fatalf("pause argocd failed: tok=%+v err=%v", tok, err)
	}
	got, err := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "bb-argo-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if auto, found, _ := unstructured.NestedMap(got.Object, "spec", "syncPolicy", "automated"); found && len(auto) > 0 {
		t.Fatalf("expected spec.syncPolicy.automated paused (nil), got %+v", auto)
	}

	if err := eng.Resume(ctx, tok); err != nil {
		t.Fatalf("resume argocd failed: %v", err)
	}
	gotAfter, _ := dyn.Resource(gvr).Namespace("argocd").Get(ctx, "bb-argo-app", metav1.GetOptions{})
	if selfHeal, _, _ := unstructured.NestedBool(gotAfter.Object, "spec", "syncPolicy", "automated", "selfHeal"); !selfHeal {
		t.Fatalf("expected spec.syncPolicy.automated.selfHeal=true after resume, got %+v", gotAfter.Object)
	}
}
