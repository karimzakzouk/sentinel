package prober

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var serviceMonitorGVR = schema.GroupVersionResource{
	Group:    "monitoring.coreos.com",
	Version:  "v1",
	Resource: "servicemonitors",
}

type workloadInfo struct {
	entityID string
	ns       string
	labels   map[string]string
	annots   map[string]string
	podSpec  corev1.PodSpec
}

// DiscoverTargets inspects Kubernetes workloads (Deployment, StatefulSet, DaemonSet),
// their Services, pod spec HTTP probes, prometheus.io/scrape annotations, and Prometheus
// ServiceMonitor CRs to synthesize ProbeTargetConfig entries automatically.
// Any entityID already present in existing is skipped so explicit config always wins.
func DiscoverTargets(ctx context.Context, kc kubernetes.Interface, dyn dynamic.Interface, namespace string, existing map[string]bool) []config.ProbeTargetConfig {
	if kc == nil {
		return nil
	}
	var workloads []workloadInfo
	if deps, err := kc.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for _, d := range deps.Items {
			workloads = append(workloads, workloadInfo{
				entityID: fmt.Sprintf("k8s://%s/deployment/%s", d.Namespace, d.Name),
				ns:       d.Namespace,
				labels:   d.Spec.Template.Labels,
				annots:   d.Spec.Template.Annotations,
				podSpec:  d.Spec.Template.Spec,
			})
		}
	}
	if stss, err := kc.AppsV1().StatefulSets(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for _, s := range stss.Items {
			workloads = append(workloads, workloadInfo{
				entityID: fmt.Sprintf("k8s://%s/statefulset/%s", s.Namespace, s.Name),
				ns:       s.Namespace,
				labels:   s.Spec.Template.Labels,
				annots:   s.Spec.Template.Annotations,
				podSpec:  s.Spec.Template.Spec,
			})
		}
	}
	if dss, err := kc.AppsV1().DaemonSets(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for _, d := range dss.Items {
			workloads = append(workloads, workloadInfo{
				entityID: fmt.Sprintf("k8s://%s/daemonset/%s", d.Namespace, d.Name),
				ns:       d.Namespace,
				labels:   d.Spec.Template.Labels,
				annots:   d.Spec.Template.Annotations,
				podSpec:  d.Spec.Template.Spec,
			})
		}
	}

	svcs, err := kc.CoreV1().Services(namespace).List(ctx, metav1.ListOptions{})
	if err != nil || len(svcs.Items) == 0 {
		return nil
	}

	// Optional ServiceMonitor CRs if Prometheus Operator is installed.
	var sms []unstructured.Unstructured
	if dyn != nil {
		if list, smErr := dyn.Resource(serviceMonitorGVR).Namespace(namespace).List(ctx, metav1.ListOptions{}); smErr == nil {
			sms = list.Items
		}
	}

	var out []config.ProbeTargetConfig
	seen := map[string]bool{}
	for _, w := range workloads {
		if existing[w.entityID] || seen[w.entityID] {
			continue
		}
		var matchedSvc *corev1.Service
		for i := range svcs.Items {
			svc := &svcs.Items[i]
			if svc.Namespace == w.ns && len(svc.Spec.Selector) > 0 && labelsMatch(svc.Spec.Selector, w.labels) {
				matchedSvc = svc
				break
			}
		}
		if matchedSvc == nil {
			continue
		}

		probeURL := discoverProbeURL(matchedSvc, w.podSpec)
		metricsURL := discoverMetricsURL(matchedSvc, w.annots, w.podSpec, sms)
		if probeURL == "" {
			continue
		}
		seen[w.entityID] = true
		out = append(out, config.ProbeTargetConfig{
			EntityID:   w.entityID,
			URL:        probeURL,
			MetricsURL: metricsURL,
			Interval:   10 * time.Second,
		})
	}
	return out
}

