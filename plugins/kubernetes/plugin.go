package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/logs"
	"github.com/karimzakzouk/sentinel/internal/redact"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

const (
	ActionDeploymentRollback = "k8s.deployment.rollback"
	ActionDeploymentScale    = "k8s.deployment.scale"
	ActionDeploymentRestart  = "k8s.deployment.restart"
)

// Plugin implements both SourcePlugin (informers + pods/log) and ActionPlugin
// (typed reversible rollback, scale, restart) for Kubernetes.
type crEntry struct {
	rev  int64
	name string
}

type Plugin struct {
	client      k8s.Interface
	namespace   string // "" watches all namespaces
	drain       *logs.Drain
	logBaseline *logs.BaselineTracker

	mu                      sync.Mutex
	secretHashes            map[string]map[string]string // ns/name -> key -> sha256
	cmHashes                map[string]map[string]string
	depImages               map[string]string // ns/name -> joined images
	depResources            map[string]string // ns/name -> serialized container resources
	depSpecHash             map[string]string // ns/name -> pod template env/config/annotations hash
	dynClient               dynamic.Interface
	discoveredKinds         map[string]bool
	depRevs                 map[string]string  // ns/name -> current deployment revision
	rsRevs                  map[string]string  // ns/name -> replicaset revision
	rsOwnerUID              map[string]string  // ns/rsName -> owner UID
	workloadRevByUID        map[string]string  // workload UID -> current revision
	crLatestRev             map[string]crEntry // ownerKey or UID -> latest ControllerRevision
	podRestarts             map[string]int32   // ns/pod/container -> last seen restart count
	crashWaitingReasons     map[string]bool    // optional config override for waiting reasons
	explicitWaitingReasons  bool               // true when user explicitly configured crashWaitingReasons
	crashIgnoreExitCodes    map[int32]bool     // config-driven exit codes to ignore (default [0])
	logErrorRegexes         []*regexp.Regexp   // optional cold-start/override error log patterns
	explicitLogErrorRegexes bool
	stopCh                  chan struct{}
}

func New(client k8s.Interface, namespace string) *Plugin {
	return &Plugin{
		client:           client,
		namespace:        namespace,
		drain:            logs.NewDrain(4, 0.5),
		logBaseline:      logs.NewBaselineTracker(3),
		secretHashes:     make(map[string]map[string]string),
		cmHashes:         make(map[string]map[string]string),
		depImages:        make(map[string]string),
		depResources:     make(map[string]string),
		depSpecHash:      make(map[string]string),
		discoveredKinds:  map[string]bool{"deployment": true, "statefulset": true, "daemonset": true},
		depRevs:          make(map[string]string),
		rsRevs:           make(map[string]string),
		rsOwnerUID:       make(map[string]string),
		workloadRevByUID: make(map[string]string),
		crLatestRev:      make(map[string]crEntry),
		podRestarts:      make(map[string]int32),
		crashWaitingReasons: map[string]bool{
			"CrashLoopBackOff": true,
			"ImagePullBackOff": true,
			"ErrImagePull":     true,
		},
		crashIgnoreExitCodes: map[int32]bool{0: true},
		logErrorRegexes:      []*regexp.Regexp{reLogErrorLine},
	}
}

// WithDetectionConfig overrides default crash waiting reasons, ignored exit codes,
// and log error patterns from config.DetectionConfig (keeping sensible defaults when empty).
func (p *Plugin) WithDetectionConfig(cfg config.DetectionConfig) *Plugin {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(cfg.CrashWaitingReasons) > 0 {
		m := make(map[string]bool, len(cfg.CrashWaitingReasons))
		for _, r := range cfg.CrashWaitingReasons {
			if s := strings.TrimSpace(r); s != "" {
				m[s] = true
			}
		}
		if len(m) > 0 {
			p.crashWaitingReasons = m
			p.explicitWaitingReasons = true
		}
	}
	if len(cfg.CrashIgnoreExitCodes) > 0 {
		m := make(map[int32]bool, len(cfg.CrashIgnoreExitCodes))
		for _, code := range cfg.CrashIgnoreExitCodes {
			m[int32(code)] = true
		}
		p.crashIgnoreExitCodes = m
	}
	if len(cfg.LogErrorPatterns) > 0 {
		var compiled []*regexp.Regexp
		for _, pat := range cfg.LogErrorPatterns {
			if re, err := regexp.Compile(pat); err == nil {
				compiled = append(compiled, re)
			}
		}
		if len(compiled) > 0 {
			p.logErrorRegexes = compiled
			p.explicitLogErrorRegexes = true
		}
	}
	return p
}

func (p *Plugin) Info() plugin.PluginInfo {
	return plugin.PluginInfo{
		Name:         "kubernetes",
		Version:      "3.0.0",
		Capabilities: []string{"source", "action", "check"},
	}
}

func (p *Plugin) Health(ctx context.Context) error {
	_, err := p.client.Discovery().ServerVersion()
	return err
}

func (p *Plugin) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopCh != nil {
		select {
		case <-p.stopCh:
		default:
			close(p.stopCh)
		}
	}
	return nil
}

// EntityID builds a canonical Sentinel EntityID for a Kubernetes object.
func EntityID(namespace, kind, name string) core.EntityID {
	return core.EntityID(fmt.Sprintf("k8s://%s/%s/%s", namespace, strings.ToLower(kind), name))
}

// ParseEntityID parses "k8s://<namespace>/<kind>/<name>".
func ParseEntityID(id core.EntityID) (namespace, kind, name string, err error) {
	s := strings.TrimPrefix(string(id), "k8s://")
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("invalid k8s entity id %q", id)
	}
	return parts[0], parts[1], parts[2], nil
}

