package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
)

type mutableObject interface {
	metav1.Object
	runtime.Object
}

type mutationStage int

const (
	stageRead mutationStage = iota
	stagePrepare
	stageWrite
)

// mutateLatest reads a fresh object on every attempt and recomputes the change,
// preserving concurrent changes to status, metadata and unrelated spec fields.
func mutateLatest[T mutableObject](
	ctx context.Context,
	name string,
	get func(context.Context, string, metav1.GetOptions) (T, error),
	write func(context.Context, T, T) error,
	mutate func(T) error,
) (stage mutationStage, err error) {
	var uid types.UID
	first := true
	retryable := false
	err = retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return retryable && apierrors.IsConflict(err)
	}, func() error {
		retryable = false
		if err := ctx.Err(); err != nil {
			stage = stageRead
			return err
		}
		stage = stageRead
		current, err := get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		obj := current.DeepCopyObject().(T)
		if first {
			uid = obj.GetUID()
			first = false
		} else if obj.GetUID() != uid {
			return fmt.Errorf("object %q was deleted and recreated during the action; refusing to modify the replacement", name)
		}
		stage = stagePrepare
		if err := mutate(obj); err != nil {
			return err
		}
		stage = stageWrite
		if err := write(ctx, current, obj); err != nil {
			retryable = true
			return err
		}
		return nil
	})
	return stage, err
}

func typedWriter[T any](update func(context.Context, T, metav1.UpdateOptions) (T, error)) func(context.Context, T, T) error {
	return func(ctx context.Context, _, obj T) error {
		_, err := update(ctx, obj, metav1.UpdateOptions{})
		return err
	}
}

func (p *Plugin) mutateDeployment(ctx context.Context, ns, name string, mutate func(*appsv1.Deployment) error) (mutationStage, error) {
	c := p.client.AppsV1().Deployments(ns)
	return mutateLatest(ctx, name, c.Get, typedWriter(c.Update), mutate)
}

func (p *Plugin) mutateStatefulSet(ctx context.Context, ns, name string, mutate func(*appsv1.StatefulSet) error) (mutationStage, error) {
	c := p.client.AppsV1().StatefulSets(ns)
	return mutateLatest(ctx, name, c.Get, typedWriter(c.Update), mutate)
}

func (p *Plugin) mutateDaemonSet(ctx context.Context, ns, name string, mutate func(*appsv1.DaemonSet) error) (mutationStage, error) {
	c := p.client.AppsV1().DaemonSets(ns)
	return mutateLatest(ctx, name, c.Get, typedWriter(c.Update), mutate)
}

// mutateRollout replaces one spec field completely. Unlike a merge patch, this
// removes fields that are absent from the restored pod template. Including the
// observed resourceVersion makes the API server reject a stale write.
func mutateRollout(ctx context.Context, dyn dynamic.Interface, ns, name, field string, prepare func(*unstructured.Unstructured) (any, error)) (mutationStage, error) {
	c := dyn.Resource(argoRolloutGVR).Namespace(ns)
	write := func(ctx context.Context, before, after *unstructured.Unstructured) error {
		value := after.Object["spec"].(map[string]any)[field]
		var ops []map[string]any
		if rv := before.GetResourceVersion(); rv != "" {
			ops = append(ops, map[string]any{"op": "add", "path": "/metadata/resourceVersion", "value": rv})
		}
		if _, ok := before.Object["spec"].(map[string]any); !ok {
			ops = append(ops, map[string]any{"op": "add", "path": "/spec", "value": map[string]any{field: value}})
		} else {
			ops = append(ops, map[string]any{"op": "add", "path": "/spec/" + field, "value": value})
		}
		b, err := json.Marshal(ops)
		if err != nil {
			return err
		}
		_, err = c.Patch(ctx, name, types.JSONPatchType, b, metav1.PatchOptions{})
		return err
	}
	get := func(ctx context.Context, name string, opts metav1.GetOptions) (*unstructured.Unstructured, error) {
		return c.Get(ctx, name, opts)
	}
	return mutateLatest(ctx, name, get, write, func(obj *unstructured.Unstructured) error {
		value, err := prepare(obj)
		if err != nil {
			return err
		}
		spec, ok := obj.Object["spec"].(map[string]any)
		if !ok {
			spec = map[string]any{}
			obj.Object["spec"] = spec
		}
		spec[field] = value
		return nil
	})
}

func restoreTemplate(token map[string]any) (corev1.PodTemplateSpec, error) {
	var tpl corev1.PodTemplateSpec
	raw, _ := token["previous_template_json"].(string)
	if raw == "" {
		return tpl, fmt.Errorf("missing previous_template_json in undo token")
	}
	err := json.Unmarshal([]byte(raw), &tpl)
	return tpl, err
}

func currentReplicas(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

func markRestart(tpl *corev1.PodTemplateSpec, now time.Time) {
	if tpl.Annotations == nil {
		tpl.Annotations = make(map[string]string)
	}
	tpl.Annotations["kubectl.kubernetes.io/restartedAt"] = now.Format(time.RFC3339)
}