func discoverProbeURL(svc *corev1.Service, podSpec corev1.PodSpec) string {
	host := fmt.Sprintf("%s.%s.svc.cluster.local", svc.Name, svc.Namespace)
	for _, c := range podSpec.Containers {
		for _, pr := range []*corev1.Probe{c.ReadinessProbe, c.LivenessProbe, c.StartupProbe} {
			if pr == nil || pr.HTTPGet == nil {
				continue
			}
			path := pr.HTTPGet.Path
			if path == "" {
				path = "/"
			}
			if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			port := resolveServicePort(svc, c, pr.HTTPGet.Port)
			if port > 0 {
				scheme := strings.ToLower(string(pr.HTTPGet.Scheme))
				if scheme == "" {
					scheme = "http"
				}
				return fmt.Sprintf("%s://%s:%d%s", scheme, host, port, path)
			}
		}
	}
	return ""
}

func discoverMetricsURL(svc *corev1.Service, podAnnots map[string]string, podSpec corev1.PodSpec, sms []unstructured.Unstructured) string {
	host := fmt.Sprintf("%s.%s.svc.cluster.local", svc.Name, svc.Namespace)

	// 1. ServiceMonitor CR matching Service labels.
	for i := range sms {
		sm := &sms[i]
		if sm.GetNamespace() != svc.Namespace {
			continue
		}
		selMap, _, _ := unstructured.NestedStringMap(sm.Object, "spec", "selector", "matchLabels")
		if len(selMap) == 0 || !labelsMatch(selMap, svc.Labels) {
			continue
		}
		eps, _, _ := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
		for _, ep := range eps {
			epm, ok := ep.(map[string]any)
			if !ok {
				continue
			}
			path, _ := epm["path"].(string)
			if path == "" {
				path = "/metrics"
			}
			portName, _ := epm["port"].(string)
			port := servicePortByNameOrFirst(svc, portName)
			if port > 0 {
				return fmt.Sprintf("http://%s:%d%s", host, port, path)
			}
		}
	}

	// 2. prometheus.io/scrape annotations on Service or Pod template.
	for _, ann := range []map[string]string{svc.Annotations, podAnnots} {
		if ann == nil || !strings.EqualFold(ann["prometheus.io/scrape"], "true") {
			continue
		}
		path := ann["prometheus.io/path"]
		if path == "" {
			path = "/metrics"
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		var port int32
		if ps := ann["prometheus.io/port"]; ps != "" {
			if p, err := strconv.Atoi(ps); err == nil {
				port = mapContainerPortToServicePort(svc, int32(p))
			}
		}
		if port == 0 {
			port = servicePortByNameOrFirst(svc, "metrics")
		}
		if port > 0 {
			return fmt.Sprintf("http://%s:%d%s", host, port, path)
		}
	}

	// 3. Named "metrics" port on Service.
	for _, sp := range svc.Spec.Ports {
		if strings.EqualFold(sp.Name, "metrics") && sp.Port > 0 {
			return fmt.Sprintf("http://%s:%d/metrics", host, sp.Port)
		}
	}
	_ = podSpec
	return ""
}

func resolveServicePort(svc *corev1.Service, c corev1.Container, probePort intstr.IntOrString) int32 {
	var targetNum int32
	var targetName string
	if probePort.Type == intstr.Int {
		targetNum = probePort.IntVal
	} else {
		targetName = probePort.StrVal
		for _, cp := range c.Ports {
			if cp.Name == targetName {
				targetNum = cp.ContainerPort
				break
			}
		}
	}
	for _, sp := range svc.Spec.Ports {
		if targetName != "" && (sp.Name == targetName || (sp.TargetPort.Type == intstr.String && sp.TargetPort.StrVal == targetName)) {
			return sp.Port
		}
		if targetNum > 0 && ((sp.TargetPort.Type == intstr.Int && sp.TargetPort.IntVal == targetNum) || sp.Port == targetNum) {
			return sp.Port
		}
	}
	if len(svc.Spec.Ports) > 0 {
		return svc.Spec.Ports[0].Port
	}
	return 0
}

func mapContainerPortToServicePort(svc *corev1.Service, cPort int32) int32 {
	for _, sp := range svc.Spec.Ports {
		if (sp.TargetPort.Type == intstr.Int && sp.TargetPort.IntVal == cPort) || sp.Port == cPort {
			return sp.Port
		}
	}
	return cPort
}

func servicePortByNameOrFirst(svc *corev1.Service, name string) int32 {
	if name != "" {
		for _, sp := range svc.Spec.Ports {
			if strings.EqualFold(sp.Name, name) {
				return sp.Port
			}
		}
	}
	if len(svc.Spec.Ports) > 0 {
		return svc.Spec.Ports[0].Port
	}
	return 0
}

func labelsMatch(selector, target map[string]string) bool {
	if len(selector) == 0 || len(target) == 0 {
		return false
	}
	for k, v := range selector {
		if target[k] != v {
			return false
		}
	}
	return true
}

// ParseMetricsCounters parses all candidate numeric counters from Prometheus text exposition
// or flat JSON metrics payloads. For Prometheus text, series values for the same metric family
// are summed so labeled counters (e.g. http_requests_total{method="GET",code="200"}) aggregate cleanly.
func ParseMetricsCounters(body string) (counters map[string]int64, promCounterTypes map[string]bool) {
	counters = map[string]int64{}
	promCounterTypes = map[string]bool{}
	txt := strings.TrimSpace(body)
	if txt == "" {
		return counters, promCounterTypes
	}

	// JSON format: {"http_requests": 123, ...}
	if strings.HasPrefix(txt, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(txt), &m); err == nil {
			for k, v := range m {
				if f, ok := v.(float64); ok && f >= 0 {
					counters[k] = int64(f)
					promCounterTypes[k] = true
				}
			}
			return counters, promCounterTypes
		}
	}

	// Prometheus text exposition format.
	for _, line := range strings.Split(txt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# TYPE ") {
			fields := strings.Fields(line)
			if len(fields) >= 4 && strings.EqualFold(fields[3], "counter") {
				promCounterTypes[fields[2]] = true
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		metricName := fields[0]
		if idx := strings.Index(metricName, "{"); idx >= 0 {
			metricName = metricName[:idx]
		}
		if metricName == "" {
			continue
		}
		val, err := strconv.ParseFloat(fields[1], 64)
		if err != nil || val < 0 {
			continue
		}
		counters[metricName] += int64(val)
	}
	return counters, promCounterTypes
}

// SelectVerifiedTrafficCounter picks a candidate traffic counter that empirically increased
// between prev and cur scrapes (observing it move under real traffic).
// Runtime/process counters (go_*, process_*, promhttp_*) are deprioritized below application counters.
func SelectVerifiedTrafficCounter(prev, cur map[string]int64, promCounterTypes map[string]bool) (string, bool) {
	type cand struct {
		name  string
		delta int64
		score int
	}
	var cands []cand
	for name, cVal := range cur {
		pVal, ok := prev[name]
		if !ok || cVal <= pVal {
			continue
		}
		score := 0
		if !isRuntimeMetric(name) {
			score += 10
		}
		if promCounterTypes[name] || strings.HasSuffix(name, "_total") || strings.HasSuffix(name, "_count") {
			score += 5
		}
		lower := strings.ToLower(name)
		if strings.Contains(lower, "request") || strings.Contains(lower, "http") || strings.Contains(lower, "grpc") || strings.Contains(lower, "rpc") {
			score += 3
		}
		cands = append(cands, cand{name: name, delta: cVal - pVal, score: score})
	}
	if len(cands) == 0 {
		return "", false
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].name < cands[j].name
	})
	return cands[0].name, true
}

func isRuntimeMetric(name string) bool {
	for _, p := range []string{"go_", "process_", "promhttp_", "jvm_", "python_", "nodejs_", "dotnet_"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
