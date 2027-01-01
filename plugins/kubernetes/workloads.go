package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
)

const (
	ActionWorkloadRollback = "k8s.workload.rollback"
	ActionWorkloadScale    = "k8s.workload.scale"
	ActionWorkloadRestart  = "k8s.workload.restart"
)

var argoRolloutGVR = schema.GroupVersionResource{
	Group:    "argoproj.io",
	Version:  "v1alpha1",
	Resource: "rollouts",
}

// WithDynamicClient attaches a Kubernetes dynamic client so Sentinel can discover and manage
// custom workload CRDs such as Argo Rollouts (argoproj.io/v1alpha1 Rollout) when installed.
func (p *Plugin) WithDynamicClient(dyn dynamic.Interface) *Plugin {
	p.mu.Lock()
	p.dynClient = dyn
	p.mu.Unlock()
	return p
}

// DiscoveredWorkloadKinds returns the workload kinds discovered from the cluster API server.
func (p *Plugin) DiscoveredWorkloadKinds() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.discoveredKinds))
	for k := range p.discoveredKinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// discoverWorkloadKinds queries the Kubernetes API discovery endpoint to learn which workload
// controllers exist in this cluster (deployments, statefulsets, daemonsets, and CRDs like rollouts).
func (p *Plugin) discoverWorkloadKinds() {
	discovered := map[string]bool{
		"deployment":  true,
		"statefulset": true,
		"daemonset":   true,
	}
	if p.client != nil && p.client.Discovery() != nil {
		if resList, err := p.client.Discovery().ServerResourcesForGroupVersion("argoproj.io/v1alpha1"); err == nil && resList != nil {
			for _, r := range resList.APIResources {
				if strings.EqualFold(r.Kind, "Rollout") && !strings.Contains(r.Name, "/") {
					discovered["rollout"] = true
					break
				}
			}
		}
	}
	p.mu.Lock()
	p.discoveredKinds = discovered
	p.mu.Unlock()
}

func (p *Plugin) handleStatefulSet(ctx context.Context, sink plugin.EventSink, sts *appsv1.StatefulSet, isUpdate bool) {
	id := EntityID(sts.Namespace, "statefulset", sts.Name)
	var images []string
	for _, c := range sts.Spec.Template.Spec.Containers {
		images = append(images, c.Image)
	}
	imgKey := strings.Join(images, ",")
	rev := sts.Status.UpdateRevision
	if rev == "" {
		rev = sts.Status.CurrentRevision
	}
	replicas := int32(1)
	if sts.Spec.Replicas != nil {
		replicas = *sts.Spec.Replicas
	}

	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:          id,
		Kind:        "statefulset",
		Name:        sts.Name,
		Scope:       sts.Namespace,
		Provider:    "kubernetes",
		Labels:      sts.Labels,
		Annotations: mergeWorkloadAnnotations(sts.Annotations, sts.Spec.Template.Annotations),
		Attributes: map[string]any{
			"images":           images,
			"revision":         rev,
			"current_revision": sts.Status.CurrentRevision,
			"update_revision":  sts.Status.UpdateRevision,
			"replicas":         replicas,
			"ready_replicas":   sts.Status.ReadyReplicas,
			"uid":              string(sts.UID),
		},
		ObservedAt: time.Now().UTC(),
	})
	p.emitOwnerRelations(ctx, sink, sts.Namespace, id, sts.OwnerReferences)
	p.emitConfigRelations(ctx, sink, sts.Namespace, id, sts.Spec.Template.Spec)
	p.recordWorkloadDiff(ctx, sink, id, "statefulset", sts.Namespace, sts.Name, string(sts.UID), imgKey, rev, sts.Spec.Template, isUpdate)
}

