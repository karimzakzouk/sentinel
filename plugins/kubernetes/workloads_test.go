package kubernetes_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func crDataForImage(t *testing.T, img string) runtime.RawExtension {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"spec": map[string]any{
			"template": corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: img}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: b}
}

func TestStatefulSetRollbackAndUndo(t *testing.T) {
	ctx := context.Background()
	replicas := int32(2)
	stsUID := types.UID("sts-uid-1")
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db-cache", Namespace: "prod", UID: stsUID},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "cache:v2-bad"}}},
			},
		},
		Status: appsv1.StatefulSetStatus{ReadyReplicas: 2},
	}
	cr1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "db-cache-rev1", Namespace: "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "db-cache", UID: stsUID}},
		},
		Revision: 1,
		Data:     crDataForImage(t, "cache:v1-good"),
	}
	cr2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "db-cache-rev2", Namespace: "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "db-cache", UID: stsUID}},
		},
		Revision: 2,
		Data:     crDataForImage(t, "cache:v2-bad"),
	}
	// Unrelated ControllerRevision with same name prefix but different UID must be ignored!
	crOther := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "db-cache-other", Namespace: "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "db-cache", UID: types.UID("other-uid")}},
		},
		Revision: 99,
		Data:     crDataForImage(t, "cache:wrong-owner"),
	}

	kc := fake.NewSimpleClientset(sts, cr1, cr2, crOther)
	kp := k8splugin.New(kc, "prod")
	eid := k8splugin.EntityID("prod", "statefulset", "db-cache")
	req := core.ActionRequest{IdempotencyKey: "k1", ActionID: k8splugin.ActionWorkloadRollback, TargetEntity: eid}

	prev, err := kp.Preview(ctx, req)
	if err != nil || !prev.Allowed || prev.BlastRadius != 2 {
		t.Fatalf("preview statefulset rollback failed: %+v err=%v", prev, err)
	}
	res, err := kp.Execute(ctx, req)
	if err != nil || !res.Succeeded {
		t.Fatalf("execute statefulset rollback failed: %+v err=%v", res, err)
	}
	got, _ := kc.AppsV1().StatefulSets("prod").Get(ctx, "db-cache", metav1.GetOptions{})
	if img := got.Spec.Template.Spec.Containers[0].Image; img != "cache:v1-good" {
		t.Fatalf("expected statefulset rolled back to cache:v1-good, got %q", img)
	}
	chk, err := kp.RunCheck(ctx, core.Entity{ID: eid}, nil)
	if err != nil || !chk.Passed {
		t.Fatalf("expected statefulset readiness check to pass, got %+v err=%v", chk, err)
	}
	if _, err := kp.Undo(ctx, req, res); err != nil {
		t.Fatalf("undo statefulset rollback failed: %v", err)
	}
	gotUndo, _ := kc.AppsV1().StatefulSets("prod").Get(ctx, "db-cache", metav1.GetOptions{})
	if img := gotUndo.Spec.Template.Spec.Containers[0].Image; img != "cache:v2-bad" {
		t.Fatalf("expected statefulset undo to restore cache:v2-bad, got %q", img)
	}
}

func TestDaemonSetRollbackAndUndo(t *testing.T) {
	ctx := context.Background()
	dsUID := types.UID("ds-uid-1")
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "node-agent", Namespace: "ops", UID: dsUID},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "agent:v2"}}},
			},
		},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberReady: 3},
	}
	cr1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-agent-1", Namespace: "ops",
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "node-agent", UID: dsUID}},
		},
		Revision: 1,
		Data:     crDataForImage(t, "agent:v1"),
	}
	cr2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-agent-2", Namespace: "ops",
			OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", Name: "node-agent", UID: dsUID}},
		},
		Revision: 2,
		Data:     crDataForImage(t, "agent:v2"),
	}

	kc := fake.NewSimpleClientset(ds, cr1, cr2)
	kp := k8splugin.New(kc, "ops")
	eid := k8splugin.EntityID("ops", "daemonset", "node-agent")
	req := core.ActionRequest{IdempotencyKey: "ds1", ActionID: k8splugin.ActionWorkloadRollback, TargetEntity: eid}

	res, err := kp.Execute(ctx, req)
	if err != nil || !res.Succeeded {
		t.Fatalf("daemonset rollback failed: %+v err=%v", res, err)
	}
	got, _ := kc.AppsV1().DaemonSets("ops").Get(ctx, "node-agent", metav1.GetOptions{})
	if img := got.Spec.Template.Spec.Containers[0].Image; img != "agent:v1" {
		t.Fatalf("expected daemonset image agent:v1, got %q", img)
	}
	if _, err := kp.Undo(ctx, req, res); err != nil {
		t.Fatalf("daemonset undo failed: %v", err)
	}
	gotUndo, _ := kc.AppsV1().DaemonSets("ops").Get(ctx, "node-agent", metav1.GetOptions{})
	if img := gotUndo.Spec.Template.Spec.Containers[0].Image; img != "agent:v2" {
		t.Fatalf("expected daemonset undo image agent:v2, got %q", img)
	}
}

