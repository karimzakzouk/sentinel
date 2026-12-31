package kubernetes

import (
	"context"
	"log"
	"time"

	"github.com/karimzakzouk/sentinel/internal/policy"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

var sentinelPolicyGVR = schema.GroupVersionResource{
	Group:    "sentinel.io",
	Version:  "v1alpha1",
	Resource: "sentinelpolicies",
}

// StartPolicyWatcher watches SentinelPolicy CRs across the cluster (or a single namespace)
// and hot-reloads them into hot. Returns nil if the informer starts; logs and exits cleanly
// on context cancellation.
func StartPolicyWatcher(ctx context.Context, dyn dynamic.Interface, namespace string, hot *policy.HotEngine) error {
	if dyn == nil || hot == nil {
		return nil
	}
	var factory dynamicinformer.DynamicSharedInformerFactory
	if namespace != "" {
		factory = dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 2*time.Minute, namespace, nil)
	} else {
		factory = dynamicinformer.NewDynamicSharedInformerFactory(dyn, 2*time.Minute)
	}

	inf := factory.ForResource(sentinelPolicyGVR).Informer()
	applyObj := func(obj any) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		ps := parseSentinelPolicyCR(u)
		if err := hot.SetNamespacePolicy(u.GetNamespace(), &ps); err != nil {
			log.Printf("sentinelpolicy %s/%s invalid: %v", u.GetNamespace(), u.GetName(), err)
			return
		}
		log.Printf("sentinelpolicy reloaded: %s/%s (defaultMode=%s, rules=%d)", u.GetNamespace(), u.GetName(), ps.DefaultMode, len(ps.Rules))
	}
	deleteObj := func(obj any) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			if d, ok2 := obj.(cache.DeletedFinalStateUnknown); ok2 {
				u, _ = d.Obj.(*unstructured.Unstructured)
			}
		}
		if u == nil {
			return
		}
		if err := hot.SetNamespacePolicy(u.GetNamespace(), nil); err != nil {
			log.Printf("sentinelpolicy delete %s/%s error: %v", u.GetNamespace(), u.GetName(), err)
		}
	}

	_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    applyObj,
		UpdateFunc: func(_, newObj any) { applyObj(newObj) },
		DeleteFunc: deleteObj,
	})

	stopCh := make(chan struct{})
	factory.Start(stopCh)
	go func() {
		<-ctx.Done()
		close(stopCh)
	}()

	syncCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), inf.HasSynced) {
		log.Printf("sentinelpolicy CRD watcher cache sync timed out (CRD may not be installed); continuing with static policy")
	}
	return nil
}

func parseSentinelPolicyCR(u *unstructured.Unstructured) policy.PolicySet {
	var ps policy.PolicySet
	spec, _ := u.Object["spec"].(map[string]any)
	if spec == nil {
		return ps
	}
	if dm, ok := spec["defaultMode"].(string); ok {
		ps.DefaultMode = policy.Mode(dm)
	}
	if rawRules, ok := spec["rules"].([]any); ok {
		for _, item := range rawRules {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			r := policy.Rule{}
			if v, ok := m["name"].(string); ok {
				r.Name = v
			}
			if v, ok := m["when"].(string); ok {
				r.When = v
			}
			if v, ok := m["effect"].(string); ok {
				r.Effect = policy.Decision(v)
			}
			if v, ok := m["reason"].(string); ok {
				r.Reason = v
			}
			if r.Name != "" && r.When != "" && r.Effect != "" {
				ps.Rules = append(ps.Rules, r)
			}
		}
	}
	return ps
}
