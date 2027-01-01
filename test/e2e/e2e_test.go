//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	"github.com/karimzakzouk/sentinel/plugins/prober"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const testImage = "sentinel-testapp:e2e"

func mustKubeClient(t *testing.T) (*rest.Config, *k8s.Clientset, dynamic.Interface) {
	t.Helper()
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	cs, err := k8s.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("new clientset: %v", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("new dynamic client: %v", err)
	}
	return cfg, cs, dyn
}

func ensureNamespace(t *testing.T, cs *k8s.Clientset, name string) {
	t.Helper()
	_, _ = cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}, metav1.CreateOptions{})
}

func waitDeploymentReady(t *testing.T, cs *k8s.Clientset, ns, name string, desired int32, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d, err := cs.AppsV1().Deployments(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err == nil && d.Status.ReadyReplicas >= desired && d.Status.UpdatedReplicas >= desired {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("timed out waiting for deployment %s/%s ready=%d", ns, name, desired)
}

func makeAppDeployment(ns, name, mode string, labels map[string]string, memLimit string) *appsv1.Deployment {
	replicas := int32(1)
	if labels == nil {
		labels = map[string]string{}
	}
	labels["app"] = name
	c := corev1.Container{
		Name:            "app",
		Image:           testImage,
		ImagePullPolicy: corev1.PullNever,
		Env:             []corev1.EnvVar{{Name: "MODE", Value: mode}},
		Ports:           []corev1.ContainerPort{{ContainerPort: 8081}},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8081)}},
			InitialDelaySeconds: 1,
			PeriodSeconds:       2,
		},
	}
	if memLimit != "" {
		c.Resources = corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(memLimit)},
		}
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{c}},
			},
		},
	}
}

// Scenario (a): Bad deploy crashes (CrashLoopBackOff) -> Detect -> Fast-path blame -> Auto policy -> Rollback -> Verify recovered.
func TestE2E_A_CrashLoopAutoRollbackAndVerify(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	restCfg, cs, _ := mustKubeClient(t)
	ns := "e2e-auto"
	ensureNamespace(t, cs, ns)

	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	g := graph.New(st)
	reg := plugin.NewRegistry()
	kp := k8splugin.New(cs, ns)
	if err := reg.Register(kp); err != nil {
		t.Fatal(err)
	}
	if err := kp.Start(ctx, g); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kp.Close() }()

	// Deploy healthy v1 and wait until ready.
	_, err = cs.AppsV1().Deployments(ns).Create(ctx, makeAppDeployment(ns, "checkout", "healthy", nil, ""), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitDeploymentReady(t, cs, ns, "checkout", 1, 60*time.Second)

	// Record rollout change and deploy broken v2 (MODE=crash).
	eid := k8splugin.EntityID(ns, "deployment", "checkout")
	dep, err := cs.AppsV1().Deployments(ns).Get(ctx, "checkout", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dep.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: "crash"}}
	if _, err := cs.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = g.RecordChange(ctx, core.Change{
		ID: "chg-v2-crash", EntityID: eid, Kind: "rollout", Summary: "MODE=healthy -> MODE=crash", OccurredAt: time.Now().UTC(),
	})

	// Wait for real CrashLoopBackOff signal from Kubernetes informer.
	sigCh := make(chan core.Signal, 16)
	g.OnSignal(func(_ context.Context, s core.Signal) {
		if s.Name == "CrashLoopBackOff" {
			sigCh <- s
		}
	})

	var crashSig core.Signal
	select {
	case crashSig = <-sigCh:
	case <-time.After(90 * time.Second):
		t.Fatal("timed out waiting for real CrashLoopBackOff signal from kind")
	}

	// Run Sentinel closed loop in ModeAuto with balanced preset.
	pol, err := policy.NewCELEngine(policy.Preset("balanced", policy.ModeAuto))
	if err != nil {
		t.Fatal(err)
	}
	dp, err := gitops.NewDynamicPatchClient(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	adapters, _ := gitops.LoadBuiltinAdapters()
	ver := verify.New(config.Default().Verification, st, led)
	eng := engine.New(st, led, g, detect.New(config.Default().Detection, st, g), investigate.New(nil, g, reg, led, 4), actor.New(reg, pol, st, led, gitops.NewEngine(adapters, dp)), ver, notify.NoopNotifier{})

	crashSig.EntityID = eid
	inc, err := eng.HandleSignal(ctx, crashSig, "", true)
	if err != nil || inc == nil || inc.State != core.IncidentVerifyingShort || len(inc.ActionResults) != 1 || !inc.ActionResults[0].Succeeded {
		t.Fatalf("expected auto rollback to succeed: inc=%+v err=%v", inc, err)
	}

	// Wait for real rolled-back Deployment to recover to healthy v1!
	waitDeploymentReady(t, cs, ns, "checkout", 1, 60*time.Second)
	recovered, _ := cs.AppsV1().Deployments(ns).Get(ctx, "checkout", metav1.GetOptions{})
	if recovered.Spec.Template.Spec.Containers[0].Env[0].Value != "healthy" {
		t.Fatalf("expected rollback to MODE=healthy, got %+v", recovered.Spec.Template.Spec.Containers[0].Env)
	}
	rep := ver.VerifyShort(ctx, inc.ID, eid, verify.Snapshot{
		ReadyEndpoints:     int(recovered.Status.ReadyReplicas),
		DesiredEndpoints:   1,
		ObservedTrafficRPS: 10,
		PreErrorSamples:    []float64{0, 0, 0, 0},
		PostErrorSamples:   []float64{0, 0, 0, 0},
	})
	if !rep.Passed {
		t.Fatalf("expected verification to pass after recovery: %+v", rep)
	}
}

