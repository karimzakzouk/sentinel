package gitops

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
)

var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// DiscoverAdapters inspects the cluster's installed CRDs (via API discovery and CRD OpenAPI schemas)
// to synthesize IntegrationAdapters for Argo CD, Flux, and any third-party GitOps/delivery controller
// that exposes spec.suspend / spec.paused / spec.syncPolicy alongside status resource/revision fields.
// User-defined IntegrationAdapter CRs (if present) are returned separately so they override discovered ones.
func DiscoverAdapters(ctx context.Context, disc discovery.DiscoveryInterface, dyn dynamic.Interface) (discovered []plugin.IntegrationAdapter, userOverrides []plugin.IntegrationAdapter) {
	seen := map[string]bool{}
	add := func(a plugin.IntegrationAdapter) {
		if a.Metadata.Name == "" || seen[a.Metadata.Name] {
			return
		}
		seen[a.Metadata.Name] = true
		discovered = append(discovered, a)
	}

	// 1. Inspect CustomResourceDefinitions via dynamic client for schema-based generic GitOps discovery.
	if dyn != nil {
		list, err := dyn.Resource(crdGVR).List(ctx, metav1.ListOptions{})
		if err == nil {
			for i := range list.Items {
				if a, ok := adapterFromCRD(&list.Items[i]); ok {
					add(a)
				}
			}
		}
		// Load user-defined IntegrationAdapter CRs (override layer) if CRD exists.
		iaGVR := schema.GroupVersionResource{Group: "sentinel.io", Version: "v1alpha1", Resource: "integrationadapters"}
		if iaList, err := dyn.Resource(iaGVR).List(ctx, metav1.ListOptions{}); err == nil {
			for i := range iaList.Items {
				if a, ok := adapterFromUnstructuredCR(&iaList.Items[i]); ok {
					userOverrides = append(userOverrides, a)
				}
			}
		}
	}

	// 2. Fallback to API discovery group/version listing when CRD list RBAC is unavailable.
	if disc != nil {
		_, resLists, _ := disc.ServerGroupsAndResources()
		for _, rl := range resLists {
			if rl == nil {
				continue
			}
			gv := rl.GroupVersion
			for _, r := range rl.APIResources {
				if strings.Contains(r.Name, "/") {
					continue
				}
				switch {
				case strings.HasPrefix(gv, "argoproj.io/") && r.Kind == "Application":
					add(argocdDiscoveredAdapter(gv))
				case strings.HasPrefix(gv, "kustomize.toolkit.fluxcd.io/") && r.Kind == "Kustomization":
					add(fluxDiscoveredAdapter("discovered-flux-kustomization", gv, "Kustomization", "kustomize.toolkit.fluxcd.io/name", "kustomize.toolkit.fluxcd.io/namespace"))
				case strings.HasPrefix(gv, "helm.toolkit.fluxcd.io/") && r.Kind == "HelmRelease":
					add(fluxDiscoveredAdapter("discovered-flux-helmrelease", gv, "HelmRelease", "helm.toolkit.fluxcd.io/name", "helm.toolkit.fluxcd.io/namespace"))
				}
			}
		}
	}

	return discovered, userOverrides
}

// MergeAdapters combines user overrides, dynamically discovered adapters, and built-in fallbacks.
// Precedence: userOverrides > discovered > builtins (deduplicated by Metadata.Name, then sorted by Priority).
func MergeAdapters(userOverrides, discovered, builtins []plugin.IntegrationAdapter) []plugin.IntegrationAdapter {
	byName := map[string]plugin.IntegrationAdapter{}
	for _, a := range builtins {
		byName[a.Metadata.Name] = a
	}
	for _, a := range discovered {
		byName[a.Metadata.Name] = a
	}
	for _, a := range userOverrides {
		if a.Spec.Priority < 1000 {
			a.Spec.Priority = 1000
		}
		byName[a.Metadata.Name] = a
	}
	out := make([]plugin.IntegrationAdapter, 0, len(byName))
	for _, a := range byName {
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Spec.Priority != out[j].Spec.Priority {
			return out[i].Spec.Priority > out[j].Spec.Priority
		}
		return out[i].Metadata.Name < out[j].Metadata.Name
	})
	return out
}

