package kubernetes_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type conflictFixture struct {
	kind     string
	gvr      schema.GroupVersionResource
	kc       *fake.Clientset
	dyn      *dynamicfake.FakeDynamicClient
	tracker  k8stesting.ObjectTracker
	plugin   *k8splugin.Plugin
	phase    string
	writes   map[string]int
	versions int
}

func conflictTemplate(image string) corev1.PodTemplateSpec {
	tpl := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}}}
	if image == "bad" {
		tpl.Annotations = map[string]string{"bad-release": "true"}
	}
	return tpl
}

func newConflictFixture(t *testing.T, kind string) *conflictFixture {
	t.Helper()
	uid := types.UID("workload-uid")
	om := metav1.ObjectMeta{Name: "app", Namespace: "prod", UID: uid, ResourceVersion: "1", Annotations: map[string]string{"initial": "yes"}}
	owners := []metav1.OwnerReference{{Kind: kind, Name: "app", UID: uid}}
	replicas := int32(2)
	f := &conflictFixture{kind: kind, writes: map[string]int{}, versions: 1, phase: "execute"}
	var objs []runtime.Object

	switch kind {
	case "Deployment", "Rollout":
		for i, img := range []string{"good", "bad"} {
			rev := strconv.Itoa(i + 1)
			objs = append(objs, &appsv1.ReplicaSet{
				ObjectMeta: metav1.ObjectMeta{Name: "app-" + rev, Namespace: "prod", OwnerReferences: owners,
					Annotations: map[string]string{"deployment.kubernetes.io/revision": rev, "rollout.argoproj.io/revision": rev}},
				Spec: appsv1.ReplicaSetSpec{Template: conflictTemplate(img)},
			})
		}
	default:
		for i, img := range []string{"good", "bad"} {
			data, err := json.Marshal(map[string]any{"spec": map[string]any{"template": conflictTemplate(img)}})
			if err != nil {
				t.Fatal(err)
			}
			objs = append(objs, &appsv1.ControllerRevision{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("app-%d", i+1), Namespace: "prod", OwnerReferences: owners},
				Revision:   int64(i + 1), Data: runtime.RawExtension{Raw: data},
			})
		}
	}

	var rollout runtime.Object
	switch kind {
	case "Deployment":
		f.gvr = appsv1.SchemeGroupVersion.WithResource("deployments")
		objs = append(objs, &appsv1.Deployment{ObjectMeta: om, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Template: conflictTemplate("bad")}})
	case "StatefulSet":
		f.gvr = appsv1.SchemeGroupVersion.WithResource("statefulsets")
		objs = append(objs, &appsv1.StatefulSet{ObjectMeta: om, Spec: appsv1.StatefulSetSpec{Replicas: &replicas, Template: conflictTemplate("bad")}})
	case "DaemonSet":
		f.gvr = appsv1.SchemeGroupVersion.WithResource("daemonsets")
		objs = append(objs, &appsv1.DaemonSet{ObjectMeta: om, Spec: appsv1.DaemonSetSpec{Template: conflictTemplate("bad")}})
	case "Rollout":
		f.gvr = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}
		tpl, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ptrTemplate(conflictTemplate("bad")))
		if err != nil {
			t.Fatal(err)
		}
		// Normalize numeric values to the types used by the dynamic client.
		b, _ := json.Marshal(tpl)
		tpl = map[string]any{}
		_ = json.Unmarshal(b, &tpl)
		rollout = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
			"metadata": map[string]any{"name": "app", "namespace": "prod", "uid": string(uid), "resourceVersion": "1",
				"annotations": map[string]any{"initial": "yes"}},
			"spec": map[string]any{"replicas": int64(2), "template": tpl},
		}}
	}
	f.kc = fake.NewSimpleClientset(objs...)
	f.plugin = k8splugin.New(f.kc, "prod")
	f.tracker = f.kc.Tracker()
	if rollout != nil {
		f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{f.gvr: "RolloutList"}, rollout)
		f.plugin.WithDynamicClient(f.dyn)
		f.tracker = f.dyn.Tracker()
	}
	return f
}

func ptrTemplate(t corev1.PodTemplateSpec) *corev1.PodTemplateSpec { return &t }

func (f *conflictFixture) get(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	obj, err := f.tracker.Get(f.gvr, "prod", "app")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	if err := json.Unmarshal(b, &u.Object); err != nil {
		t.Fatal(err)
	}
	return u
}

func (f *conflictFixture) put(t *testing.T, u *unstructured.Unstructured) {
	t.Helper()
	current, err := f.tracker.Get(f.gvr, "prod", "app")
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(u.Object)
	if err != nil {
		t.Fatal(err)
	}
	next := reflect.New(reflect.TypeOf(current).Elem()).Interface().(runtime.Object)
	if err := json.Unmarshal(b, next); err != nil {
		t.Fatal(err)
	}
	if err := f.tracker.Update(f.gvr, next, "prod"); err != nil {
		t.Fatal(err)
	}
}

