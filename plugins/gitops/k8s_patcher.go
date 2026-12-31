package gitops

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// DynamicPatchClient implements PatchClient against a live Kubernetes cluster using
// k8s.io/client-go/dynamic + discovery, supporting any GitOps CRD (Argo CD, Flux, custom)
// without compiling controller-specific Go types.
type DynamicPatchClient struct {
	dyn  dynamic.Interface
	disc discovery.DiscoveryInterface
}

func NewDynamicPatchClient(cfg *rest.Config) (*DynamicPatchClient, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &DynamicPatchClient{dyn: dyn, disc: disc}, nil
}

func NewDynamicPatchClientWithInterfaces(dyn dynamic.Interface, disc discovery.DiscoveryInterface) *DynamicPatchClient {
	return &DynamicPatchClient{dyn: dyn, disc: disc}
}

func (c *DynamicPatchClient) PatchObject(ctx context.Context, apiVersion, kind, namespace, name, patchType string, patchJSON []byte) error {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return fmt.Errorf("parse apiVersion %q: %w", apiVersion, err)
	}
	gvr, namespaced, err := c.resolveGVR(gv, kind)
	if err != nil {
		return err
	}

	pt := types.MergePatchType
	switch strings.ToLower(patchType) {
	case "json":
		pt = types.JSONPatchType
	case "strategic":
		pt = types.StrategicMergePatchType
	}

	if namespaced {
		_, err = c.dyn.Resource(gvr).Namespace(namespace).Patch(ctx, name, pt, patchJSON, metav1.PatchOptions{})
	} else {
		_, err = c.dyn.Resource(gvr).Patch(ctx, name, pt, patchJSON, metav1.PatchOptions{})
	}
	return err
}

func (c *DynamicPatchClient) resolveGVR(gv schema.GroupVersion, kind string) (schema.GroupVersionResource, bool, error) {
	if c.disc != nil {
		resList, err := c.disc.ServerResourcesForGroupVersion(gv.String())
		if err == nil && resList != nil {
			for _, r := range resList.APIResources {
				if strings.EqualFold(r.Kind, kind) && !strings.Contains(r.Name, "/") {
					return gv.WithResource(r.Name), r.Namespaced, nil
				}
			}
		}
	}
	// Fallback naive pluralization when discovery is unavailable (e.g. unit tests).
	lower := strings.ToLower(kind)
	if strings.HasSuffix(lower, "s") {
		return gv.WithResource(lower + "es"), true, nil
	}
	return gv.WithResource(lower + "s"), true, nil
}