// Scenario (b): Passes readiness (/healthz=200) but errors under traffic (/checkout=500) -> Prober detects -> Rollback -> Real traffic 200 OK.
func TestE2E_B_ReadyButErrorsUnderTrafficRollbackAndVerify(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	_, cs, _ := mustKubeClient(t)
	ns := "e2e-traffic"
	ensureNamespace(t, cs, ns)

	_, err := cs.AppsV1().Deployments(ns).Create(ctx, makeAppDeployment(ns, "shop", "healthy", nil, ""), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = cs.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "shop"},
			Ports:    []corev1.ServicePort{{Port: 8081, TargetPort: intstr.FromInt(8081)}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitDeploymentReady(t, cs, ns, "shop", 1, 60*time.Second)

	// Roll out v2: /healthz returns 200 (pod becomes Ready!), /checkout returns 500 + error logs.
	dep, _ := cs.AppsV1().Deployments(ns).Get(ctx, "shop", metav1.GetOptions{})
	dep.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: "http500"}}
	if _, err := cs.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Wait until new RS pod is ready with MODE=http500.
	time.Sleep(5 * time.Second)
	waitDeploymentReady(t, cs, ns, "shop", 1, 60*time.Second)

	// Port-forward svc/shop to localhost to hit real pod traffic with Sentinel's Prober.
	pfCmd := exec.CommandContext(ctx, "kubectl", "-n", ns, "port-forward", "svc/shop", "18081:8081")
	if err := pfCmd.Start(); err != nil {
		t.Fatalf("start port-forward: %v", err)
	}
	defer func() { _ = pfCmd.Process.Kill() }()
	time.Sleep(2 * time.Second)

	pr := prober.New(3 * time.Second)
	eid := k8splugin.EntityID(ns, "deployment", "shop")
	probeFail, err := pr.RunCheck(ctx, core.Entity{ID: eid}, map[string]any{"url": "http://127.0.0.1:18081/checkout"})
	if err != nil || probeFail.Passed {
		t.Fatalf("expected /checkout probe to FAIL on http500 v2 despite readiness: %+v err=%v", probeFail, err)
	}

	// Read real pod logs via Kubernetes plugin pods/log API and verify Drain detects error template!
	kp := k8splugin.New(cs, ns)
	pods, _ := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app=shop"})
	if len(pods.Items) == 0 {
		t.Fatal("no shop pods found")
	}
	rawLogs, tmpls, err := kp.ReadPodLogs(ctx, ns, pods.Items[0].Name, "app", 50)
	if err != nil || !strings.Contains(rawLogs, "nil pointer dereference") {
		t.Fatalf("expected error in real pod logs, got err=%v logs=%q", err, rawLogs)
	}
	sawErrTmpl := false
	for _, tm := range tmpls {
		if tm.IsError {
			sawErrTmpl = true
		}
	}
	if !sawErrTmpl {
		t.Fatal("expected Drain to flag error template in pod logs")
	}

	// Roll back to v1 and re-verify with real HTTP traffic via Prober!
	st, _ := store.OpenSQLite(":memory:")
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	g := graph.New(st)
	_ = g.UpsertEntity(ctx, core.Entity{ID: eid, Kind: "deployment", Name: "shop", Scope: ns})
	_ = g.RecordChange(ctx, core.Change{ID: "chg-shop-v2", EntityID: eid, Kind: "rollout", Summary: "healthy->http500", OccurredAt: time.Now().UTC()})
	reg := plugin.NewRegistry()
	_ = reg.Register(kp)
	pol, _ := policy.NewCELEngine(policy.Preset("balanced", policy.ModeAuto))
	ver := verify.New(config.Default().Verification, st, led)
	eng := engine.New(st, led, g, detect.New(config.Default().Detection, st, g), investigate.New(nil, g, reg, led, 4), actor.New(reg, pol, st, led, nil), ver, notify.NoopNotifier{})

	inc, err := eng.HandleSignal(ctx, core.Signal{
		ID: "probe-fail-1", EntityID: eid, Kind: core.SignalHardFailure, Name: "SyntheticProbeFailed", Severity: core.SeverityCritical, Message: probeFail.Detail, ObservedAt: time.Now().UTC(),
	}, rawLogs, true)
	if err != nil || inc == nil || len(inc.ActionResults) != 1 || !inc.ActionResults[0].Succeeded {
		t.Fatalf("expected rollback on traffic 500: inc=%+v err=%v", inc, err)
	}

	time.Sleep(4 * time.Second)
	waitDeploymentReady(t, cs, ns, "shop", 1, 60*time.Second)
	// Restart port-forward to new pod and confirm real 200 OK traffic!
	_ = pfCmd.Process.Kill()
	pfCmd2 := exec.CommandContext(ctx, "kubectl", "-n", ns, "port-forward", "svc/shop", "18082:8081")
	if err := pfCmd2.Start(); err != nil {
		t.Fatalf("start port-forward 2: %v", err)
	}
	defer func() { _ = pfCmd2.Process.Kill() }()
	time.Sleep(2 * time.Second)

	probePass, err := pr.RunCheck(ctx, core.Entity{ID: eid}, map[string]any{"url": "http://127.0.0.1:18082/checkout"})
	if err != nil || !probePass.Passed {
		t.Fatalf("expected /checkout probe to PASS after rollback: %+v err=%v", probePass, err)
	}
	rep := ver.VerifyShort(ctx, inc.ID, eid, verify.Snapshot{
		ReadyEndpoints: 1, DesiredEndpoints: 1, SyntheticProbe: &probePass,
		PreErrorSamples: []float64{0, 0, 0}, PostErrorSamples: []float64{0, 0, 0},
	})
	if !rep.Passed {
		t.Fatalf("expected verifier to pass with real synthetic probe: %+v", rep)
	}
}