func adapterFromCRD(crd *unstructured.Unstructured) (plugin.IntegrationAdapter, bool) {
	group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
	kind, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "kind")
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if group == "" || kind == "" || len(versions) == 0 {
		return plugin.IntegrationAdapter{}, false
	}

	// Pick storage version (or first served version).
	var chosen map[string]any
	for _, v := range versions {
		vm, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if chosen == nil {
			chosen = vm
		}
		if storage, _, _ := unstructured.NestedBool(vm, "storage"); storage {
			chosen = vm
			break
		}
	}
	if chosen == nil {
		return plugin.IntegrationAdapter{}, false
	}
	verName, _, _ := unstructured.NestedString(chosen, "name")
	apiVersion := group + "/" + verName

	specProps, _, _ := unstructured.NestedMap(chosen, "schema", "openAPIV3Schema", "properties", "spec", "properties")
	statusProps, _, _ := unstructured.NestedMap(chosen, "schema", "openAPIV3Schema", "properties", "status", "properties")
	if len(specProps) == 0 || len(statusProps) == 0 {
		return plugin.IntegrationAdapter{}, false
	}

	// Detect status resource/inventory tracking convention.
	statusPath := ""
	switch {
	case statusProps["resources"] != nil:
		statusPath = "status.resources"
	case statusProps["inventory"] != nil:
		statusPath = "status.inventory.entries"
	case statusProps["appliedResources"] != nil:
		statusPath = "status.appliedResources"
	case statusProps["deployedResources"] != nil:
		statusPath = "status.deployedResources"
	default:
		// Also accept controllers that expose a sync/revision status alongside spec.suspend/paused.
		if statusProps["lastAppliedRevision"] == nil && statusProps["sync"] == nil {
			return plugin.IntegrationAdapter{}, false
		}
	}

	// Detect pause/resume mechanism from spec schema.
	var pausePatch, resumePatch map[string]any
	switch {
	case specProps["syncPolicy"] != nil:
		pausePatch = map[string]any{"spec": map[string]any{"syncPolicy": map[string]any{"automated": nil}}}
		resumePatch = map[string]any{"spec": map[string]any{"syncPolicy": map[string]any{"automated": map[string]any{"selfHeal": true}}}}
	case specProps["suspend"] != nil:
		pausePatch = map[string]any{"spec": map[string]any{"suspend": true}}
		resumePatch = map[string]any{"spec": map[string]any{"suspend": false}}
	case specProps["paused"] != nil:
		pausePatch = map[string]any{"spec": map[string]any{"paused": true}}
		resumePatch = map[string]any{"spec": map[string]any{"paused": false}}
	default:
		return plugin.IntegrationAdapter{}, false
	}

	name := fmt.Sprintf("discovered-%s-%s", strings.ReplaceAll(group, ".", "-"), strings.ToLower(kind))
	return plugin.IntegrationAdapter{
		APIVersion: "sentinel.io/v1alpha1",
		Kind:       "IntegrationAdapter",
		Metadata:   plugin.AdapterMetadata{Name: name},
		Spec: plugin.AdapterSpec{
			Priority: 150,
			Match: plugin.AdapterMatch{
				AnyAnnotations: []plugin.KeyValueMatch{{Key: group + "/name"}, {Key: group + "/tracking-id"}},
				AnyLabels:      []plugin.KeyValueMatch{{Key: group + "/name"}, {Key: group + "/instance"}},
			},
			OwnerRef: plugin.OwnerRefSpec{
				APIVersion:          apiVersion,
				Kind:                kind,
				NameFromLabel:       group + "/name",
				NamespaceFromLab:    group + "/namespace",
				StatusResourcesPath: statusPath,
			},
			Pause:  &plugin.PatchAction{PatchType: "merge", Patch: pausePatch},
			Resume: &plugin.PatchAction{PatchType: "merge", Patch: resumePatch},
		},
	}, true
}

func argocdDiscoveredAdapter(apiVersion string) plugin.IntegrationAdapter {
	return plugin.IntegrationAdapter{
		APIVersion: "sentinel.io/v1alpha1",
		Kind:       "IntegrationAdapter",
		Metadata:   plugin.AdapterMetadata{Name: "argocd-application"},
		Spec: plugin.AdapterSpec{
			Priority: 200,
			Match: plugin.AdapterMatch{
				AnyAnnotations: []plugin.KeyValueMatch{{Key: "argocd.argoproj.io/tracking-id"}},
				AnyLabels:      []plugin.KeyValueMatch{{Key: "argocd.argoproj.io/instance"}, {Key: "app.kubernetes.io/instance"}},
			},
			OwnerRef: plugin.OwnerRefSpec{
				APIVersion:          apiVersion,
				Kind:                "Application",
				NameFromLabel:       "argocd.argoproj.io/instance",
				NamespaceDefault:    "argocd",
				StatusResourcesPath: "status.resources",
			},
			Pause:  &plugin.PatchAction{PatchType: "merge", Patch: map[string]any{"spec": map[string]any{"syncPolicy": map[string]any{"automated": nil}}}},
			Resume: &plugin.PatchAction{PatchType: "merge", Patch: map[string]any{"spec": map[string]any{"syncPolicy": map[string]any{"automated": map[string]any{"selfHeal": true}}}}},
		},
	}
}

