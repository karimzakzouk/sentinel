package gitops

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

//go:embed adapters/*.yaml
var builtinAdaptersFS embed.FS

// PatchClient applies generic JSON patches to delivery controller CRDs (e.g. K8s dynamic client).
type PatchClient interface {
	PatchObject(ctx context.Context, apiVersion, kind, namespace, name, patchType string, patchJSON []byte) error
}

// OwnerLookupClient is an optional extension of PatchClient that lets the generic adapter engine
// verify an owner CRD exists (preventing shared-label collisions like app.kubernetes.io/instance
// between Argo CD and Helm) and fall back to scanning an adapter's declared statusResourcesPath.
type OwnerLookupClient interface {
	ObjectExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
	FindOwnerByStatusResource(ctx context.Context, apiVersion, kind, ownerNamespace, statusPath, targetKind, targetNamespace, targetName string) (string, error)
}

// PauseToken captures the matched adapter and target controller object so Resume can undo Pause.
type PauseToken struct {
	AdapterName string `json:"adapter_name"`
	APIVersion  string `json:"api_version"`
	Kind        string `json:"kind"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
}

// Engine loads declarative YAML IntegrationAdapters (built-in + user overrides) and executes
// generic pause/resume patches without hardcoding any GitOps tool in Go.
type Engine struct {
	adapters []plugin.IntegrationAdapter
	patcher  PatchClient
}

// LoadBuiltinAdapters parses the embedded Argo CD, Flux, and Helm YAML adapters.
func LoadBuiltinAdapters() ([]plugin.IntegrationAdapter, error) {
	entries, err := builtinAdaptersFS.ReadDir("adapters")
	if err != nil {
		return nil, err
	}
	var all []plugin.IntegrationAdapter
	for _, e := range entries {
		b, err := builtinAdaptersFS.ReadFile("adapters/" + e.Name())
		if err != nil {
			return nil, err
		}
		parsed, err := plugin.ParseAdapterYAML(b)
		if err != nil {
			return nil, fmt.Errorf("builtin adapter %s: %w", e.Name(), err)
		}
		all = append(all, parsed...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Spec.Priority > all[j].Spec.Priority })
	return all, nil
}

func NewEngine(adapters []plugin.IntegrationAdapter, patcher PatchClient) *Engine {
	cp := append([]plugin.IntegrationAdapter(nil), adapters...)
	sort.SliceStable(cp, func(i, j int) bool { return cp[i].Spec.Priority > cp[j].Spec.Priority })
	return &Engine{adapters: cp, patcher: patcher}
}

func (e *Engine) Match(entity core.Entity) (plugin.IntegrationAdapter, bool) {
	return plugin.MatchFirst(e.adapters, entity)
}

// PauseIfManaged matches entity against declarative adapters (in priority order) and applies the
// first adapter whose owning controller object can be resolved and verified.
// Pass 1 checks direct label/annotation selectors; Pass 2 runs generic statusResourcesPath fallback
// only if no direct selector matched an existing owner.
func (e *Engine) PauseIfManaged(ctx context.Context, entity core.Entity) (*PauseToken, error) {
	lookup, hasLookup := e.patcher.(OwnerLookupClient)

	applyPause := func(adapter plugin.IntegrationAdapter, ns, name string) (*PauseToken, error) {
		if e.patcher == nil {
			return nil, fmt.Errorf("gitops engine has no patch client configured for adapter %s", adapter.Metadata.Name)
		}
		patchBytes, err := json.Marshal(adapter.Spec.Pause.Patch)
		if err != nil {
			return nil, err
		}
		if err := e.patcher.PatchObject(ctx, adapter.Spec.OwnerRef.APIVersion, adapter.Spec.OwnerRef.Kind, ns, name, adapter.Spec.Pause.PatchType, patchBytes); err != nil {
			return nil, fmt.Errorf("pause %s (%s/%s): %w", adapter.Metadata.Name, ns, name, err)
		}
		return &PauseToken{
			AdapterName: adapter.Metadata.Name,
			APIVersion:  adapter.Spec.OwnerRef.APIVersion,
			Kind:        adapter.Spec.OwnerRef.Kind,
			Namespace:   ns,
			Name:        name,
		}, nil
	}

	// Pass 1: direct label/annotation selectors (verified via ObjectExists when supported).
	for _, adapter := range e.adapters {
		if adapter.Spec.Pause == nil || !adapter.MatchesEntity(entity) {
			continue
		}
		if e.patcher == nil {
			return nil, fmt.Errorf("gitops engine has no patch client configured for adapter %s", adapter.Metadata.Name)
		}
		candName, candNS := resolveOwnerTarget(adapter.Spec.OwnerRef, entity)
		if candName == "" {
			continue
		}
		if hasLookup {
			exists, err := lookup.ObjectExists(ctx, adapter.Spec.OwnerRef.APIVersion, adapter.Spec.OwnerRef.Kind, candNS, candName)
			if err != nil || !exists {
				continue
			}
		}
		return applyPause(adapter, candNS, candName)
	}

	// Pass 2: generic statusResourcesPath fallback when no direct selector resolved an existing owner.
	if hasLookup {
		for _, adapter := range e.adapters {
			if adapter.Spec.Pause == nil || adapter.Spec.OwnerRef.StatusResourcesPath == "" {
				continue
			}
			candNS := resolveOwnerNamespace(adapter.Spec.OwnerRef, entity)
			found, err := lookup.FindOwnerByStatusResource(
				ctx,
				adapter.Spec.OwnerRef.APIVersion,
				adapter.Spec.OwnerRef.Kind,
				candNS,
				adapter.Spec.OwnerRef.StatusResourcesPath,
				entity.Kind,
				entity.Scope,
				entity.Name,
			)
			if err == nil && found != "" {
				return applyPause(adapter, candNS, found)
			}
		}
	}
	return nil, nil
}

// Resume reverses a prior PauseIfManaged using the matched adapter's resume patch.
func (e *Engine) Resume(ctx context.Context, tok *PauseToken) error {
	if tok == nil || e.patcher == nil {
		return nil
	}
	for _, a := range e.adapters {
		if a.Metadata.Name == tok.AdapterName && a.Spec.Resume != nil {
			patchBytes, err := json.Marshal(a.Spec.Resume.Patch)
			if err != nil {
				return err
			}
			return e.patcher.PatchObject(ctx, tok.APIVersion, tok.Kind, tok.Namespace, tok.Name, a.Spec.Resume.PatchType, patchBytes)
		}
	}
	return nil
}

func resolveOwnerTarget(ref plugin.OwnerRefSpec, entity core.Entity) (name, namespace string) {
	if ref.NameFromLabel != "" {
		name = entity.Labels[ref.NameFromLabel]
	}
	if name == "" {
		for _, lbl := range ref.NameFromLabels {
			if v := entity.Labels[lbl]; v != "" {
				name = v
				break
			}
		}
	}
	if name == "" && ref.NameFromAnnot != "" {
		name = entity.Annotations[ref.NameFromAnnot]
	}
	if name != "" && ref.NameSplitBefore != "" {
		if idx := strings.Index(name, ref.NameSplitBefore); idx > 0 {
			name = name[:idx]
		}
	}
	namespace = resolveOwnerNamespace(ref, entity)
	return name, namespace
}

func resolveOwnerNamespace(ref plugin.OwnerRefSpec, entity core.Entity) string {
	var namespace string
	if ref.NamespaceFromLab != "" {
		namespace = entity.Labels[ref.NamespaceFromLab]
	}
	if namespace == "" {
		namespace = ref.NamespaceDefault
	}
	if namespace == "" {
		namespace = entity.Scope
	}
	return namespace
}
