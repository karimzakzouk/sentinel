package kubernetes

import (
	"context"
	"strings"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/pkg/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8s "k8s.io/client-go/kubernetes"
)

// NewWorkloadDependencyInspector returns a discovery.ClusterDependencyInspector backed by a
// live Kubernetes client. It inspects the incident workload's container env (literal values,
// ConfigMap refs, and sanitized Secret connection topology) plus sibling Services and their
// backing Deployment/StatefulSet images in the same namespace.
func NewWorkloadDependencyInspector(client k8s.Interface) discovery.ClusterDependencyInspector {
	if client == nil {
		return nil
	}
	return func(ctx context.Context, entityID core.EntityID) *discovery.ClusterDependencyContext {
		return InspectWorkloadDependencies(ctx, client, entityID)
	}
}

// InspectWorkloadDependencies queries the live cluster for the workload referenced by entityID
// (k8s://<namespace>/<kind>/<name>) and builds a ClusterDependencyContext without exposing
// raw Secret credentials.
func InspectWorkloadDependencies(ctx context.Context, client k8s.Interface, entityID core.EntityID) *discovery.ClusterDependencyContext {
	ns, kind, name, ok := parseK8sEntityID(entityID)
	if !ok || client == nil {
		return nil
	}
	podSpec := fetchWorkloadPodSpec(ctx, client, ns, kind, name)
	out := &discovery.ClusterDependencyContext{
		Namespace:    ns,
		WorkloadName: name,
		SecretHints:  map[string]string{},
	}

	cmCache := map[string]*corev1.ConfigMap{}
	secCache := map[string]*corev1.Secret{}
	getCM := func(cmName string) *corev1.ConfigMap {
		if cm, ok := cmCache[cmName]; ok {
			return cm
		}
		cm, err := client.CoreV1().ConfigMaps(ns).Get(ctx, cmName, metav1.GetOptions{})
		if err != nil {
			cmCache[cmName] = nil
			return nil
		}
		cmCache[cmName] = cm
		return cm
	}
	getSec := func(secName string) *corev1.Secret {
		if s, ok := secCache[secName]; ok {
			return s
		}
		s, err := client.CoreV1().Secrets(ns).Get(ctx, secName, metav1.GetOptions{})
		if err != nil {
			secCache[secName] = nil
			return nil
		}
		secCache[secName] = s
		return s
	}

	if podSpec != nil {
		if len(podSpec.Containers) > 0 {
			c0 := podSpec.Containers[0]
			rt := &discovery.WorkloadRuntimeSpec{
				Image:   c0.Image,
				Command: append([]string(nil), c0.Command...),
				Args:    append([]string(nil), c0.Args...),
				Env:     map[string]string{},
			}
			for _, pt := range c0.Ports {
				if pt.ContainerPort > 0 {
					rt.Ports = append(rt.Ports, int(pt.ContainerPort))
				}
			}
			if c0.ReadinessProbe != nil && c0.ReadinessProbe.HTTPGet != nil {
				rt.ReadinessPath = c0.ReadinessProbe.HTTPGet.Path
				if c0.ReadinessProbe.HTTPGet.Port.IntVal > 0 {
					rt.ReadinessPort = int(c0.ReadinessProbe.HTTPGet.Port.IntVal)
				}
			}
			if c0.LivenessProbe != nil && c0.LivenessProbe.HTTPGet != nil {
				rt.LivenessPath = c0.LivenessProbe.HTTPGet.Path
				if c0.LivenessProbe.HTTPGet.Port.IntVal > 0 {
					rt.LivenessPort = int(c0.LivenessProbe.HTTPGet.Port.IntVal)
				}
			}
			for _, ev := range c0.Env {
				if ev.Name != "" && ev.Value != "" {
					rt.Env[ev.Name] = ev.Value
				}
			}
			out.Runtime = rt
		}
		for _, c := range podSpec.Containers {
			for _, ef := range c.EnvFrom {
				if ef.ConfigMapRef != nil && ef.ConfigMapRef.Name != "" {
					if cm := getCM(ef.ConfigMapRef.Name); cm != nil {
						for k, v := range cm.Data {
							out.EnvSpecs = append(out.EnvSpecs, discovery.WorkloadEnvSpec{
								Name:       ef.Prefix + k,
								Value:      v,
								ConfigName: ef.ConfigMapRef.Name,
								ConfigKey:  k,
							})
						}
					}
				}
				if ef.SecretRef != nil && ef.SecretRef.Name != "" {
					if s := getSec(ef.SecretRef.Name); s != nil {
						for k, raw := range s.Data {
							envName := ef.Prefix + k
							out.EnvSpecs = append(out.EnvSpecs, discovery.WorkloadEnvSpec{
								Name:       envName,
								SecretName: ef.SecretRef.Name,
								SecretKey:  k,
							})
							if sanitized, ok := discovery.SanitizeConnectionURI(string(raw)); ok {
								out.SecretHints[envName] = sanitized
							}
						}
					}
				}
			}
			for _, ev := range c.Env {
				sp := discovery.WorkloadEnvSpec{Name: ev.Name, Value: ev.Value}
				if ev.ValueFrom != nil {
					if ev.ValueFrom.ConfigMapKeyRef != nil {
						sp.ConfigName = ev.ValueFrom.ConfigMapKeyRef.Name
						sp.ConfigKey = ev.ValueFrom.ConfigMapKeyRef.Key
						if cm := getCM(sp.ConfigName); cm != nil {
							if v, exists := cm.Data[sp.ConfigKey]; exists && sp.Value == "" {
								sp.Value = v
							}
						}
					}
					if ev.ValueFrom.SecretKeyRef != nil {
						sp.SecretName = ev.ValueFrom.SecretKeyRef.Name
						sp.SecretKey = ev.ValueFrom.SecretKeyRef.Key
						if s := getSec(sp.SecretName); s != nil {
							if raw, exists := s.Data[sp.SecretKey]; exists {
								if sanitized, ok := discovery.SanitizeConnectionURI(string(raw)); ok {
									out.SecretHints[ev.Name] = sanitized
								}
							}
						}
					}
				}
				out.EnvSpecs = append(out.EnvSpecs, sp)
			}
		}
	}

	svcs, err := client.CoreV1().Services(ns).List(ctx, metav1.ListOptions{})
	if err == nil && len(svcs.Items) > 0 {
		deps, _ := client.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
		stss, _ := client.AppsV1().StatefulSets(ns).List(ctx, metav1.ListOptions{})
		for _, svc := range svcs.Items {
			info := discovery.ClusterServiceInfo{
				Name:      svc.Name,
				Namespace: ns,
			}
			for _, p := range svc.Spec.Ports {
				if p.Port > 0 {
					info.Ports = append(info.Ports, int(p.Port))
				}
			}
			if len(svc.Spec.Selector) > 0 {
				sel := labels.SelectorFromSet(labels.Set(svc.Spec.Selector))
				if deps != nil {
					for _, d := range deps.Items {
						if sel.Matches(labels.Set(d.Spec.Template.Labels)) && len(d.Spec.Template.Spec.Containers) > 0 {
							info.Image = d.Spec.Template.Spec.Containers[0].Image
							break
						}
					}
				}
				if info.Image == "" && stss != nil {
					for _, st := range stss.Items {
						if sel.Matches(labels.Set(st.Spec.Template.Labels)) && len(st.Spec.Template.Spec.Containers) > 0 {
							info.Image = st.Spec.Template.Spec.Containers[0].Image
							break
						}
					}
				}
			}
			out.Services = append(out.Services, info)
		}
	}

	if len(out.SecretHints) == 0 {
		out.SecretHints = nil
	}
	return out
}

func parseK8sEntityID(entityID core.EntityID) (ns, kind, name string, ok bool) {
	s := strings.TrimPrefix(string(entityID), "k8s://")
	if s == string(entityID) {
		return "", "", "", false
	}
	parts := strings.Split(s, "/")
	if len(parts) < 3 {
		return "", "", "", false
	}
	return parts[0], strings.ToLower(parts[1]), parts[2], true
}

func fetchWorkloadPodSpec(ctx context.Context, client k8s.Interface, ns, kind, name string) *corev1.PodSpec {
	switch kind {
	case "deployment", "deployments":
		if d, err := client.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return &d.Spec.Template.Spec
		}
	case "statefulset", "statefulsets":
		if s, err := client.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return &s.Spec.Template.Spec
		}
	case "daemonset", "daemonsets":
		if d, err := client.AppsV1().DaemonSets(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return &d.Spec.Template.Spec
		}
	case "pod", "pods":
		if p, err := client.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{}); err == nil {
			return &p.Spec
		}
	}
	return nil
}