func (p *Plugin) handleDaemonSet(ctx context.Context, sink plugin.EventSink, ds *appsv1.DaemonSet, isUpdate bool) {
	id := EntityID(ds.Namespace, "daemonset", ds.Name)
	var images []string
	for _, c := range ds.Spec.Template.Spec.Containers {
		images = append(images, c.Image)
	}
	imgKey := strings.Join(images, ",")
	rev := ds.Annotations["deprecated.daemonset.template.generation"]
	if rev == "" {
		rev = strconv.FormatInt(ds.Generation, 10)
	}

	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:          id,
		Kind:        "daemonset",
		Name:        ds.Name,
		Scope:       ds.Namespace,
		Provider:    "kubernetes",
		Labels:      ds.Labels,
		Annotations: mergeWorkloadAnnotations(ds.Annotations, ds.Spec.Template.Annotations),
		Attributes: map[string]any{
			"images":         images,
			"revision":       rev,
			"replicas":       ds.Status.DesiredNumberScheduled,
			"ready_replicas": ds.Status.NumberReady,
			"uid":            string(ds.UID),
		},
		ObservedAt: time.Now().UTC(),
	})
	p.emitOwnerRelations(ctx, sink, ds.Namespace, id, ds.OwnerReferences)
	p.emitConfigRelations(ctx, sink, ds.Namespace, id, ds.Spec.Template.Spec)
	p.recordWorkloadDiff(ctx, sink, id, "daemonset", ds.Namespace, ds.Name, string(ds.UID), imgKey, rev, ds.Spec.Template, isUpdate)
}

func (p *Plugin) handleControllerRevision(_ context.Context, cr *appsv1.ControllerRevision) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ref := range cr.OwnerReferences {
		ownerKey := strings.ToLower(ref.Kind) + ":" + cr.Namespace + "/" + ref.Name
		if prev, ok := p.crLatestRev[ownerKey]; !ok || cr.Revision > prev.rev {
			p.crLatestRev[ownerKey] = crEntry{rev: cr.Revision, name: cr.Name}
		}
		if ref.UID != "" {
			uidKey := string(ref.UID)
			if prev, ok := p.crLatestRev[uidKey]; !ok || cr.Revision > prev.rev {
				p.crLatestRev[uidKey] = crEntry{rev: cr.Revision, name: cr.Name}
			}
		}
	}
}

func (p *Plugin) recordWorkloadDiff(ctx context.Context, sink plugin.EventSink, id core.EntityID, kind, ns, name, uid, imgKey, rev string, tpl corev1.PodTemplateSpec, isUpdate bool) {
	resKey := deploymentResourcesKey(tpl.Spec.Containers)
	specKey := deploymentSpecKey(tpl)
	key := kind + ":" + ns + "/" + name

	p.mu.Lock()
	prevImg, had := p.depImages[key]
	prevRes := p.depResources[key]
	prevSpec := p.depSpecHash[key]
	p.depImages[key] = imgKey
	p.depResources[key] = resKey
	p.depSpecHash[key] = specKey
	if rev != "" {
		p.depRevs[key] = rev
		if uid != "" {
			p.workloadRevByUID[uid] = rev
		}
	}
	p.mu.Unlock()

	if isUpdate && had {
		now := time.Now().UTC()
		if prevImg != imgKey {
			_ = sink.RecordChange(ctx, core.Change{
				ID:         uuid.NewString(),
				EntityID:   id,
				Kind:       "rollout",
				Summary:    fmt.Sprintf("%s %s/%s image changed: %s -> %s", kind, ns, name, prevImg, imgKey),
				Before:     map[string]any{"images": prevImg},
				After:      map[string]any{"images": imgKey},
				Revision:   rev,
				OccurredAt: now,
			})
		} else if prevRes != resKey {
			_ = sink.RecordChange(ctx, core.Change{
				ID:         uuid.NewString(),
				EntityID:   id,
				Kind:       "resource_change",
				Summary:    fmt.Sprintf("%s %s/%s resources changed: %s -> %s", kind, ns, name, prevRes, resKey),
				Before:     map[string]any{"resources": prevRes},
				After:      map[string]any{"resources": resKey},
				Revision:   rev,
				OccurredAt: now,
			})
		} else if prevSpec != specKey {
			_ = sink.RecordChange(ctx, core.Change{
				ID:         uuid.NewString(),
				EntityID:   id,
				Kind:       "config_rollout",
				Summary:    fmt.Sprintf("%s %s/%s pod template config/annotations changed (rev %s)", kind, ns, name, rev),
				Before:     map[string]any{"spec_hash": prevSpec},
				After:      map[string]any{"spec_hash": specKey},
				Revision:   rev,
				OccurredAt: now,
			})
		}
	}
}

