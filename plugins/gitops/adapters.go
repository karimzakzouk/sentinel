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

// PauseIfManaged matches entity against declarative adapters and applies the adapter's pause patch.
func (e *Engine) PauseIfManaged(ctx context.Context, entity core.Entity) (*PauseToken, error) {
	adapter, ok := e.Match(entity)
	if !ok || adapter.Spec.Pause == nil {
		return nil, nil
	}
	if e.patcher == nil {
		return nil, fmt.Errorf("gitops engine has no patch client configured for adapter %s", adapter.Metadata.Name)
	}
	name, ns := resolveOwnerTarget(adapter.Spec.OwnerRef, entity)
	if name == "" {
		return nil, nil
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
	if name == "" && ref.NameFromAnnot != "" {
		name = entity.Annotations[ref.NameFromAnnot]
		// Argo CD tracking-id format is "<app-name>:<group>/<kind>:<ns>/<name>"; K8s names never contain ":".
		if idx := strings.IndexByte(name, ':'); idx > 0 {
			name = name[:idx]
		}
	}
	if ref.NamespaceFromLab != "" {
		namespace = entity.Labels[ref.NamespaceFromLab]
	}
	if namespace == "" {
		namespace = ref.NamespaceDefault
	}
	if namespace == "" {
		namespace = entity.Scope
	}
	return name, namespace
}