// Start runs client-go SharedInformers and streams Entities, Relations, Changes, and Signals to sink.
func (p *Plugin) Start(ctx context.Context, sink plugin.EventSink) error {
	var opts []informers.SharedInformerOption
	if p.namespace != "" {
		opts = append(opts, informers.WithNamespace(p.namespace))
	}
	factory := informers.NewSharedInformerFactoryWithOptions(p.client, 5*time.Minute, opts...)

	p.discoverWorkloadKinds()

	depInf := factory.Apps().V1().Deployments().Informer()
	stsInf := factory.Apps().V1().StatefulSets().Informer()
	dsInf := factory.Apps().V1().DaemonSets().Informer()
	crInf := factory.Apps().V1().ControllerRevisions().Informer()
	rsInf := factory.Apps().V1().ReplicaSets().Informer()
	podInf := factory.Core().V1().Pods().Informer()
	cmInf := factory.Core().V1().ConfigMaps().Informer()
	secInf := factory.Core().V1().Secrets().Informer()
	svcInf := factory.Core().V1().Services().Informer()
	evInf := factory.Core().V1().Events().Informer()

	_, _ = depInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleDeployment(ctx, sink, obj.(*appsv1.Deployment), false) },
		UpdateFunc: func(_, newObj any) { p.handleDeployment(ctx, sink, newObj.(*appsv1.Deployment), true) },
		DeleteFunc: func(obj any) {
			if d, ok := obj.(*appsv1.Deployment); ok {
				_ = sink.DeleteEntity(ctx, EntityID(d.Namespace, "deployment", d.Name))
			}
		},
	})
	_, _ = stsInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleStatefulSet(ctx, sink, obj.(*appsv1.StatefulSet), false) },
		UpdateFunc: func(_, newObj any) { p.handleStatefulSet(ctx, sink, newObj.(*appsv1.StatefulSet), true) },
		DeleteFunc: func(obj any) {
			if sts, ok := obj.(*appsv1.StatefulSet); ok {
				_ = sink.DeleteEntity(ctx, EntityID(sts.Namespace, "statefulset", sts.Name))
			}
		},
	})
	_, _ = dsInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleDaemonSet(ctx, sink, obj.(*appsv1.DaemonSet), false) },
		UpdateFunc: func(_, newObj any) { p.handleDaemonSet(ctx, sink, newObj.(*appsv1.DaemonSet), true) },
		DeleteFunc: func(obj any) {
			if ds, ok := obj.(*appsv1.DaemonSet); ok {
				_ = sink.DeleteEntity(ctx, EntityID(ds.Namespace, "daemonset", ds.Name))
			}
		},
	})
	_, _ = crInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleControllerRevision(ctx, obj.(*appsv1.ControllerRevision)) },
		UpdateFunc: func(_, newObj any) { p.handleControllerRevision(ctx, newObj.(*appsv1.ControllerRevision)) },
	})
	_, _ = rsInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleReplicaSet(ctx, sink, obj.(*appsv1.ReplicaSet)) },
		UpdateFunc: func(_, newObj any) { p.handleReplicaSet(ctx, sink, newObj.(*appsv1.ReplicaSet)) },
	})
	_, _ = podInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handlePod(ctx, sink, obj.(*corev1.Pod)) },
		UpdateFunc: func(_, newObj any) { p.handlePod(ctx, sink, newObj.(*corev1.Pod)) },
		DeleteFunc: func(obj any) {
			if pod, ok := obj.(*corev1.Pod); ok {
				_ = sink.DeleteEntity(ctx, EntityID(pod.Namespace, "pod", pod.Name))
			}
		},
	})
	_, _ = cmInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleConfigMap(ctx, sink, obj.(*corev1.ConfigMap), false) },
		UpdateFunc: func(_, newObj any) { p.handleConfigMap(ctx, sink, newObj.(*corev1.ConfigMap), true) },
	})
	_, _ = secInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleSecret(ctx, sink, obj.(*corev1.Secret), false) },
		UpdateFunc: func(_, newObj any) { p.handleSecret(ctx, sink, newObj.(*corev1.Secret), true) },
	})
	_, _ = svcInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { p.handleService(ctx, sink, obj.(*corev1.Service)) },
		UpdateFunc: func(_, newObj any) { p.handleService(ctx, sink, newObj.(*corev1.Service)) },
	})
	_, _ = evInf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { p.handleEvent(ctx, sink, obj.(*corev1.Event)) },
	})

	stopCh := make(chan struct{})
	p.mu.Lock()
	p.stopCh = stopCh
	p.mu.Unlock()

	factory.Start(stopCh)
	if !cache.WaitForCacheSync(ctx.Done(),
		depInf.HasSynced, stsInf.HasSynced, dsInf.HasSynced, crInf.HasSynced,
		rsInf.HasSynced, podInf.HasSynced,
		cmInf.HasSynced, secInf.HasSynced, svcInf.HasSynced, evInf.HasSynced,
	) {
		return fmt.Errorf("kubernetes informer cache sync failed")
	}

	go func() {
		<-ctx.Done()
		_ = p.Close()
	}()
	return nil
}

func (p *Plugin) handleDeployment(ctx context.Context, sink plugin.EventSink, d *appsv1.Deployment, isUpdate bool) {
	id := EntityID(d.Namespace, "deployment", d.Name)
	var images []string
	for _, c := range d.Spec.Template.Spec.Containers {
		images = append(images, c.Image)
	}
	imgKey := strings.Join(images, ",")
	rev := d.Annotations["deployment.kubernetes.io/revision"]
	replicas := int32(1)
	if d.Spec.Replicas != nil {
		replicas = *d.Spec.Replicas
	}

	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:          id,
		Kind:        "deployment",
		Name:        d.Name,
		Scope:       d.Namespace,
		Provider:    "kubernetes",
		Labels:      d.Labels,
		Annotations: mergeWorkloadAnnotations(d.Annotations, d.Spec.Template.Annotations),
		Attributes: map[string]any{
			"images":         images,
			"revision":       rev,
			"replicas":       replicas,
			"ready_replicas": d.Status.ReadyReplicas,
			"uid":            string(d.UID),
		},
		ObservedAt: time.Now().UTC(),
	})
	p.emitOwnerRelations(ctx, sink, d.Namespace, id, d.OwnerReferences)

	p.emitConfigRelations(ctx, sink, d.Namespace, id, d.Spec.Template.Spec)

	resKey := deploymentResourcesKey(d.Spec.Template.Spec.Containers)
	specKey := deploymentSpecKey(d.Spec.Template)

	key := d.Namespace + "/" + d.Name
	p.mu.Lock()
	prevImg, had := p.depImages[key]
	prevRes := p.depResources[key]
	prevSpec := p.depSpecHash[key]
	p.depImages[key] = imgKey
	p.depResources[key] = resKey
	p.depSpecHash[key] = specKey
	if rev != "" {
		p.depRevs[key] = rev
		if d.UID != "" {
			p.workloadRevByUID[string(d.UID)] = rev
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
				Summary:    fmt.Sprintf("deployment %s/%s image changed: %s -> %s", d.Namespace, d.Name, prevImg, imgKey),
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
				Summary:    fmt.Sprintf("deployment %s/%s resources changed: %s -> %s", d.Namespace, d.Name, prevRes, resKey),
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
				Summary:    fmt.Sprintf("deployment %s/%s pod template config/annotations changed (rev %s)", d.Namespace, d.Name, rev),
				Before:     map[string]any{"spec_hash": prevSpec},
				After:      map[string]any{"spec_hash": specKey},
				Revision:   rev,
				OccurredAt: now,
			})
		}
	}
}