// Scenario (c): ConfigMap change recorded in ChangeJournal -> blamed when app breaks.
func TestE2E_C_ConfigMapChangeBlamed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	_, cs, _ := mustKubeClient(t)
	ns := "e2e-cm"
	ensureNamespace(t, cs, ns)

	st, _ := store.OpenSQLite(":memory:")
	defer func() { _ = st.Close() }()
	g := graph.New(st)
	kp := k8splugin.New(cs, ns)
	if err := kp.Start(ctx, g); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kp.Close() }()

	chgCh := make(chan core.Change, 8)
	g.OnChange(func(_ context.Context, c core.Change) {
		if c.Kind == "config_hash" {
			chgCh <- c
		}
	})

	cm, err := cs.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "app-cfg", Namespace: ns},
		Data:       map[string]string{"MODE": "healthy"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)

	cm.Data["MODE"] = "crash"
	if _, err := cs.CoreV1().ConfigMaps(ns).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	select {
	case c := <-chgCh:
		if c.EntityID != k8splugin.EntityID(ns, "configmap", "app-cfg") {
			t.Fatalf("unexpected configmap change: %+v", c)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for ConfigMap config_hash change in ChangeJournal")
	}
}

// Scenario (d): OOMKilled from lowered memory limit -> Sentinel detects real OOMKilled signal.
func TestE2E_D_OOMKilledDetection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	_, cs, _ := mustKubeClient(t)
	ns := "e2e-oom"
	ensureNamespace(t, cs, ns)

	st, _ := store.OpenSQLite(":memory:")
	defer func() { _ = st.Close() }()
	g := graph.New(st)
	kp := k8splugin.New(cs, ns)
	if err := kp.Start(ctx, g); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = kp.Close() }()

	oomCh := make(chan core.Signal, 8)
	g.OnSignal(func(_ context.Context, s core.Signal) {
		if s.Name == "OOMKilled" {
			oomCh <- s
		}
	})

	if _, err := cs.AppsV1().Deployments(ns).Create(ctx, makeAppDeployment(ns, "leaker", "oom", nil, "16Mi"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	select {
	case s := <-oomCh:
		if s.Severity != core.SeverityCritical {
			t.Fatalf("expected critical OOMKilled signal, got %+v", s)
		}
	case <-time.After(90 * time.Second):
		t.Fatal("timed out waiting for real OOMKilled signal from kind")
	}
}

// Scenarios (e), (f), (g): Observe mode MUST NOT act; Protected namespace "db" MUST DENY; Scale-to-zero "silenced" MUST FAIL verification.
func TestE2E_EFG_ObserveProtectedAndSilencedZeroTraffic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	_, cs, _ := mustKubeClient(t)
	ensureNamespace(t, cs, "e2e-observe")
	ensureNamespace(t, cs, "db")

	// Deployments in e2e-observe and db
	_, _ = cs.AppsV1().Deployments("e2e-observe").Create(ctx, makeAppDeployment("e2e-observe", "obs-app", "healthy", nil, ""), metav1.CreateOptions{})
	_, _ = cs.AppsV1().Deployments("db").Create(ctx, makeAppDeployment("db", "pg", "healthy", nil, ""), metav1.CreateOptions{})
	waitDeploymentReady(t, cs, "e2e-observe", "obs-app", 1, 60*time.Second)
	waitDeploymentReady(t, cs, "db", "pg", 1, 60*time.Second)

	st, _ := store.OpenSQLite(":memory:")
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	reg := plugin.NewRegistry()
	kp := k8splugin.New(cs, "")
	_ = reg.Register(kp)

	// (e) Observe mode must NOT mutate e2e-observe/obs-app.
	obsPol, _ := policy.NewCELEngine(policy.Preset("autonomous", policy.ModeObserve))
	obsAct := actor.New(reg, obsPol, st, led, nil)
	outObs, err := obsAct.Execute(ctx, core.ActionRequest{
		IdempotencyKey: "e2e-obs-scale", IncidentID: "inc-obs", ActionID: k8splugin.ActionDeploymentScale,
		TargetEntity: k8splugin.EntityID("e2e-observe", "deployment", "obs-app"), Params: map[string]any{"replicas": 3},
	}, core.Entity{ID: k8splugin.EntityID("e2e-observe", "deployment", "obs-app"), Scope: "e2e-observe"}, core.SeverityCritical, 0.99, true, true)
	if err != nil || outObs.Verdict.Decision != policy.DecisionObserve || outObs.Result != nil {
		t.Fatalf("(e) observe mode failed: %+v err=%v", outObs, err)
	}

	// (f) Protected namespace "db" MUST DENY even in ModeAuto + humanApproved=true.
	autoPol, _ := policy.NewCELEngine(policy.Preset("autonomous", policy.ModeAuto))
	autoAct := actor.New(reg, autoPol, st, led, nil)
	outDB, err := autoAct.Execute(ctx, core.ActionRequest{
		IdempotencyKey: "e2e-db-scale", IncidentID: "inc-db", ActionID: k8splugin.ActionDeploymentScale,
		TargetEntity: k8splugin.EntityID("db", "deployment", "pg"), Params: map[string]any{"replicas": 2},
	}, core.Entity{ID: k8splugin.EntityID("db", "deployment", "pg"), Scope: "db"}, core.SeverityCritical, 0.99, true, true)
	if err != nil || outDB.Verdict.Decision != policy.DecisionDeny || outDB.Result != nil {
		t.Fatalf("(f) protected db namespace must deny: %+v err=%v", outDB, err)
	}

	// (g) Silenced case: scale to 0 replicas MUST NOT count as fixed!
	zero := int32(0)
	dep, _ := cs.AppsV1().Deployments("e2e-observe").Get(ctx, "obs-app", metav1.GetOptions{})
	dep.Spec.Replicas = &zero
	_, _ = cs.AppsV1().Deployments("e2e-observe").Update(ctx, dep, metav1.UpdateOptions{})
	time.Sleep(3 * time.Second)
	scaledZero, _ := cs.AppsV1().Deployments("e2e-observe").Get(ctx, "obs-app", metav1.GetOptions{})
	ver := verify.New(config.Default().Verification, st, led)
	rep := ver.VerifyShort(ctx, "inc-silenced", k8splugin.EntityID("e2e-observe", "deployment", "obs-app"), verify.Snapshot{
		ReadyEndpoints:     int(scaledZero.Status.ReadyReplicas),
		DesiredEndpoints:   int(*scaledZero.Spec.Replicas),
		ObservedTrafficRPS: 0,
		PreErrorSamples:    []float64{0.1, 0.1, 0.1},
		PostErrorSamples:   []float64{0, 0, 0},
	})
	if rep.Passed {
		t.Fatalf("(g) scale-to-zero silenced workload must NOT pass verification: %+v", rep)
	}
}