// mergeWorkloadAnnotations merges pod template annotations under workload metadata annotations
// (metadata takes precedence) so OCI/provenance annotations placed on pod templates are also visible.
func mergeWorkloadAnnotations(meta, podTpl map[string]string) map[string]string {
	if len(meta) == 0 && len(podTpl) == 0 {
		return nil
	}
	out := make(map[string]string, len(meta)+len(podTpl))
	for k, v := range podTpl {
		out[k] = v
	}
	for k, v := range meta {
		out[k] = v
	}
	return out
}

func isWorkloadKind(kind string) bool {
	switch strings.ToLower(kind) {
	case "deployment", "statefulset", "daemonset", "rollout":
		return true
	default:
		return false
	}
}

func normalizeActionKind(actionID string) string {
	switch actionID {
	case ActionDeploymentRollback, ActionWorkloadRollback:
		return "rollback"
	case ActionDeploymentScale, ActionWorkloadScale:
		return "scale"
	case ActionDeploymentRestart, ActionWorkloadRestart:
		return "restart"
	default:
		return ""
	}
}

// findPreviousControllerRevision returns the previous ControllerRevision owned by (ownerUID, ownerKind, ownerName)
// and extracts its pod template from Data.Raw.
func (p *Plugin) findPreviousControllerRevision(ctx context.Context, ns, ownerKind, ownerName string, ownerUID types.UID) (*appsv1.ControllerRevision, corev1.PodTemplateSpec, error) {
	list, err := p.client.AppsV1().ControllerRevisions(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, corev1.PodTemplateSpec{}, err
	}
	var owned []*appsv1.ControllerRevision
	for i := range list.Items {
		cr := &list.Items[i]
		if !isOwnedByRef(cr.OwnerReferences, ownerUID, ownerKind, ownerName) {
			continue
		}
		owned = append(owned, cr)
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i].Revision > owned[j].Revision })
	if len(owned) < 2 {
		return nil, corev1.PodTemplateSpec{}, fmt.Errorf("%s %s/%s has no previous ControllerRevision to roll back to", strings.ToLower(ownerKind), ns, ownerName)
	}
	prev := owned[1]
	tpl, err := extractPodTemplateFromCR(prev)
	if err != nil {
		return nil, corev1.PodTemplateSpec{}, fmt.Errorf("extract template from ControllerRevision %s: %w", prev.Name, err)
	}
	return prev, tpl, nil
}