func (p *Plugin) handleReplicaSet(ctx context.Context, sink plugin.EventSink, rs *appsv1.ReplicaSet) {
	id := EntityID(rs.Namespace, "replicaset", rs.Name)
	p.mu.Lock()
	if rev := rs.Annotations["deployment.kubernetes.io/revision"]; rev != "" {
		p.rsRevs[rs.Namespace+"/"+rs.Name] = rev
	} else if rev := rs.Annotations["rollout.argoproj.io/revision"]; rev != "" {
		p.rsRevs[rs.Namespace+"/"+rs.Name] = rev
	}
	for _, ref := range rs.OwnerReferences {
		if ref.UID != "" {
			p.rsOwnerUID[rs.Namespace+"/"+rs.Name] = string(ref.UID)
			break
		}
	}
	p.mu.Unlock()
	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:          id,
		Kind:        "replicaset",
		Name:        rs.Name,
		Scope:       rs.Namespace,
		Provider:    "kubernetes",
		Labels:      rs.Labels,
		Annotations: rs.Annotations,
		Attributes: map[string]any{
			"revision":       rs.Annotations["deployment.kubernetes.io/revision"],
			"ready_replicas": rs.Status.ReadyReplicas,
		},
		ObservedAt: time.Now().UTC(),
	})
	p.emitOwnerRelations(ctx, sink, rs.Namespace, id, rs.OwnerReferences)
}

func (p *Plugin) handlePod(ctx context.Context, sink plugin.EventSink, pod *corev1.Pod) {
	id := EntityID(pod.Namespace, "pod", pod.Name)
	var restarts int32
	for _, cs := range pod.Status.ContainerStatuses {
		restarts += cs.RestartCount
	}
	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:          id,
		Kind:        "pod",
		Name:        pod.Name,
		Scope:       pod.Namespace,
		Provider:    "kubernetes",
		Labels:      pod.Labels,
		Annotations: pod.Annotations,
		Attributes: map[string]any{
			"phase":    string(pod.Status.Phase),
			"restarts": restarts,
			"pod_ip":   pod.Status.PodIP,
		},
		ObservedAt: time.Now().UTC(),
	})
	p.emitOwnerRelations(ctx, sink, pod.Namespace, id, pod.OwnerReferences)

	now := time.Now().UTC()
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting != nil && pod.DeletionTimestamp == nil {
			reason := cs.State.Waiting.Reason
			p.mu.Lock()
			isCrashReason := isAbnormalWaitingReason(reason, p.explicitWaitingReasons, p.crashWaitingReasons)
			p.mu.Unlock()
			if isCrashReason {
				_ = sink.EmitSignal(ctx, core.Signal{
					ID:       uuid.NewString(),
					EntityID: id,
					Kind:     core.SignalHardFailure,
					Name:     reason,
					Severity: core.SeverityCritical,
					Value:    float64(cs.RestartCount),
					Message:  redact.Text(cs.State.Waiting.Message),
					Labels: func() map[string]string {
						l := map[string]string{"container": cs.Name, "namespace": pod.Namespace}
						if p.isPodNewRevision(pod) {
							l["new_revision"] = "true"
						}
						return l
					}(),
					ObservedAt: now,
				})
			}
		}
		oomTerm := cs.LastTerminationState.Terminated
		if oomTerm == nil || oomTerm.Reason != "OOMKilled" {
			oomTerm = cs.State.Terminated
		}
		if oomTerm != nil && oomTerm.Reason == "OOMKilled" {
			labels := map[string]string{"container": cs.Name, "namespace": pod.Namespace}
			if p.isPodNewRevision(pod) {
				labels["new_revision"] = "true"
			}
			_ = sink.EmitSignal(ctx, core.Signal{
				ID:         uuid.NewString(),
				EntityID:   id,
				Kind:       core.SignalHardFailure,
				Name:       "OOMKilled",
				Severity:   core.SeverityCritical,
				Value:      float64(max(cs.RestartCount, 1)),
				Message:    fmt.Sprintf("container %s OOMKilled (exit %d)", cs.Name, oomTerm.ExitCode),
				Labels:     labels,
				ObservedAt: now,
			})
		}

		// Detect non-OOM container crashes / unexpected terminations (segfault, liveness kill, fatal abort).
		rKey := pod.Namespace + "/" + pod.Name + "/" + cs.Name
		p.mu.Lock()
		prevRestarts := p.podRestarts[rKey]
		if cs.RestartCount > prevRestarts {
			p.podRestarts[rKey] = cs.RestartCount
		}
		p.mu.Unlock()
		lastTerm := cs.LastTerminationState.Terminated
		if lastTerm == nil {
			lastTerm = cs.State.Terminated
		}
		p.mu.Lock()
		ignoredExit := lastTerm != nil && p.crashIgnoreExitCodes[lastTerm.ExitCode]
		p.mu.Unlock()
		// Ignore graceful rollout/termination shutdown exits (SIGTERM 143 / SIGKILL 137 / 0) on deleting pods.
		isRolloutShutdown := pod.DeletionTimestamp != nil && lastTerm != nil && lastTerm.Reason != "OOMKilled" &&
			(lastTerm.ExitCode == 0 || lastTerm.ExitCode == 143 || lastTerm.ExitCode == 137)
		if cs.RestartCount > prevRestarts && lastTerm != nil && !ignoredExit && !isRolloutShutdown && lastTerm.Reason != "OOMKilled" {
			labels := map[string]string{"container": cs.Name, "namespace": pod.Namespace}
			if p.isPodNewRevision(pod) {
				labels["new_revision"] = "true"
			}
			_ = sink.EmitSignal(ctx, core.Signal{
				ID:         uuid.NewString(),
				EntityID:   id,
				Kind:       core.SignalHardFailure,
				Name:       "ContainerCrash",
				Severity:   core.SeverityCritical,
				Value:      float64(cs.RestartCount),
				Message:    fmt.Sprintf("container %s terminated (reason=%s exit=%d restarts=%d)", cs.Name, lastTerm.Reason, lastTerm.ExitCode, cs.RestartCount),
				Labels:     labels,
				ObservedAt: now,
			})
		}
	}
}