func TestArgoRolloutDiscoveryAndRollback(t *testing.T) {
	ctx := context.Background()
	roUID := types.UID("rollout-uid-1")
	rs1 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-rs-1", Namespace: "prod",
			Annotations:     map[string]string{"rollout.argoproj.io/revision": "1"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Rollout", Name: "web", UID: roUID}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "web:v1"}}},
			},
		},
	}
	rs2 := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-rs-2", Namespace: "prod",
			Annotations:     map[string]string{"rollout.argoproj.io/revision": "2"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "Rollout", Name: "web", UID: roUID}},
		},
		Spec: appsv1.ReplicaSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "web:v2"}}},
			},
		},
	}
	kc := fake.NewSimpleClientset(rs1, rs2)
	fakeDisc := kc.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDisc.Resources = []*metav1.APIResourceList{{
		GroupVersion: "argoproj.io/v1alpha1",
		APIResources: []metav1.APIResource{{Name: "rollouts", Kind: "Rollout", Namespaced: true}},
	}}

	roGVR := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}
	roObj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Rollout",
			"metadata":   map[string]any{"name": "web", "namespace": "prod", "uid": string(roUID)},
			"spec": map[string]any{
				"replicas": int64(2),
				"template": map[string]any{
					"spec": map[string]any{
						"containers": []any{map[string]any{"name": "web", "image": "web:v2"}},
					},
				},
			},
		},
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		roGVR: "RolloutList",
	}, roObj)

	kp := k8splugin.New(kc, "prod").WithDynamicClient(dyn)
	eid := k8splugin.EntityID("prod", "rollout", "web")
	req := core.ActionRequest{IdempotencyKey: "ro1", ActionID: k8splugin.ActionWorkloadRollback, TargetEntity: eid}

	prev, err := kp.Preview(ctx, req)
	if err != nil || !prev.Allowed {
		t.Fatalf("preview argo rollout failed: %+v err=%v", prev, err)
	}
	res, err := kp.Execute(ctx, req)
	if err != nil || !res.Succeeded {
		t.Fatalf("execute argo rollout rollback failed: %+v err=%v", res, err)
	}
	got, _ := dyn.Resource(roGVR).Namespace("prod").Get(ctx, "web", metav1.GetOptions{})
	containers, _, _ := unstructured.NestedSlice(got.Object, "spec", "template", "spec", "containers")
	if len(containers) == 0 || containers[0].(map[string]any)["image"] != "web:v1" {
		t.Fatalf("expected rollout rolled back to web:v1, got %+v", containers)
	}
}

func TestStatefulSetRollback_DeletesStuckUnreadyPodForForcedRollback(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	stsUID := types.UID("sts-uid-stuck")
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "sts-crash", Namespace: "prod", UID: stsUID},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app:v2-bad"}}},
			},
		},
		Status: appsv1.StatefulSetStatus{UpdateRevision: "sts-crash-rev2"},
	}
	cr1 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sts-crash-rev1", Namespace: "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "sts-crash", UID: stsUID}},
		},
		Revision: 1,
		Data:     crDataForImage(t, "app:v1-good"),
	}
	cr2 := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sts-crash-rev2", Namespace: "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "sts-crash", UID: stsUID}},
		},
		Revision: 2,
		Data:     crDataForImage(t, "app:v2-bad"),
	}
	stuckPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sts-crash-0", Namespace: "prod",
			Labels:          map[string]string{"controller-revision-hash": "sts-crash-rev2"},
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "sts-crash", UID: stsUID}},
		},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
		},
	}

	kc := fake.NewSimpleClientset(sts, cr1, cr2, stuckPod)
	kp := k8splugin.New(kc, "prod")
	eid := k8splugin.EntityID("prod", "statefulset", "sts-crash")
	res, err := kp.Execute(ctx, core.ActionRequest{IdempotencyKey: "k-stuck", ActionID: k8splugin.ActionWorkloadRollback, TargetEntity: eid})
	if err != nil || !res.Succeeded {
		t.Fatalf("execute failed: %+v err=%v", res, err)
	}
	if _, err := kc.CoreV1().Pods("prod").Get(ctx, "sts-crash-0", metav1.GetOptions{}); err == nil {
		t.Fatalf("expected stuck unready pod sts-crash-0 to be deleted so StatefulSet controller recreates it")
	}
}
