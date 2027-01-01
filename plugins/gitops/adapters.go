package gitops

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"reflect"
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

// ObjectGetter is an optional extension of PatchClient that reads the live owner object before
// pausing so Resume can restore the exact pre-pause field values instead of a static template.
type ObjectGetter interface {
	GetObject(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error)
}

// PauseToken captures the matched adapter, target controller object, and exact pre-pause snapshot
// so Resume restores the original state verbatim without enabling settings the user did not have.
type PauseToken struct {
	AdapterName      string         `json:"adapter_name"`
	APIVersion       string         `json:"api_version"`
	Kind             string         `json:"kind"`
	Namespace        string         `json:"namespace"`
	Name             string         `json:"name"`
	RestorePatch     map[string]any `json:"restore_patch,omitempty"`
	RestorePatchType string         `json:"restore_patch_type,omitempty"`
	AlreadyPaused    bool           `json:"already_paused,omitempty"`
	UID              string         `json:"uid,omitempty"`
	PauseShape       map[string]any `json:"pause_shape,omitempty"`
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

	getter, hasGetter := e.patcher.(ObjectGetter)

	applyPause := func(adapter plugin.IntegrationAdapter, ns, name string) (*PauseToken, error) {
		if e.patcher == nil {
			return nil, fmt.Errorf("gitops engine has no patch client configured for adapter %s", adapter.Metadata.Name)
		}
		tok := &PauseToken{
			AdapterName:      adapter.Metadata.Name,
			APIVersion:       adapter.Spec.OwnerRef.APIVersion,
			Kind:             adapter.Spec.OwnerRef.Kind,
			Namespace:        ns,
			Name:             name,
			RestorePatchType: adapter.Spec.Pause.PatchType,
		}
		if hasGetter {
			err := retryPatch(ctx, func() (bool, error) {
				liveObj, err := getter.GetObject(ctx, adapter.Spec.OwnerRef.APIVersion, adapter.Spec.OwnerRef.Kind, ns, name)
				if err != nil {
					return false, fmt.Errorf("read %s (%s/%s) before pause: %w", adapter.Metadata.Name, ns, name, err)
				}
				if err := checkObjectUID(liveObj, tok.UID, name); err != nil {
					return false, err
				}
				tok.UID, _ = objectMetadata(liveObj)
				restore, alreadyPaused := buildRestorePatch(liveObj, adapter.Spec.Pause.Patch)
				if alreadyPaused {
					tok.AlreadyPaused = true
					tok.RestorePatch = nil
					tok.PauseShape = nil
					return false, nil
				}
				tok.AlreadyPaused = false
				tok.RestorePatch = restore
				var patchBytes []byte
				if strings.EqualFold(adapter.Spec.Pause.PatchType, "json") {
					patchBytes, err = json.Marshal(adapter.Spec.Pause.Patch)
				} else {
					patchBytes, err = conditionalMergePatch(liveObj, adapter.Spec.Pause.Patch)
				}
				if err != nil {
					return false, err
				}
				if !strings.EqualFold(adapter.Spec.Pause.PatchType, "json") {
					tok.PauseShape, _ = deepCopyAny(adapter.Spec.Pause.Patch).(map[string]any)
				}
				if err := e.patcher.PatchObject(ctx, adapter.Spec.OwnerRef.APIVersion, adapter.Spec.OwnerRef.Kind, ns, name, adapter.Spec.Pause.PatchType, patchBytes); err != nil {
					return true, fmt.Errorf("pause %s (%s/%s): %w", adapter.Metadata.Name, ns, name, err)
				}
				return false, nil
			})
			if err != nil {
				return nil, err
			}
			return tok, nil
		}
		patchBytes, err := json.Marshal(adapter.Spec.Pause.Patch)
		if err != nil {
			return nil, err
		}
		err = retryPatch(ctx, func() (bool, error) {
			return true, e.patcher.PatchObject(ctx, adapter.Spec.OwnerRef.APIVersion, adapter.Spec.OwnerRef.Kind, ns, name, adapter.Spec.Pause.PatchType, patchBytes)
		})
		if err != nil {
			return nil, fmt.Errorf("pause %s (%s/%s): %w", adapter.Metadata.Name, ns, name, err)
		}
		return tok, nil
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

// Resume reverses a prior PauseIfManaged by restoring the exact pre-pause snapshot recorded in
// PauseToken (falling back to the adapter's static resume patch only when no snapshot was captured).
func (e *Engine) Resume(ctx context.Context, tok *PauseToken) error {
	if tok == nil || e.patcher == nil || tok.AlreadyPaused {
		return nil
	}
	restore := tok.RestorePatch
	pt := tok.RestorePatchType
	recorded := len(restore) > 0
	if recorded {
		if pt == "" {
			pt = "merge"
		}
	} else {
		found := false
		for _, a := range e.adapters {
			if a.Metadata.Name == tok.AdapterName && a.Spec.Resume != nil {
				restore = a.Spec.Resume.Patch
				pt = a.Spec.Resume.PatchType
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}

	getter, hasGetter := e.patcher.(ObjectGetter)
	uid := tok.UID
	return retryPatch(ctx, func() (bool, error) {
		patchType := pt
		var patchBytes []byte
		var err error
		if hasGetter {
			liveObj, getErr := getter.GetObject(ctx, tok.APIVersion, tok.Kind, tok.Namespace, tok.Name)
			if getErr != nil {
				return false, fmt.Errorf("read %s (%s/%s) before resume: %w", tok.AdapterName, tok.Namespace, tok.Name, getErr)
			}
			if err := checkObjectUID(liveObj, uid, tok.Name); err != nil {
				return false, err
			}
			uid, _ = objectMetadata(liveObj)
			switch {
			case recorded && len(tok.PauseShape) > 0:
				patchBytes, err = exactRestorePatch(liveObj, restore, tok.PauseShape)
				patchType = "json"
				if err == nil && len(patchBytes) == 0 {
					return false, nil
				}
			case strings.EqualFold(pt, "json"):
				patchBytes, err = json.Marshal(restore)
			default:
				patchBytes, err = conditionalMergePatch(liveObj, restore)
			}
		} else {
			patchBytes, err = json.Marshal(restore)
		}
		if err != nil {
			return false, err
		}
		return true, e.patcher.PatchObject(ctx, tok.APIVersion, tok.Kind, tok.Namespace, tok.Name, patchType, patchBytes)
	})
}

// buildRestorePatch snapshots the exact values in currentObj for every leaf mutated by pausePatch.
// If every leaf in currentObj already equals the paused value (including missing == nil),
// alreadyPaused is true so Sentinel avoids mutating the object on pause and resume.
func buildRestorePatch(currentObj, pausePatch map[string]any) (map[string]any, bool) {
	if len(pausePatch) == 0 {
		return nil, true
	}
	restore := make(map[string]any, len(pausePatch))
	allPaused := true
	for k, pauseVal := range pausePatch {
		curVal, exists := currentObj[k]
		if pauseSub, ok := pauseVal.(map[string]any); ok {
			curSub, _ := curVal.(map[string]any)
			subRestore, subPaused := buildRestorePatch(curSub, pauseSub)
			if !subPaused {
				allPaused = false
				restore[k] = subRestore
			}
			continue
		}
		if pauseVal == nil {
			if !exists || curVal == nil {
				continue
			}
			allPaused = false
			restore[k] = deepCopyAny(curVal)
			continue
		}
		if exists && reflect.DeepEqual(curVal, pauseVal) {
			continue
		}
		allPaused = false
		if !exists {
			if b, isBool := pauseVal.(bool); isBool {
				restore[k] = !b
			} else {
				restore[k] = nil
			}
		} else {
			restore[k] = deepCopyAny(curVal)
		}
	}
	if allPaused {
		return nil, true
	}
	return restore, false
}

func deepCopyAny(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return v
	}
	return out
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