func (p *Plugin) handleConfigMap(ctx context.Context, sink plugin.EventSink, cm *corev1.ConfigMap, isUpdate bool) {
	id := EntityID(cm.Namespace, "configmap", cm.Name)
	raw := make(map[string][]byte, len(cm.Data))
	for k, v := range cm.Data {
		raw[k] = []byte(v)
	}
	hashes := redact.HashMap(raw)
	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:         id,
		Kind:       "configmap",
		Name:       cm.Name,
		Scope:      cm.Namespace,
		Provider:   "kubernetes",
		Labels:     cm.Labels,
		Attributes: map[string]any{"data_hashes": hashes},
		ObservedAt: time.Now().UTC(),
	})

	key := cm.Namespace + "/" + cm.Name
	p.mu.Lock()
	prev, had := p.cmHashes[key]
	p.cmHashes[key] = hashes
	p.mu.Unlock()

	if isUpdate && had && !equalStringMaps(prev, hashes) {
		_ = sink.RecordChange(ctx, core.Change{
			ID:         uuid.NewString(),
			EntityID:   id,
			Kind:       "config_hash",
			Summary:    fmt.Sprintf("configmap %s/%s changed", cm.Namespace, cm.Name),
			Before:     map[string]any{"hashes": prev},
			After:      map[string]any{"hashes": hashes},
			OccurredAt: time.Now().UTC(),
		})
	}
}

// handleSecret hashes Secret values immediately via SHA-256 and NEVER stores raw secret bytes.
func (p *Plugin) handleSecret(ctx context.Context, sink plugin.EventSink, sec *corev1.Secret, isUpdate bool) {
	id := EntityID(sec.Namespace, "secret", sec.Name)
	hashes := redact.HashMap(sec.Data)
	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:         id,
		Kind:       "secret",
		Name:       sec.Name,
		Scope:      sec.Namespace,
		Provider:   "kubernetes",
		Labels:     sec.Labels,
		Attributes: map[string]any{"data_hashes": hashes}, // hashes only, never values
		ObservedAt: time.Now().UTC(),
	})

	key := sec.Namespace + "/" + sec.Name
	p.mu.Lock()
	prev, had := p.secretHashes[key]
	p.secretHashes[key] = hashes
	p.mu.Unlock()

	if isUpdate && had && !equalStringMaps(prev, hashes) {
		_ = sink.RecordChange(ctx, core.Change{
			ID:         uuid.NewString(),
			EntityID:   id,
			Kind:       "secret_hash",
			Summary:    fmt.Sprintf("secret %s/%s data hash changed", sec.Namespace, sec.Name),
			Before:     map[string]any{"hashes": prev},
			After:      map[string]any{"hashes": hashes},
			OccurredAt: time.Now().UTC(),
		})
	}
}

func (p *Plugin) handleService(ctx context.Context, sink plugin.EventSink, svc *corev1.Service) {
	id := EntityID(svc.Namespace, "service", svc.Name)
	_ = sink.UpsertEntity(ctx, core.Entity{
		ID:       id,
		Kind:     "service",
		Name:     svc.Name,
		Scope:    svc.Namespace,
		Provider: "kubernetes",
		Labels:   svc.Labels,
		Attributes: map[string]any{
			"selector":   svc.Spec.Selector,
			"cluster_ip": svc.Spec.ClusterIP,
		},
		ObservedAt: time.Now().UTC(),
	})
}

func (p *Plugin) handleEvent(ctx context.Context, sink plugin.EventSink, ev *corev1.Event) {
	if ev.Type != corev1.EventTypeWarning {
		return
	}
	target := EntityID(ev.InvolvedObject.Namespace, ev.InvolvedObject.Kind, ev.InvolvedObject.Name)
	_ = sink.EmitSignal(ctx, core.Signal{
		ID:         uuid.NewString(),
		EntityID:   target,
		Kind:       core.SignalAlertWebhook,
		Name:       ev.Reason,
		Severity:   core.SeverityWarning,
		Value:      float64(max(ev.Count, 1)),
		Message:    redact.Text(ev.Message),
		ObservedAt: time.Now().UTC(),
	})
}

func (p *Plugin) emitOwnerRelations(ctx context.Context, sink plugin.EventSink, ns string, child core.EntityID, refs []metav1.OwnerReference) {
	for _, ref := range refs {
		ownerID := EntityID(ns, ref.Kind, ref.Name)
		_ = sink.UpsertRelation(ctx, core.Relation{From: ownerID, To: child, Kind: "owns"})
	}
}

// ReadPodLogs fetches pod logs via Kubernetes pods/log API, redacts secrets, and mines Drain templates.
func (p *Plugin) ReadPodLogs(ctx context.Context, namespace, pod, container string, tailLines int64) (string, []logs.TemplateResult, error) {
	opts := &corev1.PodLogOptions{Container: container}
	if tailLines > 0 {
		opts.TailLines = &tailLines
	}
	stream, err := p.client.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = stream.Close() }()
	b, err := io.ReadAll(io.LimitReader(stream, 1<<20))
	if err != nil {
		return "", nil, err
	}
	clean := redact.Text(string(b))
	var templates []logs.TemplateResult
	for _, line := range strings.Split(clean, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		templates = append(templates, p.drain.Add(line))
	}
	return clean, templates, nil
}

// --- ActionPlugin implementation ---

func (p *Plugin) Actions() []core.ActionSpec {
	return []core.ActionSpec{
		{
			ID:           ActionWorkloadRollback,
			Plugin:       "kubernetes",
			Description:  "Roll back any Kubernetes workload (Deployment, StatefulSet, DaemonSet, or Argo Rollout) to its previous revision",
			RiskTier:     core.RiskReversibleLow,
			SupportsUndo: true,
		},
		{
			ID:             ActionWorkloadScale,
			Plugin:         "kubernetes",
			Description:    "Scale a Kubernetes workload (Deployment or StatefulSet) to a target replica count",
			RiskTier:       core.RiskReversibleLow,
			RequiredParams: []string{"replicas"},
			SupportsUndo:   true,
		},
		{
			ID:           ActionWorkloadRestart,
			Plugin:       "kubernetes",
			Description:  "Trigger a rolling restart of a Kubernetes workload",
			RiskTier:     core.RiskReversibleLow,
			SupportsUndo: false,
		},
		{
			ID:           ActionDeploymentRollback,
			Plugin:       "kubernetes",
			Description:  "Roll back a Kubernetes Deployment to its previous ReplicaSet revision",
			RiskTier:     core.RiskReversibleLow,
			SupportsUndo: true,
		},
		{
			ID:             ActionDeploymentScale,
			Plugin:         "kubernetes",
			Description:    "Scale a Kubernetes Deployment to a target replica count",
			RiskTier:       core.RiskReversibleLow,
			RequiredParams: []string{"replicas"},
			SupportsUndo:   true,
		},
		{
			ID:           ActionDeploymentRestart,
			Plugin:       "kubernetes",
			Description:  "Trigger a rolling restart of a Kubernetes Deployment",
			RiskTier:     core.RiskReversibleLow,
			SupportsUndo: false,
		},
	}
}