func extractPodTemplateFromCR(cr *appsv1.ControllerRevision) (corev1.PodTemplateSpec, error) {
	if len(cr.Data.Raw) == 0 {
		return corev1.PodTemplateSpec{}, fmt.Errorf("ControllerRevision %s has empty data", cr.Name)
	}
	var wrapper struct {
		Spec struct {
			Template corev1.PodTemplateSpec `json:"template"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(cr.Data.Raw, &wrapper); err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	if len(wrapper.Spec.Template.Spec.Containers) == 0 {
		return corev1.PodTemplateSpec{}, fmt.Errorf("ControllerRevision %s data does not contain spec.template.spec.containers", cr.Name)
	}
	return wrapper.Spec.Template, nil
}

// isOwnedByRef matches ownerReferences by UID when both sides have a UID, falling back to
// kind + name only when UID is unset (common in synthetic unit tests).
func isOwnedByRef(refs []metav1.OwnerReference, ownerUID types.UID, ownerKind, ownerName string) bool {
	for _, r := range refs {
		if ownerUID != "" && r.UID != "" {
			if r.UID == ownerUID {
				return true
			}
			continue
		}
		if (ownerKind == "" || strings.EqualFold(r.Kind, ownerKind)) && r.Name == ownerName {
			return true
		}
	}
	return false
}

func (p *Plugin) previewWorkload(ctx context.Context, req core.ActionRequest, ns, kind, name string) (core.ActionPreview, error) {
	op := normalizeActionKind(req.ActionID)
	switch strings.ToLower(kind) {
	case "statefulset":
		sts, err := p.client.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return core.ActionPreview{}, err
		}
		replicas := int32(1)
		if sts.Spec.Replicas != nil {
			replicas = *sts.Spec.Replicas
		}
		switch op {
		case "rollback":
			prevCR, _, err := p.findPreviousControllerRevision(ctx, ns, "StatefulSet", name, sts.UID)
			if err != nil {
				return core.ActionPreview{Allowed: false, Summary: err.Error(), BlastRadius: int(replicas)}, nil
			}
			return core.ActionPreview{
				Allowed:     true,
				Summary:     fmt.Sprintf("rollback statefulset %s/%s to ControllerRevision %s (rev %d)", ns, name, prevCR.Name, prevCR.Revision),
				BlastRadius: int(replicas),
				Diff:        map[string]any{"to_revision": strconv.FormatInt(prevCR.Revision, 10), "controller_revision": prevCR.Name},
			}, nil
		case "scale":
			target, err := intParam(req.Params, "replicas")
			if err != nil {
				return core.ActionPreview{Allowed: false, Summary: err.Error()}, nil
			}
			return core.ActionPreview{
				Allowed:     target >= 0,
				Summary:     fmt.Sprintf("scale statefulset %s/%s from %d to %d replicas", ns, name, replicas, target),
				BlastRadius: int(max(replicas, int32(target))),
			}, nil
		case "restart":
			return core.ActionPreview{
				Allowed:     true,
				Summary:     fmt.Sprintf("rolling restart statefulset %s/%s (%d replicas)", ns, name, replicas),
				BlastRadius: int(replicas),
			}, nil
		}

	case "daemonset":
		ds, err := p.client.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return core.ActionPreview{}, err
		}
		desired := ds.Status.DesiredNumberScheduled
		if desired <= 0 {
			desired = 1
		}
		switch op {
		case "rollback":
			prevCR, _, err := p.findPreviousControllerRevision(ctx, ns, "DaemonSet", name, ds.UID)
			if err != nil {
				return core.ActionPreview{Allowed: false, Summary: err.Error(), BlastRadius: int(desired)}, nil
			}
			return core.ActionPreview{
				Allowed:     true,
				Summary:     fmt.Sprintf("rollback daemonset %s/%s to ControllerRevision %s (rev %d)", ns, name, prevCR.Name, prevCR.Revision),
				BlastRadius: int(desired),
				Diff:        map[string]any{"to_revision": strconv.FormatInt(prevCR.Revision, 10), "controller_revision": prevCR.Name},
			}, nil
		case "restart":
			return core.ActionPreview{
				Allowed:     true,
				Summary:     fmt.Sprintf("rolling restart daemonset %s/%s (%d pods)", ns, name, desired),
				BlastRadius: int(desired),
			}, nil
		default:
			return core.ActionPreview{Allowed: false, Summary: fmt.Sprintf("daemonset does not support %s", op)}, nil
		}

	case "rollout":
		return p.previewArgoRollout(ctx, req, op, ns, name)
	}
	return core.ActionPreview{}, fmt.Errorf("unsupported workload kind %q or action %q", kind, req.ActionID)
}

func (p *Plugin) executeWorkload(ctx context.Context, req core.ActionRequest, ns, kind, name string) (core.ActionResult, error) {
	op := normalizeActionKind(req.ActionID)
	now := time.Now().UTC()
	failure := func(stage mutationStage, err error) (core.ActionResult, error) {
		if stage == stageRead {
			return core.ActionResult{}, err
		}
		return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: false, Error: err.Error(), ExecutedAt: now}, err
	}
	switch strings.ToLower(kind) {
	case "statefulset":
		switch op {
		case "rollback":
			var prevCR *appsv1.ControllerRevision
			var oldTplBytes []byte
			var badRev string
			var uid types.UID
			stage, err := p.mutateStatefulSet(ctx, ns, name, func(sts *appsv1.StatefulSet) error {
				tpl, err := p.prepareControllerRollback(ctx, ns, "StatefulSet", name, sts.UID, &sts.Spec.Template, &prevCR, &oldTplBytes)
				if err != nil {
					return err
				}
				badRev = sts.Status.UpdateRevision
				uid = sts.UID
				sts.Spec.Template = tpl
				return nil
			})
			if err != nil {
				return failure(stage, err)
			}
			// Kubernetes OrderedReady StatefulSets will not recreate an unready/crashing pod after
			// reverting spec.template ("forced rollback"); delete stuck unready pods owned by this
			// StatefulSet so the controller immediately recreates them from the rolled-back revision.
			p.deleteStuckStatefulSetPods(ctx, ns, name, uid, badRev)
			return controllerRollbackResult(req, "statefulset", ns, name, prevCR, oldTplBytes, now), nil
		case "scale":
			var prev int32
			var paramErr error
			stage, err := p.mutateStatefulSet(ctx, ns, name, func(sts *appsv1.StatefulSet) error {
				var target int
				target, paramErr = intParam(req.Params, "replicas")
				if paramErr != nil {
					return paramErr
				}
				prev = currentReplicas(sts.Spec.Replicas)
				r := int32(target)
				sts.Spec.Replicas = &r
				return nil
			})
			if paramErr != nil {
				return core.ActionResult{}, paramErr
			}
			if err != nil {
				return failure(stage, err)
			}
			target, _ := intParam(req.Params, "replicas")
			return core.ActionResult{
				IdempotencyKey: req.IdempotencyKey,
				Succeeded:      true,
				Summary:        fmt.Sprintf("scaled statefulset %s/%s from %d to %d replicas", ns, name, prev, target),
				UndoToken:      map[string]any{"previous_replicas": int(prev), "workload_kind": "statefulset"},
				ExecutedAt:     now,
			}, nil
		case "restart":
			stage, err := p.mutateStatefulSet(ctx, ns, name, func(sts *appsv1.StatefulSet) error {
				markRestart(&sts.Spec.Template, now)
				return nil
			})
			if err != nil {
				return failure(stage, err)
			}
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: true, Summary: fmt.Sprintf("restarted statefulset %s/%s", ns, name), ExecutedAt: now}, nil
		}
		if _, err := p.client.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			return core.ActionResult{}, err
		}

	case "daemonset":
		switch op {
		case "rollback":
			var prevCR *appsv1.ControllerRevision
			var oldTplBytes []byte
			stage, err := p.mutateDaemonSet(ctx, ns, name, func(ds *appsv1.DaemonSet) error {
				tpl, err := p.prepareControllerRollback(ctx, ns, "DaemonSet", name, ds.UID, &ds.Spec.Template, &prevCR, &oldTplBytes)
				if err != nil {
					return err
				}
				ds.Spec.Template = tpl
				return nil
			})
			if err != nil {
				return failure(stage, err)
			}
			return controllerRollbackResult(req, "daemonset", ns, name, prevCR, oldTplBytes, now), nil
		case "restart":
			stage, err := p.mutateDaemonSet(ctx, ns, name, func(ds *appsv1.DaemonSet) error {
				markRestart(&ds.Spec.Template, now)
				return nil
			})
			if err != nil {
				return failure(stage, err)
			}
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: true, Summary: fmt.Sprintf("restarted daemonset %s/%s", ns, name), ExecutedAt: now}, nil
		}
		if _, err := p.client.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			return core.ActionResult{}, err
		}

	case "rollout":
		return p.executeArgoRollout(ctx, req, op, ns, name, now)
	}
	return core.ActionResult{}, fmt.Errorf("unsupported workload kind %q or action %q", kind, req.ActionID)
}

func (p *Plugin) prepareControllerRollback(ctx context.Context, ns, kind, name string, uid types.UID, current *corev1.PodTemplateSpec, prev **appsv1.ControllerRevision, old *[]byte) (corev1.PodTemplateSpec, error) {
	cr, tpl, err := p.findPreviousControllerRevision(ctx, ns, kind, name, uid)
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	b, err := json.Marshal(*current)
	if err != nil {
		return corev1.PodTemplateSpec{}, err
	}
	*prev = cr
	*old = b
	out := *tpl.DeepCopy()
	delete(out.Labels, "controller-revision-hash")
	return out, nil
}

func controllerRollbackResult(req core.ActionRequest, kind, ns, name string, cr *appsv1.ControllerRevision, old []byte, now time.Time) core.ActionResult {
	return core.ActionResult{
		IdempotencyKey: req.IdempotencyKey,
		Succeeded:      true,
		Summary:        fmt.Sprintf("rolled back %s %s/%s to ControllerRevision %s (rev %d)", kind, ns, name, cr.Name, cr.Revision),
		UndoToken:      map[string]any{"previous_template_json": string(old), "workload_kind": kind},
		ExecutedAt:     now,
	}
}

func (p *Plugin) undoWorkload(ctx context.Context, req core.ActionRequest, res core.ActionResult, ns, kind, name string) (core.ActionResult, error) {
	op := normalizeActionKind(req.ActionID)
	now := time.Now().UTC()
	switch strings.ToLower(kind) {
	case "statefulset":
		switch op {
		case "rollback":
			tpl, err := restoreTemplate(res.UndoToken)
			if err != nil {
				return core.ActionResult{}, err
			}
			if _, err := p.mutateStatefulSet(ctx, ns, name, func(sts *appsv1.StatefulSet) error {
				sts.Spec.Template = *tpl.DeepCopy()
				return nil
			}); err != nil {
				return core.ActionResult{}, err
			}
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey + ":undo", Succeeded: true, Summary: fmt.Sprintf("undid rollback on statefulset %s/%s", ns, name), ExecutedAt: now}, nil
		case "scale":
			prev, err := intParam(res.UndoToken, "previous_replicas")
			if err != nil {
				return core.ActionResult{}, err
			}
			if _, err := p.mutateStatefulSet(ctx, ns, name, func(sts *appsv1.StatefulSet) error {
				r := int32(prev)
				sts.Spec.Replicas = &r
				return nil
			}); err != nil {
				return core.ActionResult{}, err
			}
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey + ":undo", Succeeded: true, Summary: fmt.Sprintf("undid scale on statefulset %s/%s back to %d", ns, name, prev), ExecutedAt: now}, nil
		}
		if _, err := p.client.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			return core.ActionResult{}, err
		}

	case "daemonset":
		if op == "rollback" {
			tpl, err := restoreTemplate(res.UndoToken)
			if err != nil {
				return core.ActionResult{}, err
			}
			if _, err := p.mutateDaemonSet(ctx, ns, name, func(ds *appsv1.DaemonSet) error {
				ds.Spec.Template = *tpl.DeepCopy()
				return nil
			}); err != nil {
				return core.ActionResult{}, err
			}
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey + ":undo", Succeeded: true, Summary: fmt.Sprintf("undid rollback on daemonset %s/%s", ns, name), ExecutedAt: now}, nil
		}
		if _, err := p.client.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
			return core.ActionResult{}, err
		}

	case "rollout":
		return p.undoArgoRollout(ctx, req, res, op, ns, name, now)
	}
	return core.ActionResult{}, fmt.Errorf("undo not supported for %s/%s", kind, req.ActionID)
}

func (p *Plugin) previewArgoRollout(ctx context.Context, req core.ActionRequest, op, ns, name string) (core.ActionPreview, error) {
	p.mu.Lock()
	dyn := p.dynClient
	p.mu.Unlock()
	if dyn == nil {
		return core.ActionPreview{Allowed: false, Summary: "dynamic client unavailable for Argo Rollout"}, nil
	}
	obj, err := dyn.Resource(argoRolloutGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return core.ActionPreview{}, err
	}
	replicas, _, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if replicas <= 0 {
		replicas = 1
	}
	switch op {
	case "rollback":
		prevRS, err := p.findPreviousRolloutReplicaSet(ctx, ns, name, obj.GetUID())
		if err != nil {
			return core.ActionPreview{Allowed: false, Summary: err.Error(), BlastRadius: int(replicas)}, nil
		}
		return core.ActionPreview{
			Allowed:     true,
			Summary:     fmt.Sprintf("rollback Argo Rollout %s/%s to ReplicaSet %s", ns, name, prevRS.Name),
			BlastRadius: int(replicas),
		}, nil
	case "restart":
		return core.ActionPreview{Allowed: true, Summary: fmt.Sprintf("restart Argo Rollout %s/%s", ns, name), BlastRadius: int(replicas)}, nil
	default:
		return core.ActionPreview{Allowed: false, Summary: fmt.Sprintf("Argo Rollout does not support %s", op)}, nil
	}
}

func (p *Plugin) executeArgoRollout(ctx context.Context, req core.ActionRequest, op, ns, name string, now time.Time) (core.ActionResult, error) {
	p.mu.Lock()
	dyn := p.dynClient
	p.mu.Unlock()
	if dyn == nil {
		return core.ActionResult{}, fmt.Errorf("dynamic client unavailable for Argo Rollout")
	}
	failure := func(stage mutationStage, err error) (core.ActionResult, error) {
		if stage == stageRead {
			return core.ActionResult{}, err
		}
		return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: false, Error: err.Error(), ExecutedAt: now}, err
	}
	switch op {
	case "rollback":
		var prevRS *appsv1.ReplicaSet
		var oldTplBytes []byte
		stage, err := mutateRollout(ctx, dyn, ns, name, "template", func(obj *unstructured.Unstructured) (any, error) {
			var err error
			prevRS, err = p.findPreviousRolloutReplicaSet(ctx, ns, name, obj.GetUID())
			if err != nil {
				return nil, err
			}
			oldTpl, _, _ := unstructured.NestedMap(obj.Object, "spec", "template")
			oldTplBytes, err = json.Marshal(oldTpl)
			if err != nil {
				return nil, err
			}
			newTpl := *prevRS.Spec.Template.DeepCopy()
			delete(newTpl.Labels, "rollouts-pod-template-hash")
			delete(newTpl.Labels, "pod-template-hash")
			return newTpl, nil
		})
		if err != nil {
			return failure(stage, err)
		}
		return core.ActionResult{
			IdempotencyKey: req.IdempotencyKey,
			Succeeded:      true,
			Summary:        fmt.Sprintf("rolled back Argo Rollout %s/%s to ReplicaSet %s", ns, name, prevRS.Name),
			UndoToken:      map[string]any{"previous_template_json": string(oldTplBytes), "workload_kind": "rollout"},
			ExecutedAt:     now,
		}, nil
	case "restart":
		stage, err := mutateRollout(ctx, dyn, ns, name, "restartAt", func(*unstructured.Unstructured) (any, error) {
			return now.Format(time.RFC3339), nil
		})
		if err != nil {
			return failure(stage, err)
		}
		return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: true, Summary: fmt.Sprintf("restarted Argo Rollout %s/%s", ns, name), ExecutedAt: now}, nil
	}
	if _, err := dyn.Resource(argoRolloutGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{}); err != nil {
		return core.ActionResult{}, err
	}
	return core.ActionResult{}, fmt.Errorf("unsupported Argo Rollout action %q", op)
}

func (p *Plugin) undoArgoRollout(ctx context.Context, req core.ActionRequest, res core.ActionResult, op, ns, name string, now time.Time) (core.ActionResult, error) {
	p.mu.Lock()
	dyn := p.dynClient
	p.mu.Unlock()
	if dyn == nil || op != "rollback" {
		return core.ActionResult{}, fmt.Errorf("undo not supported for rollout/%s", op)
	}
	raw, _ := res.UndoToken["previous_template_json"].(string)
	if raw == "" {
		return core.ActionResult{}, fmt.Errorf("missing previous_template_json in undo token")
	}
	var tpl map[string]any
	if err := json.Unmarshal([]byte(raw), &tpl); err != nil {
		return core.ActionResult{}, err
	}
	if _, err := mutateRollout(ctx, dyn, ns, name, "template", func(*unstructured.Unstructured) (any, error) {
		return runtime.DeepCopyJSON(tpl), nil
	}); err != nil {
		return core.ActionResult{}, err
	}
	return core.ActionResult{IdempotencyKey: req.IdempotencyKey + ":undo", Succeeded: true, Summary: fmt.Sprintf("undid rollback on Argo Rollout %s/%s", ns, name), ExecutedAt: now}, nil
}

func (p *Plugin) findPreviousRolloutReplicaSet(ctx context.Context, ns, rolloutName string, rolloutUID types.UID) (*appsv1.ReplicaSet, error) {
	list, err := p.client.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	type revRS struct {
		rev int64
		rs  *appsv1.ReplicaSet
	}
	var owned []revRS
	for i := range list.Items {
		rs := &list.Items[i]
		if !isOwnedByRef(rs.OwnerReferences, rolloutUID, "Rollout", rolloutName) {
			continue
		}
		rev, _ := strconv.ParseInt(rs.Annotations["rollout.argoproj.io/revision"], 10, 64)
		if rev == 0 {
			rev, _ = strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
		}
		owned = append(owned, revRS{rev: rev, rs: rs})
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i].rev > owned[j].rev })
	if len(owned) < 2 {
		return nil, fmt.Errorf("rollout %s/%s has no previous ReplicaSet to roll back to", ns, rolloutName)
	}
	return owned[1].rs, nil
}

func (p *Plugin) deleteStuckStatefulSetPods(ctx context.Context, ns, stsName string, stsUID types.UID, badRev string) {
	pods, err := p.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	stuck := func(pod *corev1.Pod) bool {
		if !isOwnedByRef(pod.OwnerReferences, stsUID, "StatefulSet", stsName) || isPodReady(pod) || pod.DeletionTimestamp != nil {
			return false
		}
		if badRev != "" && pod.Labels["controller-revision-hash"] != "" && pod.Labels["controller-revision-hash"] != badRev {
			return false
		}
		return true
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !stuck(pod) {
			continue
		}
		name, uid := pod.Name, pod.UID
		first := true
		_ = retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			current := pod
			if !first {
				var err error
				current, err = p.client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return nil
				}
				if err != nil {
					return err
				}
				if current.UID != uid || !stuck(current) {
					return nil
				}
			}
			first = false
			var pre metav1.Preconditions
			if current.UID != "" {
				u := current.UID
				pre.UID = &u
			}
			if current.ResourceVersion != "" {
				rv := current.ResourceVersion
				pre.ResourceVersion = &rv
			}
			err := p.client.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &pre})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		})
	}
}

func isPodReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