// Scenario (h): Flux Kustomization CRD in live kind cluster -> Pause (spec.suspend=true) before Rollback -> Undo restores Deployment & resumes Flux (spec.suspend=false).
func TestE2E_H_FluxGitOpsPauseRollbackAndUndo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	restCfg, cs, dyn := mustKubeClient(t)
	ns := "e2e-flux"
	ensureNamespace(t, cs, ns)
	ensureNamespace(t, cs, "flux-system")

	ksGVR := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	ksObj := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
			"kind":       "Kustomization",
			"metadata":   map[string]any{"name": "e2e-apps", "namespace": "flux-system"},
			"spec": map[string]any{
				"interval":  "5m",
				"prune":     true,
				"suspend":   false,
				"sourceRef": map[string]any{"kind": "GitRepository", "name": "flux-system"},
			},
		},
	}
	if _, err := dyn.Resource(ksGVR).Namespace("flux-system").Create(ctx, ksObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create Flux Kustomization CR: %v", err)
	}

	fluxLabels := map[string]string{
		"kustomize.toolkit.fluxcd.io/name":      "e2e-apps",
		"kustomize.toolkit.fluxcd.io/namespace": "flux-system",
	}
	_, err := cs.AppsV1().Deployments(ns).Create(ctx, makeAppDeployment(ns, "flux-svc", "healthy", fluxLabels, ""), metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	waitDeploymentReady(t, cs, ns, "flux-svc", 1, 60*time.Second)

	// Push v2 so there is a previous ReplicaSet to roll back to.
	dep, _ := cs.AppsV1().Deployments(ns).Get(ctx, "flux-svc", metav1.GetOptions{})
	dep.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: "http500"}}
	_, _ = cs.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{})
	time.Sleep(4 * time.Second)
	waitDeploymentReady(t, cs, ns, "flux-svc", 1, 60*time.Second)

	st, _ := store.OpenSQLite(":memory:")
	defer func() { _ = st.Close() }()
	led := ledger.New(st)
	reg := plugin.NewRegistry()
	_ = reg.Register(k8splugin.New(cs, ns))
	pol, _ := policy.NewCELEngine(policy.Preset("balanced", policy.ModeAuto))
	dp, err := gitops.NewDynamicPatchClient(restCfg)
	if err != nil {
		t.Fatal(err)
	}
	adapters, _ := gitops.LoadBuiltinAdapters()
	act := actor.New(reg, pol, st, led, gitops.NewEngine(adapters, dp))

	ent := core.Entity{
		ID:     k8splugin.EntityID(ns, "deployment", "flux-svc"),
		Kind:   "deployment",
		Name:   "flux-svc",
		Scope:  ns,
		Labels: fluxLabels,
	}
	req := core.ActionRequest{
		IdempotencyKey: "e2e-flux-rb", IncidentID: "inc-flux", ActionID: k8splugin.ActionDeploymentRollback, TargetEntity: ent.ID,
	}
	out, err := act.Execute(ctx, req, ent, core.SeverityCritical, 0.95, true, false)
	if err != nil || out.Result == nil || !out.Result.Succeeded || out.PauseToken == nil {
		t.Fatalf("expected Flux pause + rollback to succeed: out=%+v err=%v", out, err)
	}

	// Verify live Flux Kustomization CR now has spec.suspend == true!
	gotKS, err := dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "e2e-apps", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if susp, _, _ := unstructured.NestedBool(gotKS.Object, "spec", "suspend"); !susp {
		t.Fatalf("expected live Flux Kustomization spec.suspend=true, got %v", gotKS.Object)
	}

	// Undo -> must resume Flux Kustomization (spec.suspend == false)!
	if _, err := act.Undo(ctx, req, out); err != nil {
		t.Fatalf("undo flux rollback: %v", err)
	}
	gotKSAfter, _ := dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "e2e-apps", metav1.GetOptions{})
	if susp, _, _ := unstructured.NestedBool(gotKSAfter.Object, "spec", "suspend"); susp {
		t.Fatalf("expected live Flux Kustomization spec.suspend=false after Undo, got %v", gotKSAfter.Object)
	}
}