func (p *Plugin) Preview(ctx context.Context, req core.ActionRequest) (core.ActionPreview, error) {
	ns, kind, name, err := ParseEntityID(req.TargetEntity)
	if err != nil || !isWorkloadKind(kind) {
		return core.ActionPreview{Allowed: false, Summary: "target must be a supported k8s workload"}, err
	}
	if kind != "deployment" {
		return p.previewWorkload(ctx, req, ns, kind, name)
	}
	dep, err := p.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return core.ActionPreview{}, err
	}
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = *dep.Spec.Replicas
	}

	switch req.ActionID {
	case ActionDeploymentRollback, ActionWorkloadRollback:
		prevRS, err := p.findPreviousReplicaSet(ctx, dep)
		if err != nil {
			return core.ActionPreview{Allowed: false, Summary: err.Error(), BlastRadius: int(replicas)}, nil
		}
		return core.ActionPreview{
			Allowed:     true,
			Summary:     fmt.Sprintf("rollback %s/%s from rev %s to rev %s", ns, name, dep.Annotations["deployment.kubernetes.io/revision"], prevRS.Annotations["deployment.kubernetes.io/revision"]),
			BlastRadius: int(replicas),
			Diff: map[string]any{
				"from_revision": dep.Annotations["deployment.kubernetes.io/revision"],
				"to_revision":   prevRS.Annotations["deployment.kubernetes.io/revision"],
			},
		}, nil
	case ActionDeploymentScale, ActionWorkloadScale:
		target, err := intParam(req.Params, "replicas")
		if err != nil {
			return core.ActionPreview{Allowed: false, Summary: err.Error()}, nil
		}
		return core.ActionPreview{
			Allowed:     target >= 0,
			Summary:     fmt.Sprintf("scale %s/%s from %d to %d replicas", ns, name, replicas, target),
			BlastRadius: int(max(replicas, int32(target))),
			Diff:        map[string]any{"from_replicas": replicas, "to_replicas": target},
		}, nil
	case ActionDeploymentRestart, ActionWorkloadRestart:
		return core.ActionPreview{
			Allowed:     true,
			Summary:     fmt.Sprintf("rolling restart %s/%s (%d replicas)", ns, name, replicas),
			BlastRadius: int(replicas),
		}, nil
	default:
		return core.ActionPreview{}, fmt.Errorf("unknown action %q", req.ActionID)
	}
}

func (p *Plugin) Execute(ctx context.Context, req core.ActionRequest) (core.ActionResult, error) {
	ns, kind, name, err := ParseEntityID(req.TargetEntity)
	if err != nil || !isWorkloadKind(kind) {
		return core.ActionResult{}, fmt.Errorf("invalid workload entity %q", req.TargetEntity)
	}
	if kind != "deployment" {
		return p.executeWorkload(ctx, req, ns, kind, name)
	}
	dep, err := p.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return core.ActionResult{}, err
	}

	now := time.Now().UTC()
	switch req.ActionID {
	case ActionDeploymentRollback, ActionWorkloadRollback:
		prevRS, err := p.findPreviousReplicaSet(ctx, dep)
		if err != nil {
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: false, Error: err.Error(), ExecutedAt: now}, err
		}
		oldTplBytes, _ := json.Marshal(dep.Spec.Template)
		dep.Spec.Template = *prevRS.Spec.Template.DeepCopy()
		delete(dep.Spec.Template.Labels, "pod-template-hash")
		if _, err := p.client.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: false, Error: err.Error(), ExecutedAt: now}, err
		}
		return core.ActionResult{
			IdempotencyKey: req.IdempotencyKey,
			Succeeded:      true,
			Summary:        fmt.Sprintf("rolled back %s/%s to ReplicaSet %s (rev %s)", ns, name, prevRS.Name, prevRS.Annotations["deployment.kubernetes.io/revision"]),
			UndoToken:      map[string]any{"previous_template_json": string(oldTplBytes)},
			ExecutedAt:     now,
		}, nil

	case ActionDeploymentScale, ActionWorkloadScale:
		target, err := intParam(req.Params, "replicas")
		if err != nil {
			return core.ActionResult{}, err
		}
		prev := int32(1)
		if dep.Spec.Replicas != nil {
			prev = *dep.Spec.Replicas
		}
		r := int32(target)
		dep.Spec.Replicas = &r
		if _, err := p.client.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: false, Error: err.Error(), ExecutedAt: now}, err
		}
		return core.ActionResult{
			IdempotencyKey: req.IdempotencyKey,
			Succeeded:      true,
			Summary:        fmt.Sprintf("scaled %s/%s from %d to %d replicas", ns, name, prev, target),
			UndoToken:      map[string]any{"previous_replicas": int(prev)},
			ExecutedAt:     now,
		}, nil

	case ActionDeploymentRestart, ActionWorkloadRestart:
		if dep.Spec.Template.Annotations == nil {
			dep.Spec.Template.Annotations = make(map[string]string)
		}
		dep.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = now.Format(time.RFC3339)
		if _, err := p.client.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return core.ActionResult{IdempotencyKey: req.IdempotencyKey, Succeeded: false, Error: err.Error(), ExecutedAt: now}, err
		}
		return core.ActionResult{
			IdempotencyKey: req.IdempotencyKey,
			Succeeded:      true,
			Summary:        fmt.Sprintf("restarted %s/%s", ns, name),
			ExecutedAt:     now,
		}, nil
	default:
		return core.ActionResult{}, fmt.Errorf("unknown action %q", req.ActionID)
	}
}

func (p *Plugin) Verify(ctx context.Context, req core.ActionRequest, _ core.ActionResult) (core.CheckResult, error) {
	return p.RunCheck(ctx, core.Entity{ID: req.TargetEntity}, nil)
}