func setNested(t *testing.T, u *unstructured.Unstructured, value string, fields ...string) {
	t.Helper()
	if err := unstructured.SetNestedField(u.Object, value, fields...); err != nil {
		t.Fatal(err)
	}
}

func (f *conflictFixture) conflict() error {
	return apierrors.NewConflict(f.gvr.GroupResource(), "app", errors.New("the object has been modified; please apply your changes to the latest version and try again"))
}

func (f *conflictFixture) inject(t *testing.T, action string) {
	verb := "update"
	if f.kind == "Rollout" {
		verb = "patch"
	}
	reactor := func(a k8stesting.Action) (bool, runtime.Object, error) {
		f.writes[f.phase]++
		if f.writes[f.phase] == 1 {
			u := f.get(t)
			f.versions++
			u.SetResourceVersion(strconv.Itoa(f.versions))
			setNested(t, u, "preserved", "metadata", "annotations", "controller-"+f.phase)
			if err := unstructured.SetNestedField(u.Object, int64(f.versions), "status", "observedGeneration"); err != nil {
				t.Fatal(err)
			}
			if f.phase == "execute" {
				if action == "scale" {
					if err := unstructured.SetNestedField(u.Object, int64(3), "spec", "replicas"); err != nil {
						t.Fatal(err)
					}
				} else {
					setNested(t, u, "latest", "spec", "template", "metadata", "annotations", "concurrent")
				}
			} else {
				setNested(t, u, "must-disappear", "spec", "template", "metadata", "annotations", "intermediate")
				if action == "scale" && f.kind != "DaemonSet" {
					if err := unstructured.SetNestedField(u.Object, int64(4), "spec", "replicas"); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.put(t, u)
			return true, nil, f.conflict()
		}

		var submitted string
		switch a := a.(type) {
		case k8stesting.UpdateAction:
			m, err := meta.Accessor(a.GetObject())
			if err != nil {
				t.Fatal(err)
			}
			submitted = m.GetResourceVersion()
		case k8stesting.PatchAction:
			var ops []map[string]any
			if err := json.Unmarshal(a.GetPatch(), &ops); err != nil {
				t.Fatalf("expected conditional JSON patch, got %s: %v", a.GetPatch(), err)
			}
			for _, op := range ops {
				if op["path"] == "/metadata/resourceVersion" {
					submitted, _ = op["value"].(string)
				}
			}
		}
		if current := f.get(t).GetResourceVersion(); submitted != current {
			t.Errorf("%s: wrote stale resourceVersion %q, current is %q", f.phase, submitted, current)
			return true, nil, f.conflict()
		}
		return false, nil, nil
	}
	if f.dyn != nil {
		f.dyn.PrependReactor(verb, f.gvr.Resource, reactor)
	} else {
		f.kc.PrependReactor(verb, f.gvr.Resource, reactor)
	}
}

func templateAnnotations(u *unstructured.Unstructured) map[string]string {
	m, _, _ := unstructured.NestedStringMap(u.Object, "spec", "template", "metadata", "annotations")
	return m
}

func templateImage(t *testing.T, u *unstructured.Unstructured) string {
	t.Helper()
	c, _, err := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "containers")
	if err != nil || len(c) == 0 {
		t.Fatalf("missing containers: %v", u.Object)
	}
	return c[0].(map[string]any)["image"].(string)
}

func TestWorkloadActionsRecomputeAfterConflict(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"Deployment", "StatefulSet", "DaemonSet", "Rollout"} {
		for _, action := range []string{"rollback", "scale", "restart"} {
			if action == "scale" && (kind == "DaemonSet" || kind == "Rollout") {
				continue
			}
			t.Run(kind+"/"+action, func(t *testing.T) {
				f := newConflictFixture(t, kind)
				f.inject(t, action)
				req := core.ActionRequest{
					IdempotencyKey: "conflict",
					ActionID:       "k8s.workload." + action,
					TargetEntity:   k8splugin.EntityID("prod", kind, "app"),
					Params:         map[string]any{"replicas": 5},
				}
				res, err := f.plugin.Execute(ctx, req)
				if err != nil || !res.Succeeded {
					t.Fatalf("execute: %+v, err=%v", res, err)
				}
				if f.writes["execute"] != 2 {
					t.Fatalf("expected two execute writes, got %d", f.writes["execute"])
				}
				got := f.get(t)
				assertController := func(u *unstructured.Unstructured, phases ...string) {
					t.Helper()
					for _, ph := range phases {
						if u.GetAnnotations()["controller-"+ph] != "preserved" {
							t.Errorf("lost concurrent controller annotation from %s: %v", ph, u.GetAnnotations())
						}
					}
					gen := testNumber(u, "status", "observedGeneration")
					if gen != int64(f.versions) {
						t.Errorf("lost controller status: got %d want %d", gen, f.versions)
					}
				}
				assertController(got, "execute")

				annotations := templateAnnotations(got)
				switch action {
				case "rollback":
					if img := templateImage(t, got); img != "good" {
						t.Fatalf("rollback image = %q", img)
					}
					if len(annotations) != 0 {
						t.Errorf("rollback merged with current template instead of replacing it: %v", annotations)
					}
				case "scale":
					r := testNumber(got, "spec", "replicas")
					if r != 5 {
						t.Errorf("replicas = %d, want 5", r)
					}
				case "restart":
					if annotations["concurrent"] != "latest" {
						t.Errorf("restart lost concurrent template change: %v", annotations)
					}
					stamp := annotations["kubectl.kubernetes.io/restartedAt"]
					if kind == "Rollout" {
						stamp, _, _ = unstructured.NestedString(got.Object, "spec", "restartAt")
					}
					if stamp == "" {
						t.Error("restart timestamp missing")
					}
					return
				}

				f.phase = "undo"
				if _, err := f.plugin.Undo(ctx, req, res); err != nil {
					t.Fatalf("undo: %v", err)
				}
				if f.writes["undo"] != 2 {
					t.Fatalf("expected two undo writes, got %d", f.writes["undo"])
				}
				got = f.get(t)
				assertController(got, "execute", "undo")
				if action == "rollback" {
					if img := templateImage(t, got); img != "bad" {
						t.Errorf("undo image = %q", img)
					}
					want := map[string]string{"bad-release": "true", "concurrent": "latest"}
					if ann := templateAnnotations(got); !reflect.DeepEqual(ann, want) {
						t.Errorf("undo template annotations = %v, want latest pre-rollback state %v", ann, want)
					}
				} else {
					r := testNumber(got, "spec", "replicas")
					if r != 3 {
						t.Errorf("undo replicas = %d, want latest pre-action count 3", r)
					}
				}
			})
		}
	}
}

