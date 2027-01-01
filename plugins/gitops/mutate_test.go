package gitops_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestGitOpsPauseResumeRecomputeAfterConflict(t *testing.T) {
	ctx := context.Background()
	for _, tool := range []string{"argocd", "flux"} {
		t.Run(tool, func(t *testing.T) {
			var gvr schema.GroupVersionResource
			var obj *unstructured.Unstructured
			var entity core.Entity
			entity.Kind = "deployment"
			entity.Name = "checkout"
			entity.Scope = "prod"
			if tool == "argocd" {
				gvr = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
				obj = makeArgoApp("owner", "prod", "checkout")
				entity.Annotations = map[string]string{"argocd.argoproj.io/tracking-id": "owner:apps/Deployment:prod/checkout"}
			} else {
				gvr = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
				obj = &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "kustomize.toolkit.fluxcd.io/v1", "kind": "Kustomization",
					"metadata": map[string]any{"name": "owner", "namespace": "flux-system"},
					"spec":     map[string]any{"suspend": false},
				}}
				entity.Labels = map[string]string{"kustomize.toolkit.fluxcd.io/name": "owner", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"}
			}
			obj.SetResourceVersion("1")
			obj.SetUID("owner-uid")
			ns := obj.GetNamespace()
			dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: obj.GetKind() + "List"}, obj)
			adapters, err := gitops.LoadBuiltinAdapters()
			if err != nil {
				t.Fatal(err)
			}
			eng := gitops.NewEngine(adapters, gitops.NewDynamicPatchClientWithInterfaces(dyn, nil))

			get := func() *unstructured.Unstructured {
				o, err := dyn.Tracker().Get(gvr, ns, "owner")
				if err != nil {
					t.Fatal(err)
				}
				return o.(*unstructured.Unstructured).DeepCopy()
			}
			phase := "pause"
			writes := map[string]int{}
			version := 1
			latestArgo := map[string]any{"prune": false, "selfHeal": true}
			dyn.PrependReactor("patch", gvr.Resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
				writes[phase]++
				u := get()
				if writes[phase] == 1 {
					version++
					u.SetResourceVersion(strconv.Itoa(version))
					u.SetAnnotations(map[string]string{"controller-" + phase: "preserved"})
					_ = unstructured.SetNestedField(u.Object, "reconciled-"+phase, "status", "phase")
					if phase == "pause" && tool == "argocd" {
						_ = unstructured.SetNestedMap(u.Object, runtime.DeepCopyJSON(latestArgo), "spec", "syncPolicy", "automated")
					}
					if phase == "resume" {
						_ = unstructured.SetNestedField(u.Object, "keep", "spec", "concurrentSetting")
						if tool == "argocd" {
							// A leftover field inside the restored object must not survive exact restoration.
							_ = unstructured.SetNestedField(u.Object, true, "spec", "syncPolicy", "automated", "allowEmpty")
						}
					}
					if err := dyn.Tracker().Update(gvr, u, ns); err != nil {
						t.Fatal(err)
					}
					return true, nil, apierrors.NewConflict(gvr.GroupResource(), "owner", errors.New("modified"))
				}

				pa := a.(k8stesting.PatchAction)
				var submitted string
				if pa.GetPatchType() == "application/json-patch+json" {
					var ops []map[string]any
					if err := json.Unmarshal(pa.GetPatch(), &ops); err != nil {
						t.Fatal(err)
					}
					for _, op := range ops {
						if op["path"] == "/metadata/resourceVersion" {
							submitted, _ = op["value"].(string)
						}
					}
				} else {
					var patch map[string]any
					if err := json.Unmarshal(pa.GetPatch(), &patch); err != nil {
						t.Fatal(err)
					}
					submitted, _, _ = unstructured.NestedString(patch, "metadata", "resourceVersion")
				}
				if submitted != u.GetResourceVersion() {
					t.Errorf("%s wrote stale or missing resourceVersion %q, current %q", phase, submitted, u.GetResourceVersion())
					return true, nil, apierrors.NewConflict(gvr.GroupResource(), "owner", errors.New("stale"))
				}
				return false, nil, nil
			})

			tok, err := eng.PauseIfManaged(ctx, entity)
			if err != nil || tok == nil || tok.AlreadyPaused {
				t.Fatalf("pause: tok=%+v err=%v", tok, err)
			}
			u := get()
			if tool == "argocd" {
				if auto, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "syncPolicy", "automated"); found && auto != nil {
					t.Errorf("argo not paused: %v", u.Object)
				}
			} else if suspended, _, _ := unstructured.NestedBool(u.Object, "spec", "suspend"); !suspended {
				t.Errorf("flux not paused: %v", u.Object)
			}
			if u.GetAnnotations()["controller-pause"] != "preserved" {
				t.Error("pause lost concurrent controller annotation")
			}

			// Persist and reload the token as it would be across requests.
			b, err := json.Marshal(tok)
			if err != nil {
				t.Fatal(err)
			}
			var restored gitops.PauseToken
			if err := json.Unmarshal(b, &restored); err != nil {
				t.Fatal(err)
			}
			phase = "resume"
			if err := eng.Resume(ctx, &restored); err != nil {
				t.Fatalf("resume: %v", err)
			}
			u = get()
			if writes["pause"] != 2 || writes["resume"] != 2 {
				t.Errorf("unexpected write counts: %v", writes)
			}
			if tool == "argocd" {
				auto, _, _ := unstructured.NestedMap(u.Object, "spec", "syncPolicy", "automated")
				if !reflect.DeepEqual(auto, latestArgo) {
					t.Errorf("restored sync policy = %v, want latest pre-pause policy %v", auto, latestArgo)
				}
			} else if suspended, found, _ := unstructured.NestedBool(u.Object, "spec", "suspend"); !found || suspended {
				t.Errorf("flux not resumed: %v", u.Object)
			}
			if setting, _, _ := unstructured.NestedString(u.Object, "spec", "concurrentSetting"); setting != "keep" {
				t.Error("resume lost unrelated concurrent spec change")
			}
			if u.GetAnnotations()["controller-resume"] != "preserved" {
				t.Error("resume lost concurrent controller annotation")
			}
			if status, _, _ := unstructured.NestedString(u.Object, "status", "phase"); status != "reconciled-resume" {
				t.Errorf("resume lost controller status: %q", status)
			}

			// A recreated controller object with the same name must not receive old settings.
			u.SetUID("replacement")
			_ = unstructured.SetNestedField(u.Object, true, "spec", "replacementMarker")
			if err := dyn.Tracker().Update(gvr, u, ns); err != nil {
				t.Fatal(err)
			}
			if err := eng.Resume(ctx, &restored); err == nil {
				t.Error("expected resume to refuse a recreated GitOps object")
			}
		})
	}
}