func (p *Plugin) Undo(ctx context.Context, req core.ActionRequest, res core.ActionResult) (core.ActionResult, error) {
	ns, kind, name, err := ParseEntityID(req.TargetEntity)
	if err != nil {
		return core.ActionResult{}, err
	}
	if kind != "deployment" {
		return p.undoWorkload(ctx, req, res, ns, kind, name)
	}
	dep, err := p.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return core.ActionResult{}, err
	}
	now := time.Now().UTC()
	switch req.ActionID {
	case ActionDeploymentRollback, ActionWorkloadRollback:
		raw, _ := res.UndoToken["previous_template_json"].(string)
		if raw == "" {
			return core.ActionResult{}, fmt.Errorf("missing previous_template_json in undo token")
		}
		var tpl corev1.PodTemplateSpec
		if err := json.Unmarshal([]byte(raw), &tpl); err != nil {
			return core.ActionResult{}, err
		}
		dep.Spec.Template = tpl
		if _, err := p.client.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return core.ActionResult{}, err
		}
		return core.ActionResult{
			IdempotencyKey: req.IdempotencyKey + ":undo",
			Succeeded:      true,
			Summary:        fmt.Sprintf("undid rollback on %s/%s", ns, name),
			ExecutedAt:     now,
		}, nil
	case ActionDeploymentScale, ActionWorkloadScale:
		prev, err := intParam(res.UndoToken, "previous_replicas")
		if err != nil {
			return core.ActionResult{}, err
		}
		r := int32(prev)
		dep.Spec.Replicas = &r
		if _, err := p.client.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
			return core.ActionResult{}, err
		}
		return core.ActionResult{
			IdempotencyKey: req.IdempotencyKey + ":undo",
			Succeeded:      true,
			Summary:        fmt.Sprintf("restored %s/%s to %d replicas", ns, name, prev),
			ExecutedAt:     now,
		}, nil
	default:
		return core.ActionResult{}, fmt.Errorf("action %q does not support undo", req.ActionID)
	}
}

// --- CheckPlugin implementation (Readiness gate) ---

func (p *Plugin) CheckKinds() []core.CheckKind {
	return []core.CheckKind{core.CheckReadiness}
}

func (p *Plugin) RunCheck(ctx context.Context, entity core.Entity, _ map[string]any) (core.CheckResult, error) {
	ns, kind, name, err := ParseEntityID(entity.ID)
	if err != nil || !isWorkloadKind(kind) {
		return core.CheckResult{EntityID: entity.ID, Kind: core.CheckReadiness, Passed: false, Detail: "unsupported entity", CheckedAt: time.Now().UTC()}, nil
	}
	if kind == "statefulset" {
		sts, err := p.client.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return core.CheckResult{}, err
		}
		desired := int32(1)
		if sts.Spec.Replicas != nil {
			desired = *sts.Spec.Replicas
		}
		passed := desired > 0 && sts.Status.ReadyReplicas >= desired
		return core.CheckResult{CheckID: "k8s.readiness", EntityID: entity.ID, Kind: core.CheckReadiness, Passed: passed, Value: float64(sts.Status.ReadyReplicas), Baseline: float64(desired), SampleSize: int(desired), Detail: fmt.Sprintf("ready=%d desired=%d", sts.Status.ReadyReplicas, desired), CheckedAt: time.Now().UTC()}, nil
	}
	if kind == "daemonset" {
		ds, err := p.client.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return core.CheckResult{}, err
		}
		desired := ds.Status.DesiredNumberScheduled
		passed := desired > 0 && ds.Status.NumberReady >= desired
		return core.CheckResult{CheckID: "k8s.readiness", EntityID: entity.ID, Kind: core.CheckReadiness, Passed: passed, Value: float64(ds.Status.NumberReady), Baseline: float64(desired), SampleSize: int(desired), Detail: fmt.Sprintf("ready=%d desired=%d", ds.Status.NumberReady, desired), CheckedAt: time.Now().UTC()}, nil
	}
	dep, err := p.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return core.CheckResult{}, err
	}
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	passed := desired > 0 && dep.Status.ReadyReplicas >= desired
	return core.CheckResult{
		CheckID:    "k8s.readiness",
		EntityID:   entity.ID,
		Kind:       core.CheckReadiness,
		Passed:     passed,
		Value:      float64(dep.Status.ReadyReplicas),
		Baseline:   float64(desired),
		SampleSize: int(desired),
		Detail:     fmt.Sprintf("ready=%d desired=%d", dep.Status.ReadyReplicas, desired),
		CheckedAt:  time.Now().UTC(),
	}, nil
}

func (p *Plugin) findPreviousReplicaSet(ctx context.Context, dep *appsv1.Deployment) (*appsv1.ReplicaSet, error) {
	list, err := p.client.AppsV1().ReplicaSets(dep.Namespace).List(ctx, metav1.ListOptions{})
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
		if !isOwnedByRef(rs.OwnerReferences, dep.UID, "Deployment", dep.Name) {
			continue
		}
		rev, _ := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
		owned = append(owned, revRS{rev: rev, rs: rs})
	}
	sort.Slice(owned, func(i, j int) bool { return owned[i].rev > owned[j].rev })
	if len(owned) < 2 {
		return nil, fmt.Errorf("deployment %s/%s has no previous ReplicaSet to roll back to", dep.Namespace, dep.Name)
	}
	return owned[1].rs, nil
}

func isOwnedBy(refs []metav1.OwnerReference, ownerName string) bool {
	for _, r := range refs {
		if r.Name == ownerName {
			return true
		}
	}
	return false
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func intParam(m map[string]any, key string) (int, error) {
	v, ok := m[key]
	if !ok {
		return 0, fmt.Errorf("missing param %q", key)
	}
	switch n := v.(type) {
	case int:
		return n, nil
	case int32:
		return int(n), nil
	case int64:
		return int(n), nil
	case float64:
		return int(n), nil
	default:
		return 0, fmt.Errorf("param %q must be an integer", key)
	}
}

func (p *Plugin) emitConfigRelations(ctx context.Context, sink plugin.EventSink, ns string, depID core.EntityID, spec corev1.PodSpec) {
	seen := map[core.EntityID]bool{}
	link := func(kind, name string) {
		if name == "" {
			return
		}
		target := EntityID(ns, kind, name)
		if seen[target] {
			return
		}
		seen[target] = true
		_ = sink.UpsertRelation(ctx, core.Relation{From: depID, To: target, Kind: "uses_config"})
	}
	for _, c := range spec.Containers {
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef != nil {
				link("configmap", ef.ConfigMapRef.Name)
			}
			if ef.SecretRef != nil {
				link("secret", ef.SecretRef.Name)
			}
		}
		for _, e := range c.Env {
			if e.ValueFrom != nil {
				if e.ValueFrom.ConfigMapKeyRef != nil {
					link("configmap", e.ValueFrom.ConfigMapKeyRef.Name)
				}
				if e.ValueFrom.SecretKeyRef != nil {
					link("secret", e.ValueFrom.SecretKeyRef.Name)
				}
			}
		}
	}
	for _, v := range spec.Volumes {
		if v.ConfigMap != nil {
			link("configmap", v.ConfigMap.Name)
		}
		if v.Secret != nil {
			link("secret", v.Secret.SecretName)
		}
	}
}