func fluxDiscoveredAdapter(name, apiVersion, kind, nameLabel, nsLabel string) plugin.IntegrationAdapter {
	return plugin.IntegrationAdapter{
		APIVersion: "sentinel.io/v1alpha1",
		Kind:       "IntegrationAdapter",
		Metadata:   plugin.AdapterMetadata{Name: name},
		Spec: plugin.AdapterSpec{
			Priority: 200,
			Match:    plugin.AdapterMatch{AnyLabels: []plugin.KeyValueMatch{{Key: nameLabel}}},
			OwnerRef: plugin.OwnerRefSpec{
				APIVersion:          apiVersion,
				Kind:                kind,
				NameFromLabel:       nameLabel,
				NamespaceFromLab:    nsLabel,
				NamespaceDefault:    "flux-system",
				StatusResourcesPath: "status.inventory.entries",
			},
			Pause:  &plugin.PatchAction{PatchType: "merge", Patch: map[string]any{"spec": map[string]any{"suspend": true}}},
			Resume: &plugin.PatchAction{PatchType: "merge", Patch: map[string]any{"spec": map[string]any{"suspend": false}}},
		},
	}
}

func adapterFromUnstructuredCR(u *unstructured.Unstructured) (plugin.IntegrationAdapter, bool) {
	if u == nil {
		return plugin.IntegrationAdapter{}, false
	}
	raw, err := u.MarshalJSON()
	if err != nil {
		return plugin.IntegrationAdapter{}, false
	}
	parsed, err := plugin.ParseAdapterYAML(raw)
	if err != nil || len(parsed) == 0 {
		return plugin.IntegrationAdapter{}, false
	}
	return parsed[0], true
}

// ExtractGitOpsSyncChange inspects a GitOps owner object (Argo CD Application, Flux Kustomization,
// or generic controller CR) and extracts a core.Change of kind "gitops_sync" carrying revision,
// repo_url, target_revision, and path labels for downstream repo/commit/branch resolution.
func ExtractGitOpsSyncChange(ownerObj map[string]any, entityID core.EntityID) (core.Change, bool) {
	if len(ownerObj) == 0 {
		return core.Change{}, false
	}
	rev := ""
	labels := map[string]string{}

	// Argo CD Application conventions
	if r, ok, _ := unstructured.NestedString(ownerObj, "status", "sync", "revision"); ok && r != "" {
		rev = r
	}
	if repo, ok, _ := unstructured.NestedString(ownerObj, "spec", "source", "repoURL"); ok && repo != "" {
		labels["repo_url"] = repo
	}
	if tr, ok, _ := unstructured.NestedString(ownerObj, "spec", "source", "targetRevision"); ok && tr != "" {
		labels["target_revision"] = tr
	}
	if p, ok, _ := unstructured.NestedString(ownerObj, "spec", "source", "path"); ok && p != "" {
		labels["path"] = p
	}

	// Flux / generic GitOps conventions
	if rev == "" {
		if r, ok, _ := unstructured.NestedString(ownerObj, "status", "lastAppliedRevision"); ok && r != "" {
			// Flux revisions look like "main@sha1:abcdef..." -> extract sha if present.
			if idx := strings.LastIndex(r, ":"); idx >= 0 {
				if branch := strings.SplitN(r[:idx], "@", 2)[0]; branch != "" && labels["target_revision"] == "" {
					labels["target_revision"] = branch
				}
				rev = r[idx+1:]
			} else {
				rev = r
			}
		}
	}
	if rev == "" {
		if r, ok, _ := unstructured.NestedString(ownerObj, "status", "revision"); ok && r != "" {
			rev = r
		}
	}

	if rev == "" && len(labels) == 0 {
		return core.Change{}, false
	}
	kind, _, _ := unstructured.NestedString(ownerObj, "kind")
	name, _, _ := unstructured.NestedString(ownerObj, "metadata", "name")
	return core.Change{
		ID:         uuid.NewString(),
		EntityID:   entityID,
		Kind:       "gitops_sync",
		Actor:      strings.ToLower(kind) + "/" + name,
		Summary:    fmt.Sprintf("GitOps sync (%s/%s) revision %s", kind, name, rev),
		Revision:   rev,
		Labels:     labels,
		OccurredAt: time.Now().UTC(),
	}, true
}