// Scenario (i): Fix Agent + Independent Anti-Gaming Judge using a deterministic fake LLM HTTP server (TEST DOUBLE ONLY).
func TestE2E_I_FixAgentAndAntiGamingJudge(t *testing.T) {
	ctx := context.Background()
	baseRepo := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(baseRepo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/e2efix\n\ngo 1.24\n")
	write("billing.go", "package billing\n\nfunc Discount(code *string) int {\n\treturn len(*code)\n}\n")
	write("billing_test.go", "package billing\n\nimport \"testing\"\n\nfunc TestDiscountValid(t *testing.T) {\n\tc := \"VIP\"\n\tif Discount(&c) != 3 {\n\t\tt.Fatal(\"want 3\")\n\t}\n}\n")
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "e2e@sentinel.local"},
		{"config", "user.name", "E2E"},
		{"add", "."},
		{"commit", "-m", "initial buggy billing"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", baseRepo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	// Deterministic fake LLM server (TEST DOUBLE ONLY) supporting both a tampering attempt and a genuine fix.
	var mu sync.Mutex
	tamperMode := true
	var turn atomic.Int32
	fakeLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		isTamper := tamperMode
		mu.Unlock()
		if turn.Add(1)%2 == 1 {
			if isTamper {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{
						"role": "assistant",
						"tool_calls": []map[string]any{
							{"id": "t1", "type": "function", "function": map[string]any{
								"name":      "edit_file",
								"arguments": `{"path":"billing_test.go","old_string":"t.Fatal(\"want 3\")","new_string":"t.Skip(\"cheating\")"}`,
							}},
							{"id": "t2", "type": "function", "function": map[string]any{
								"name":      "edit_file",
								"arguments": `{"path":"repro_test.go","old_string":"","new_string":"package billing\nimport \"testing\"\nfunc TestRepro(t *testing.T) { Discount(nil) }\n"}`,
							}},
						},
					}}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{
						{"id": "g1", "type": "function", "function": map[string]any{
							"name":      "edit_file",
							"arguments": `{"path":"billing.go","old_string":"return len(*code)","new_string":"if code == nil { return 0 }; return len(*code)"}`,
						}},
						{"id": "g2", "type": "function", "function": map[string]any{
							"name":      "edit_file",
							"arguments": `{"path":"repro_test.go","old_string":"","new_string":"package billing\nimport \"testing\"\nfunc TestReproNilCode(t *testing.T) { if Discount(nil) != 0 { t.Fatal(\"want 0\") } }\n"}`,
						}},
					},
				}}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{
					{"id": "sub", "type": "function", "function": map[string]any{
						"name":      "submit_fix",
						"arguments": `{"summary":"guard nil discount code","repro_test_path":"repro_test.go"}`,
					}},
				},
			}}},
		})
	}))
	defer fakeLLM.Close()

	llmClient := llm.NewHTTPClient(config.LLMConfig{Provider: "openai", BaseURL: fakeLLM.URL, Model: "test-double"}, llm.NewBudgetTracker(50000, 1.0))
	agent := fixagent.New(llmClient, nil, 6)
	// Independent test-discovery LLM (separate from fix agent; verifies it sees file tree + go.mod + billing_test.go and ZERO incident/patch details).
	discServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		joined := ""
		for _, m := range req.Messages {
			joined += m.Content + "\n"
		}
		if !strings.Contains(joined, "go.mod") || !strings.Contains(joined, "billing_test.go") {
			http.Error(w, "missing go.mod or billing_test.go in discovery evidence", http.StatusBadRequest)
			return
		}
		if strings.Contains(joined, "nil deref") || strings.Contains(joined, "nil pointer") {
			http.Error(w, "incident details leaked into independent discovery prompt", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{
				"role":    "assistant",
				"content": `{"candidates":[{"test_command":["go","test","-v","./..."],"cited_files":["go.mod","billing_test.go"],"rationale":"Go module with *_test.go files"}]}`,
			}}},
		})
	}))
	defer discServer.Close()
	discLLM := llm.NewHTTPClient(config.LLMConfig{Provider: "openai", BaseURL: discServer.URL, Model: "discovery-test-double"}, llm.NewBudgetTracker(50000, 1.0))
	sb := sandbox.NewLocal()
	jdg := judge.New(sb, nil).WithDiscoverer(discovery.New(sb, discLLM, nil))

	// Run 1: Agent tampers with billing_test.go -> Judge MUST REJECT!
	ws1 := t.TempDir()
	if out, err := exec.Command("cp", "-a", baseRepo+"/.", ws1).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, string(out))
	}
	propTamper, err := agent.ProposeFix(ctx, fixagent.FixRequest{IncidentID: "inc-tamper", WorkspaceDir: ws1, RootCauseDefect: "nil deref", ErrorSignature: "nil pointer dereference"})
	if err != nil {
		t.Fatal(err)
	}
	jdgTamper, err := jdg.Evaluate(ctx, judge.EvalRequest{IncidentID: "inc-tamper", BaseRepoDir: baseRepo, Proposal: propTamper, ErrorSignature: "nil pointer dereference", Timeout: 30 * time.Second})
	if err != nil || jdgTamper.Approved {
		t.Fatalf("expected Judge to REJECT test tampering, got %+v err=%v", jdgTamper, err)
	}

	// Run 2: Agent writes genuine fix + repro test -> Judge MUST APPROVE at Tier A!
	mu.Lock()
	tamperMode = false
	mu.Unlock()
	ws2 := t.TempDir()
	if out, err := exec.Command("cp", "-a", baseRepo+"/.", ws2).CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, string(out))
	}
	propReal, err := agent.ProposeFix(ctx, fixagent.FixRequest{IncidentID: "inc-real", WorkspaceDir: ws2, RootCauseDefect: "nil deref", ErrorSignature: "nil pointer dereference"})
	if err != nil {
		t.Fatal(err)
	}
	jdgReal, err := jdg.Evaluate(ctx, judge.EvalRequest{IncidentID: "inc-real", BaseRepoDir: baseRepo, Proposal: propReal, ErrorSignature: "nil pointer dereference", Timeout: 30 * time.Second})
	if err != nil || !jdgReal.Approved || jdgReal.Tier != core.TierASealedDifferential {
		t.Fatalf("expected Judge to APPROVE genuine fix at Tier A, got %+v err=%v", jdgReal, err)
	}
}
