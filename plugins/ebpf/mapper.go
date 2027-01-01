package ebpf

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
)

type cachedOwner struct {
	entityID  core.EntityID
	revHint   string
	expiresAt time.Time
}

// WorkloadMapper resolves OBI/OpenTelemetry Kubernetes metric labels to canonical Sentinel
// EntityIDs (k8s://<namespace>/<kind>/<name>) using direct labels first and Kubernetes
// Pod -> ReplicaSet -> Deployment/Rollout/StatefulSet/DaemonSet ownerReferences as fallback.
type WorkloadMapper struct {
	client    k8s.Interface
	excludeNS map[string]bool
	cacheTTL  time.Duration

	mu    sync.RWMutex
	cache map[string]cachedOwner
}

func NewWorkloadMapper(client k8s.Interface, excludeNamespaces []string) *WorkloadMapper {
	ex := make(map[string]bool, len(excludeNamespaces))
	for _, ns := range excludeNamespaces {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			ex[ns] = true
		}
	}
	return &WorkloadMapper{
		client:    client,
		excludeNS: ex,
		cacheTTL:  2 * time.Minute,
		cache:     make(map[string]cachedOwner),
	}
}

// Resolve maps metric+target_info labels to (entityID, namespace, revisionHint, ok).
func (m *WorkloadMapper) Resolve(ctx context.Context, labels map[string]string) (core.EntityID, string, string, bool) {
	ns := firstNonEmpty(labels["k8s_namespace_name"], labels["k8s_namespace"], labels["service_namespace"])
	if ns == "" || m.excludeNS[ns] {
		return "", "", "", false
	}

	revHint := firstNonEmpty(labels["k8s_replicaset_name"], labels["k8s_pod_uid"])

	// 1. Direct workload labels emitted by OBI Kubernetes metadata decoration.
	if dep := labels["k8s_deployment_name"]; dep != "" {
		return canonicalEntityID(ns, "deployment", dep), ns, revHint, true
	}
	if sts := labels["k8s_statefulset_name"]; sts != "" {
		return canonicalEntityID(ns, "statefulset", sts), ns, revHint, true
	}
	if ds := labels["k8s_daemonset_name"]; ds != "" {
		return canonicalEntityID(ns, "daemonset", ds), ns, revHint, true
	}

	// 2. Resolve Pod -> ownerReferences via Kubernetes API (cached).
	if podName := labels["k8s_pod_name"]; podName != "" {
		if eid, rHint, ok := m.resolvePodOwner(ctx, ns, podName); ok {
			if rHint != "" {
				revHint = rHint
			}
			return eid, ns, revHint, true
		}
	}

	// 3. Resolve ReplicaSet -> ownerReferences via Kubernetes API (cached).
	if rsName := labels["k8s_replicaset_name"]; rsName != "" {
		if eid, ok := m.resolveReplicaSetOwner(ctx, ns, rsName); ok {
			return eid, ns, rsName, true
		}
	}

	// 4. Fallback to k8s_owner_name (OBI populates this from Pod owner).
	if owner := labels["k8s_owner_name"]; owner != "" {
		return canonicalEntityID(ns, "deployment", owner), ns, revHint, true
	}

	return "", "", "", false
}

func (m *WorkloadMapper) resolvePodOwner(ctx context.Context, ns, podName string) (core.EntityID, string, bool) {
	key := "pod:" + ns + "/" + podName
	now := time.Now()
	m.mu.RLock()
	if c, ok := m.cache[key]; ok && now.Before(c.expiresAt) {
		m.mu.RUnlock()
		return c.entityID, c.revHint, c.entityID != ""
	}
	m.mu.RUnlock()

	if m.client == nil {
		return canonicalEntityID(ns, "pod", podName), "", true
	}

	pod, err := m.client.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", "", false
	}

	var eid core.EntityID
	revHint := pod.Labels["pod-template-hash"]
	if revHint == "" {
		revHint = pod.Labels["controller-revision-hash"]
	}

	for _, ref := range pod.OwnerReferences {
		switch ref.Kind {
		case "ReplicaSet":
			if revHint == "" {
				revHint = ref.Name
			}
			if rsOwner, ok := m.resolveReplicaSetOwner(ctx, ns, ref.Name); ok {
				eid = rsOwner
			} else {
				eid = canonicalEntityID(ns, "replicaset", ref.Name)
			}
		case "StatefulSet":
			eid = canonicalEntityID(ns, "statefulset", ref.Name)
		case "DaemonSet":
			eid = canonicalEntityID(ns, "daemonset", ref.Name)
		case "Rollout":
			eid = canonicalEntityID(ns, "rollout", ref.Name)
		case "Job":
			eid = canonicalEntityID(ns, "job", ref.Name)
		}
		if eid != "" {
			break
		}
	}
	if eid == "" {
		eid = canonicalEntityID(ns, "pod", podName)
	}

	m.mu.Lock()
	m.cache[key] = cachedOwner{entityID: eid, revHint: revHint, expiresAt: now.Add(m.cacheTTL)}
	m.mu.Unlock()
	return eid, revHint, true
}

func (m *WorkloadMapper) resolveReplicaSetOwner(ctx context.Context, ns, rsName string) (core.EntityID, bool) {
	key := "rs:" + ns + "/" + rsName
	now := time.Now()
	m.mu.RLock()
	if c, ok := m.cache[key]; ok && now.Before(c.expiresAt) {
		m.mu.RUnlock()
		return c.entityID, c.entityID != ""
	}
	m.mu.RUnlock()

	if m.client == nil {
		return "", false
	}
	rs, err := m.client.AppsV1().ReplicaSets(ns).Get(ctx, rsName, metav1.GetOptions{})
	if err != nil {
		return "", false
	}
	var eid core.EntityID
	for _, ref := range rs.OwnerReferences {
		kind := strings.ToLower(ref.Kind)
		if kind == "deployment" || kind == "rollout" {
			eid = canonicalEntityID(ns, kind, ref.Name)
			break
		}
	}
	if eid == "" {
		eid = canonicalEntityID(ns, "replicaset", rsName)
	}

	m.mu.Lock()
	m.cache[key] = cachedOwner{entityID: eid, revHint: rsName, expiresAt: now.Add(m.cacheTTL)}
	m.mu.Unlock()
	return eid, true
}

func canonicalEntityID(namespace, kind, name string) core.EntityID {
	return core.EntityID(fmt.Sprintf("k8s://%s/%s/%s", namespace, strings.ToLower(kind), name))
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