func (p *Plugin) isPodNewRevision(pod *corev1.Pod) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ref := range pod.OwnerReferences {
		switch strings.ToLower(ref.Kind) {
		case "replicaset":
			rsKey := pod.Namespace + "/" + ref.Name
			rsRev := p.rsRevs[rsKey]
			if rsRev == "" {
				return false
			}
			if ownerUID := p.rsOwnerUID[rsKey]; ownerUID != "" {
				if curRev := p.workloadRevByUID[ownerUID]; curRev != "" {
					return rsRev == curRev
				}
			}
			// Fallback when UID is absent (e.g. synthetic unit tests).
			for k, depRev := range p.depRevs {
				if strings.HasPrefix(k, pod.Namespace+"/") {
					depName := strings.TrimPrefix(k, pod.Namespace+"/")
					if strings.HasPrefix(ref.Name, depName+"-") && depRev == rsRev {
						return true
					}
				}
			}
			return false
		case "statefulset", "daemonset":
			podRev := pod.Labels["controller-revision-hash"]
			if podRev == "" {
				return false
			}
			if ref.UID != "" {
				if cur, ok := p.crLatestRev[string(ref.UID)]; ok && cur.name != "" {
					return podRev == cur.name
				}
				if curRev := p.workloadRevByUID[string(ref.UID)]; curRev != "" {
					return podRev == curRev
				}
			}
			ownerKey := strings.ToLower(ref.Kind) + ":" + pod.Namespace + "/" + ref.Name
			if cur, ok := p.crLatestRev[ownerKey]; ok && cur.name != "" {
				return podRev == cur.name
			}
			if curRev := p.depRevs[ownerKey]; curRev != "" {
				return podRev == curRev
			}
			return false
		}
	}
	return false
}

func deploymentResourcesKey(containers []corev1.Container) string {
	var parts []string
	for _, c := range containers {
		parts = append(parts, fmt.Sprintf("%s:lim=%s/%s:req=%s/%s",
			c.Name,
			c.Resources.Limits.Memory().String(),
			c.Resources.Limits.Cpu().String(),
			c.Resources.Requests.Memory().String(),
			c.Resources.Requests.Cpu().String(),
		))
	}
	return strings.Join(parts, ";")
}

func deploymentSpecKey(tpl corev1.PodTemplateSpec) string {
	b, _ := json.Marshal(map[string]any{
		"annotations": tpl.Annotations,
		"env": func() [][]corev1.EnvVar {
			out := make([][]corev1.EnvVar, 0, len(tpl.Spec.Containers))
			for _, c := range tpl.Spec.Containers {
				out = append(out, c.Env)
			}
			return out
		}(),
		"envFrom": func() [][]corev1.EnvFromSource {
			out := make([][]corev1.EnvFromSource, 0, len(tpl.Spec.Containers))
			for _, c := range tpl.Spec.Containers {
				out = append(out, c.EnvFrom)
			}
			return out
		}(),
	})
	return redact.HashMap(map[string][]byte{"spec": b})["spec"]
}

// FetchDeploymentLogs reads recent redacted logs from pods belonging to a Deployment entity.
func (p *Plugin) FetchDeploymentLogs(ctx context.Context, entityID core.EntityID) string {
	ns, kind, name, err := ParseEntityID(entityID)
	if err != nil {
		return ""
	}
	if kind == "pod" {
		txt, _, _ := p.ReadPodLogs(ctx, ns, name, "", 80)
		return txt
	}
	var sel *metav1.LabelSelector
	switch kind {
	case "deployment":
		dep, err := p.client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil || dep.Spec.Selector == nil {
			return ""
		}
		sel = dep.Spec.Selector
	case "statefulset":
		sts, err := p.client.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil || sts.Spec.Selector == nil {
			return ""
		}
		sel = sts.Spec.Selector
	case "daemonset":
		ds, err := p.client.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil || ds.Spec.Selector == nil {
			return ""
		}
		sel = ds.Spec.Selector
	default:
		return ""
	}
	selector := metav1.FormatLabelSelector(sel)
	pods, err := p.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return ""
	}
	var out []string
	for i := range pods.Items {
		pod := pods.Items[i]
		hasRestart := false
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.RestartCount > 0 {
				hasRestart = true
				break
			}
		}
		if hasRestart {
			if prevTxt, _, pErr := p.readPodLogsOpts(ctx, ns, pod.Name, "", 80, 0, true); pErr == nil && strings.TrimSpace(prevTxt) != "" {
				out = append(out, fmt.Sprintf("--- pod/%s (previous) ---\n%s", pod.Name, prevTxt))
			}
		}
		txt, _, lErr := p.ReadPodLogs(ctx, ns, pod.Name, "", 80)
		if lErr == nil && strings.TrimSpace(txt) != "" {
			out = append(out, fmt.Sprintf("--- pod/%s ---\n%s", pod.Name, txt))
		}
		if len(out) >= 3 {
			break
		}
	}
	return strings.Join(out, "\n")
}

func (p *Plugin) readPodLogsOpts(ctx context.Context, namespace, pod, container string, tailLines, sinceSeconds int64, previous bool) (string, []logs.TemplateResult, error) {
	opts := &corev1.PodLogOptions{Container: container, Previous: previous}
	if tailLines > 0 {
		opts.TailLines = &tailLines
	}
	if sinceSeconds > 0 {
		opts.SinceSeconds = &sinceSeconds
	}
	stream, err := p.client.CoreV1().Pods(namespace).GetLogs(pod, opts).Stream(ctx)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = stream.Close() }()
	b, err := io.ReadAll(io.LimitReader(stream, 64*1024))
	if err != nil {
		return "", nil, err
	}
	clean := redact.Text(string(b))
	var templates []logs.TemplateResult
	for _, line := range strings.Split(clean, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		templates = append(templates, p.drain.Add(line))
	}
	return clean, templates, nil
}

var reLogErrorLine = regexp.MustCompile(`(?i)(\b(ERROR|FATAL|CRITICAL|PANIC(?:KED|S)?)\b|Exception:|Traceback \(most recent|Segmentation fault|NoMethodError|NullPointerException|FATAL ERROR|panic:|unhandled rejection|HTTP/1\.[01]" 5\d\d|\bstatus[=:]\s*5\d\d\b)`)

