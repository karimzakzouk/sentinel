package gitops_test

import (
	"context"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDiscoverAdapters_GenericCRDAndUserOverride(t *testing.T) {
	ctx := context.Background()
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	iaGVR := schema.GroupVersionResource{Group: "sentinel.io", Version: "v1alpha1", Resource: "integrationadapters"}

	// Third-party GitOps CRD (e.g. Carvel kapp-controller App) with spec.paused + status.deployedResources
	kappCRD := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1",
			"kind":       "CustomResourceDefinition",
			"metadata":   map[string]any{"name": "apps.kappctrl.k14s.io"},
			"spec": map[string]any{
				"group": "kappctrl.k14s.io",
				"names": map[string]any{"kind": "App"},
				"versions": []any{
					map[string]any{
						"name":    "v1alpha1",
						"storage": true,
						"schema": map[string]any{
							"openAPIV3Schema": map[string]any{
								"properties": map[string]any{
									"spec": map[string]any{
										"properties": map[string]any{"paused": map[string]any{"type": "boolean"}},
									},
									"status": map[string]any{
										"properties": map[string]any{"deployedResources": map[string]any{"type": "array"}},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	// User override IntegrationAdapter CR
	userOverrideCR := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "sentinel.io/v1alpha1",
			"kind":       "IntegrationAdapter",
			"metadata":   map[string]any{"name": "discovered-kappctrl-k14s-io-app"},
			"spec": map[string]any{
				"category": "gitops",
				"priority": int64(999),
				"ownerRef": map[string]any{"apiVersion": "kappctrl.k14s.io/v1alpha1", "kind": "App"},
			},
		},
	}

	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		crdGVR: "CustomResourceDefinitionList",
		iaGVR:  "IntegrationAdapterList",
	}, kappCRD, userOverrideCR)

	kc := fake.NewSimpleClientset()
	fd := kc.Discovery().(*fakediscovery.FakeDiscovery)
	fd.Resources = []*metav1.APIResourceList{{
		GroupVersion: "argoproj.io/v1alpha1",
		APIResources: []metav1.APIResource{{Name: "applications", Kind: "Application", Namespaced: true}},
	}}

	disc, overrides := gitops.DiscoverAdapters(ctx, fd, dyn)
	if len(disc) < 2 {
		t.Fatalf("expected >=2 discovered adapters (kapp App + ArgoCD Application), got %d", len(disc))
	}
	if len(overrides) != 1 {
		t.Fatalf("expected 1 user override CR, got %d", len(overrides))
	}
	merged := gitops.MergeAdapters(overrides, disc, []plugin.IntegrationAdapter{})
	if merged[0].Metadata.Name != "discovered-kappctrl-k14s-io-app" || merged[0].Spec.Priority < 1000 {
		t.Fatalf("expected user override to win highest priority, got %+v", merged[0])
	}
}

func TestExtractGitOpsSyncChange_ArgoAndFlux(t *testing.T) {
	argoObj := map[string]any{
		"kind":     "Application",
		"metadata": map[string]any{"name": "payments"},
		"spec": map[string]any{
			"source": map[string]any{
				"repoURL":        "https://github.com/acme/payments",
				"targetRevision": "release",
				"path":           "k8s/prod",
			},
		},
		"status": map[string]any{
			"sync": map[string]any{"revision": "deadbeef1234567890abcdef1234567890abcdef"},
		},
	}
	chg, ok := gitops.ExtractGitOpsSyncChange(argoObj, core.EntityID("k8s://prod/deployment/pay"))
	if !ok || chg.Kind != "gitops_sync" || chg.Revision != "deadbeef1234567890abcdef1234567890abcdef" || chg.Labels["target_revision"] != "release" || chg.Labels["repo_url"] != "https://github.com/acme/payments" {
		t.Fatalf("unexpected ArgoCD gitops_sync change: ok=%v chg=%+v", ok, chg)
	}

	fluxObj := map[string]any{
		"kind":     "Kustomization",
		"metadata": map[string]any{"name": "apps"},
		"status":   map[string]any{"lastAppliedRevision": "develop@sha1:11223344556677889900aabbccddeeff00112233"},
	}
	fchg, ok := gitops.ExtractGitOpsSyncChange(fluxObj, core.EntityID("k8s://prod/deployment/pay"))
	if !ok || fchg.Revision != "11223344556677889900aabbccddeeff00112233" || fchg.Labels["target_revision"] != "develop" {
		t.Fatalf("unexpected Flux gitops_sync change: ok=%v chg=%+v", ok, fchg)
	}
}
