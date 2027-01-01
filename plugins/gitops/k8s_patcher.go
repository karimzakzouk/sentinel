package gitops

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func (c *DynamicPatchClient) GetObject(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, fmt.Errorf("parse apiVersion %q: %w", apiVersion, err)
	}
	gvr, namespaced, err := c.resolveGVR(gv, kind)
	if err != nil {
		return nil, err
	}
	var obj *unstructured.Unstructured
	if namespaced {
		obj, err = c.dyn.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	} else {
		obj, err = c.dyn.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, err
	}
	return obj.DeepCopy().Object, nil
}

func (c *DynamicPatchClient) ObjectExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return false, fmt.Errorf("parse apiVersion %q: %w", apiVersion, err)
	}
	gvr, namespaced, err := c.resolveGVR(gv, kind)
	if err != nil {
		return false, err
	}
	if namespaced {
		_, err = c.dyn.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	} else {
		_, err = c.dyn.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// FindOwnerByStatusResource generically lists objects of (apiVersion, kind) in ownerNamespace
// and returns the first object whose dot-separated statusPath slice contains an entry matching
// targetKind, targetNamespace, and targetName (case-insensitive on kind).
func (c *DynamicPatchClient) FindOwnerByStatusResource(ctx context.Context, apiVersion, kind, ownerNamespace, statusPath, targetKind, targetNamespace, targetName string) (string, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return "", fmt.Errorf("parse apiVersion %q: %w", apiVersion, err)
	}
	gvr, namespaced, err := c.resolveGVR(gv, kind)
	if err != nil {
		return "", err
	}
	var list *unstructured.UnstructuredList
	if namespaced {
		list, err = c.dyn.Resource(gvr).Namespace(ownerNamespace).List(ctx, metav1.ListOptions{})
	} else {
		list, err = c.dyn.Resource(gvr).List(ctx, metav1.ListOptions{})
	}
	if err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return "", nil
		}
		return "", err
	}
	fields := strings.Split(statusPath, ".")
	for _, item := range list.Items {
		slice, found, err := unstructured.NestedSlice(item.Object, fields...)
		if err != nil || !found {
			continue
		}
		for _, entry := range slice {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			rk, _ := m["kind"].(string)
			rn, _ := m["name"].(string)
			rns, _ := m["namespace"].(string)
			if strings.EqualFold(rk, targetKind) && rn == targetName && (rns == "" || rns == targetNamespace) {
				return item.GetName(), nil
			}
		}
	}
	return "", nil
}