func TestWorkloadMutationStopsOnErrorsOrReplacement(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"forbidden", "persistent conflict", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			f := newConflictFixture(t, "Deployment")
			writes := 0
			forbidden := apierrors.NewForbidden(f.gvr.GroupResource(), "app", errors.New("denied"))
			f.kc.PrependReactor("update", "deployments", func(a k8stesting.Action) (bool, runtime.Object, error) {
				writes++
				switch mode {
				case "forbidden":
					return true, nil, forbidden
				case "replaced":
					u := f.get(t)
					u.SetUID(types.UID("replacement"))
					f.put(t, u)
				}
				return true, nil, f.conflict()
			})
			req := core.ActionRequest{IdempotencyKey: "x", ActionID: k8splugin.ActionWorkloadScale,
				TargetEntity: k8splugin.EntityID("prod", "deployment", "app"), Params: map[string]any{"replicas": 5}}
			res, err := f.plugin.Execute(ctx, req)
			if err == nil {
				t.Fatalf("expected error, got %+v", res)
			}
			switch mode {
			case "forbidden":
				if writes != 1 || !apierrors.IsForbidden(err) {
					t.Errorf("writes=%d err=%v", writes, err)
				}
			case "persistent conflict":
				if writes < 2 || writes > 10 || !apierrors.IsConflict(err) {
					t.Errorf("expected bounded retries and conflict, writes=%d err=%v", writes, err)
				}
			case "replaced":
				if writes != 1 {
					t.Errorf("wrote to replacement object: writes=%d", writes)
				}
			}
		})
	}
}

func TestStatefulSetStuckPodDeletionRechecksAfterConflict(t *testing.T) {
	ctx := context.Background()
	f := newConflictFixture(t, "StatefulSet")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "app-0", Namespace: "prod", UID: "pod-uid", ResourceVersion: "10",
		OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "app", UID: "workload-uid"}},
	}}
	if _, err := f.kc.CoreV1().Pods("prod").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deletes := 0
	f.kc.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		deletes++
		pre := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		if pre == nil || pre.UID == nil || *pre.UID != "pod-uid" || pre.ResourceVersion == nil || *pre.ResourceVersion != "10" {
			t.Errorf("delete missing preconditions: %+v", pre)
		}
		changed := pod.DeepCopy()
		changed.ResourceVersion = "11"
		changed.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		if err := f.kc.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), changed, "prod"); err != nil {
			t.Fatal(err)
		}
		return true, nil, apierrors.NewConflict(corev1.SchemeGroupVersion.WithResource("pods").GroupResource(), "app-0", errors.New("modified"))
	})
	req := core.ActionRequest{IdempotencyKey: "x", ActionID: k8splugin.ActionWorkloadRollback, TargetEntity: k8splugin.EntityID("prod", "statefulset", "app")}
	if _, err := f.plugin.Execute(ctx, req); err != nil {
		t.Fatal(err)
	}
	if deletes != 1 {
		t.Errorf("deletes=%d, want 1", deletes)
	}
	if _, err := f.kc.CoreV1().Pods("prod").Get(ctx, "app-0", metav1.GetOptions{}); err != nil {
		t.Errorf("pod that became ready was deleted: %v", err)
	}
}

func testNumber(u *unstructured.Unstructured, fields ...string) int64 {
	v, _, _ := unstructured.NestedFieldNoCopy(u.Object, fields...)
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int32:
		return int64(n)
	default:
		return 0
	}
}
