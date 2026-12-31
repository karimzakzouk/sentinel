package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"go.yaml.in/yaml/v3"
)

// IntegrationAdapter is a declarative YAML specification for a delivery/GitOps controller
// (e.g. Argo CD, Flux, Helm, or any custom internal controller) — avoiding hardcoded if/elif chains.
type IntegrationAdapter struct {
	APIVersion string          `yaml:"apiVersion" json:"apiVersion"`
	Kind       string          `yaml:"kind" json:"kind"`
	Metadata   AdapterMetadata `yaml:"metadata" json:"metadata"`
	Spec       AdapterSpec     `yaml:"spec" json:"spec"`
}

type AdapterMetadata struct {
	Name string `yaml:"name" json:"name"`
}

type AdapterSpec struct {
	Priority     int           `yaml:"priority" json:"priority"`
	Match        AdapterMatch  `yaml:"match" json:"match"`
	OwnerRef     OwnerRefSpec  `yaml:"ownerRef" json:"ownerRef"`
	Pause        *PatchAction  `yaml:"pause,omitempty" json:"pause,omitempty"`
	Resume       *PatchAction  `yaml:"resume,omitempty" json:"resume,omitempty"`
	RevisionPath string        `yaml:"revisionPath,omitempty" json:"revisionPath,omitempty"`
}

type AdapterMatch struct {
	AnyAnnotations []KeyValueMatch `yaml:"anyAnnotations,omitempty" json:"anyAnnotations,omitempty"`
	AnyLabels      []KeyValueMatch `yaml:"anyLabels,omitempty" json:"anyLabels,omitempty"`
}

type KeyValueMatch struct {
	Key   string `yaml:"key" json:"key"`
	Value string `yaml:"value,omitempty" json:"value,omitempty"` // empty matches any value for key
}

type OwnerRefSpec struct {
	APIVersion          string   `yaml:"apiVersion" json:"apiVersion"`
	Kind                string   `yaml:"kind" json:"kind"`
	NameFromLabel       string   `yaml:"nameFromLabel,omitempty" json:"nameFromLabel,omitempty"`
	NameFromLabels      []string `yaml:"nameFromLabels,omitempty" json:"nameFromLabels,omitempty"`
	NameFromAnnot       string   `yaml:"nameFromAnnotation,omitempty" json:"nameFromAnnotation,omitempty"`
	NameSplitBefore     string   `yaml:"nameSplitBefore,omitempty" json:"nameSplitBefore,omitempty"`
	NamespaceFromLab    string   `yaml:"namespaceFromLabel,omitempty" json:"namespaceFromLabel,omitempty"`
	NamespaceDefault    string   `yaml:"namespaceDefault,omitempty" json:"namespaceDefault,omitempty"`
	StatusResourcesPath string   `yaml:"statusResourcesPath,omitempty" json:"statusResourcesPath,omitempty"`
}

type PatchAction struct {
	PatchType string         `yaml:"patchType" json:"patchType"` // "merge", "json", "strategic"
	Patch     map[string]any `yaml:"patch" json:"patch"`
}

// ParseAdapterYAML parses one or more YAML documents defining IntegrationAdapters.
func ParseAdapterYAML(data []byte) ([]IntegrationAdapter, error) {
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	var adapters []IntegrationAdapter
	for {
		var a IntegrationAdapter
		err := dec.Decode(&a)
		if err != nil {
			if err.Error() == "EOF" {
				break
			}
			return nil, fmt.Errorf("parse integration adapter YAML: %w", err)
		}
		if a.Metadata.Name == "" {
			continue
		}
		adapters = append(adapters, a)
	}
	sort.SliceStable(adapters, func(i, j int) bool {
		return adapters[i].Spec.Priority > adapters[j].Spec.Priority
	})
	return adapters, nil
}

// LoadAdaptersFromDir loads all *.yaml / *.yml IntegrationAdapter files in dir.
func LoadAdaptersFromDir(dir string) ([]IntegrationAdapter, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var all []IntegrationAdapter
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		parsed, err := ParseAdapterYAML(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		all = append(all, parsed...)
	}
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].Spec.Priority > all[j].Spec.Priority
	})
	return all, nil
}

// MatchesEntity returns true if any label or annotation selector matches the entity.
func (a IntegrationAdapter) MatchesEntity(e core.Entity) bool {
	for _, m := range a.Spec.Match.AnyAnnotations {
		if v, ok := e.Annotations[m.Key]; ok && (m.Value == "" || v == m.Value) {
			return true
		}
	}
	for _, m := range a.Spec.Match.AnyLabels {
		if v, ok := e.Labels[m.Key]; ok && (m.Value == "" || v == m.Value) {
			return true
		}
	}
	return false
}

// MatchFirst returns the highest-priority adapter matching entity, if any.
func MatchFirst(adapters []IntegrationAdapter, e core.Entity) (IntegrationAdapter, bool) {
	for _, a := range adapters {
		if a.MatchesEntity(e) {
			return a, true
		}
	}
	return IntegrationAdapter{}, false
}