// StartLogScanner periodically scans running pod logs across watched namespaces, mines Drain
// templates on error lines, and emits SignalLogError signals so Sentinel detects runtime errors
// even when containers remain Running.
func (p *Plugin) StartLogScanner(ctx context.Context, sink plugin.EventSink, interval time.Duration, excludeNamespaces []string) {
	if interval <= 0 {
		return
	}
	excluded := map[string]bool{
		"kube-system":     true,
		"kube-public":     true,
		"kube-node-lease": true,
		"sentinel":        true,
		"sentinel-system": true,
		"argocd":          true,
		"flux-system":     true,
		"calico-system":   true,
		"tigera-operator": true,
	}
	for _, ns := range excludeNamespaces {
		if s := strings.TrimSpace(ns); s != "" {
			excluded[s] = true
		}
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		sinceSec := int64(interval.Seconds()) + 5
		if sinceSec < 10 {
			sinceSec = 10
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.scanPodLogsOnce(ctx, sink, sinceSec, excluded)
			}
		}
	}()
}

// isAbnormalWaitingReason treats any waiting state other than normal startup
// (ContainerCreating, PodInitializing) as abnormal unless the user configured an explicit override list.
func isAbnormalWaitingReason(reason string, explicit bool, override map[string]bool) bool {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return false
	}
	if explicit {
		return override[reason]
	}
	switch reason {
	case "ContainerCreating", "PodInitializing":
		return false
	default:
		return true
	}
}

func (p *Plugin) podOwnerKey(pod *corev1.Pod) string {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "ReplicaSet" {
			p.mu.Lock()
			ownerUID := p.rsOwnerUID[string(ref.UID)]
			p.mu.Unlock()
			if ownerUID != "" {
				return pod.Namespace + "/" + string(ownerUID)
			}
		}
		return pod.Namespace + "/" + strings.ToLower(ref.Kind) + "/" + ref.Name
	}
	return pod.Namespace + "/pod/" + pod.Name
}

func (p *Plugin) scanPodLogsOnce(ctx context.Context, sink plugin.EventSink, sinceSec int64, excluded map[string]bool) {
	pods, err := p.client.CoreV1().Pods(p.namespace).List(ctx, metav1.ListOptions{FieldSelector: "status.phase=Running"})
	if err != nil {
		return
	}
	now := time.Now().UTC()
	for i := range pods.Items {
		pod := pods.Items[i]
		if excluded[pod.Namespace] {
			continue
		}
		scanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		txt, _, lErr := p.readPodLogsOpts(scanCtx, pod.Namespace, pod.Name, "", 200, sinceSec, false)
		cancel()
		if lErr != nil || strings.TrimSpace(txt) == "" {
			continue
		}
		p.EvaluatePodLogLines(ctx, sink, &pod, txt, now)
	}
}

// EvaluatePodLogLines mines Drain templates over pod log text, compares them against the
// workload's learned baseline, and emits SignalLogError for new or spiking templates.
// During cold start (before baseline warmup), falls back to structured error levels or configured regex overrides.
func (p *Plugin) EvaluatePodLogLines(ctx context.Context, sink plugin.EventSink, pod *corev1.Pod, txt string, now time.Time) {
	byID := map[string]*logs.TemplateObservation{}
	var order []string
	coldErrCount := 0
	var coldSample string
	var coldTpl logs.TemplateResult

	for _, line := range strings.Split(txt, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		tpl := p.drain.Add(trimmed)
		obs, ok := byID[tpl.ID]
		if !ok {
			sample := trimmed
			if len(sample) > 200 {
				sample = sample[:200]
			}
			obs = &logs.TemplateObservation{ID: tpl.ID, Template: tpl.Template, Sample: sample}
			byID[tpl.ID] = obs
			order = append(order, tpl.ID)
		}
		obs.Template = tpl.Template
		obs.Count++

		if logs.IsStructuredErrorLine(trimmed) || p.matchesLogError(trimmed) {
			coldErrCount++
			if coldSample == "" {
				coldSample = trimmed
				if len(coldSample) > 200 {
					coldSample = coldSample[:200]
				}
				coldTpl = tpl
			}
		}
	}
	if len(order) == 0 {
		return
	}
	obsList := make([]logs.TemplateObservation, 0, len(order))
	for _, id := range order {
		obsList = append(obsList, *byID[id])
	}

	isNewRev := p.isPodNewRevision(pod)
	ownerKey := p.podOwnerKey(pod)
	// Never fold cold-start error windows into the healthy baseline (prevents panicking workloads from poisoning their own baseline).
	anomalies, warmedUp := p.logBaseline.ObserveWindow(ownerKey, isNewRev || coldErrCount > 0, obsList)

	if warmedUp {
		if len(anomalies) == 0 {
			return
		}
		top := anomalies[0]
		total := 0
		for _, a := range anomalies {
			total += a.Count
		}
		labels := map[string]string{
			"namespace":       pod.Namespace,
			"is_new_template": strconv.FormatBool(top.Reason == "new_template"),
			"anomaly_reason":  top.Reason,
			"template":        top.Template,
		}
		if isNewRev {
			labels["new_revision"] = "true"
		}
		_ = sink.EmitSignal(ctx, core.Signal{
			ID:         uuid.NewString(),
			EntityID:   EntityID(pod.Namespace, "pod", pod.Name),
			Kind:       core.SignalLogError,
			Name:       "pod_log_errors",
			Severity:   core.SeverityWarning,
			Value:      float64(total),
			Message:    top.Sample,
			TemplateID: top.ID,
			Labels:     labels,
			ObservedAt: now,
		})
		return
	}

	// Cold start (before baseline warmup): emit if structured error level or explicit/fallback regex matched.
	if coldErrCount == 0 {
		return
	}
	labels := map[string]string{
		"namespace":       pod.Namespace,
		"is_new_template": strconv.FormatBool(coldTpl.IsNew),
		"anomaly_reason":  "cold_start",
		"template":        coldTpl.Template,
	}
	if isNewRev {
		labels["new_revision"] = "true"
	}
	_ = sink.EmitSignal(ctx, core.Signal{
		ID:         uuid.NewString(),
		EntityID:   EntityID(pod.Namespace, "pod", pod.Name),
		Kind:       core.SignalLogError,
		Name:       "pod_log_errors",
		Severity:   core.SeverityWarning,
		Value:      float64(coldErrCount),
		Message:    coldSample,
		TemplateID: coldTpl.ID,
		Labels:     labels,
		ObservedAt: now,
	})
}

func (p *Plugin) matchesLogError(line string) bool {
	p.mu.Lock()
	res := p.logErrorRegexes
	p.mu.Unlock()
	for _, re := range res {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}
