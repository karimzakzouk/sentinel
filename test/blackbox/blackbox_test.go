//go:build blackbox

package blackbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

type bbEnv struct {
	kc         k8s.Interface
	dyn        dynamic.Interface
	apiURL     string
	webhookURL string
	gitURL     string
	http       *http.Client
}

func setupBB(t *testing.T) *bbEnv {
	t.Helper()
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	restCfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	kc, err := k8s.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("k8s client: %v", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("dynamic client: %v", err)
	}
	apiURL := os.Getenv("SENTINEL_API_URL")
	if apiURL == "" {
		apiURL = "http://127.0.0.1:18080"
	}
	webhookURL := os.Getenv("WEBHOOK_SINK_URL")
	if webhookURL == "" {
		webhookURL = "http://127.0.0.1:18081"
	}
	gitURL := os.Getenv("GIT_SERVER_URL")
	if gitURL == "" {
		gitURL = "http://127.0.0.1:18082"
	}
	return &bbEnv{
		kc:         kc,
		dyn:        dyn,
		apiURL:     strings.TrimRight(apiURL, "/"),
		webhookURL: strings.TrimRight(webhookURL, "/"),
		gitURL:     strings.TrimRight(gitURL, "/"),
		http:       &http.Client{Timeout: 10 * time.Second},
	}
}

func (b *bbEnv) listIncidents(t *testing.T) []core.Incident {
	t.Helper()
	resp, err := b.http.Get(b.apiURL + "/api/v1/incidents")
	if err != nil {
		t.Fatalf("GET /api/v1/incidents: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var payload struct {
		Incidents []core.Incident `json:"incidents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode incidents: %v", err)
	}
	return payload.Incidents
}

func (b *bbEnv) waitIncident(t *testing.T, entityID core.EntityID, timeout time.Duration, pred func(core.Incident) bool) core.Incident {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last core.Incident
	var found bool
	for time.Now().Before(deadline) {
		for _, inc := range b.listIncidents(t) {
			if inc.EntityID == entityID {
				last = inc
				found = true
				if pred(inc) {
					return inc
				}
			}
		}
		time.Sleep(1500 * time.Millisecond)
	}
	if found {
		t.Fatalf("timed out waiting for incident on %s to satisfy condition; last state=%s verdict=%+v ver=%+v inv=%+v",
			entityID, last.State, last.PolicyVerdict, last.Verification, last.Investigation)
	}
	t.Fatalf("timed out waiting for ANY incident on %s", entityID)
	return core.Incident{}
}

func (b *bbEnv) assertLedgerValid(t *testing.T) {
	t.Helper()
	resp, err := b.http.Get(b.apiURL + "/api/v1/ledger/verify")
	if err != nil {
		t.Fatalf("GET /api/v1/ledger/verify: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Valid   bool  `json:"valid"`
		Entries int64 `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode ledger verify: %v", err)
	}
	if !out.Valid || out.Entries == 0 {
		t.Fatalf("ledger verify failed: %+v", out)
	}
}

func (b *bbEnv) webhookEvents(t *testing.T) []map[string]any {
	t.Helper()
	resp, err := b.http.Get(b.webhookURL + "/events")
	if err != nil {
		t.Fatalf("GET webhook /events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var evs []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&evs)
	return evs
}

func (b *bbEnv) deployApp(t *testing.T, ctx context.Context, ns, name, mode, memLimit, cmRef string) {
	t.Helper()
	replicas := int32(1)
	c := corev1.Container{
		Name:            "app",
		Image:           "sentinel-testapp:blackbox",
		ImagePullPolicy: corev1.PullNever,
		Ports:           []corev1.ContainerPort{{ContainerPort: 8081}},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8081)}},
			InitialDelaySeconds: 1,
			PeriodSeconds:       1,
		},
	}
	if cmRef != "" {
		c.EnvFrom = []corev1.EnvFromSource{{
			ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: cmRef}},
		}}
	} else {
		c.Env = []corev1.EnvVar{{Name: "MODE", Value: mode}}
	}
	if memLimit != "" {
		c.Resources = corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(memLimit)},
		}
	}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{c}},
			},
		},
	}
	if _, err := b.kc.AppsV1().Deployments(ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create deployment %s/%s: %v", ns, name, err)
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports:    []corev1.ServicePort{{Port: 8081, TargetPort: intstr.FromInt(8081)}},
		},
	}
	_, _ = b.kc.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{})
	b.waitDeploymentReady(t, ctx, ns, name, 60*time.Second)
}

func (b *bbEnv) deployLoadgen(t *testing.T, ctx context.Context, ns, appName string) {
	t.Helper()
	replicas := int32(1)
	lgName := appName + "-loadgen"
	target := fmt.Sprintf("http://%s.%s.svc.cluster.local:8081/checkout", appName, ns)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: lgName, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": lgName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": lgName}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "loadgen",
						Image:           "sentinel-bb-helper:blackbox",
						ImagePullPolicy: corev1.PullNever,
						Env: []corev1.EnvVar{
							{Name: "HELPER_MODE", Value: "loadgen"},
							{Name: "TARGET_URL", Value: target},
						},
					}},
				},
			},
		},
	}
	if _, err := b.kc.AppsV1().Deployments(ns).Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create loadgen %s/%s: %v", ns, lgName, err)
	}
	b.waitDeploymentReady(t, ctx, ns, lgName, 45*time.Second)
}

func (b *bbEnv) waitDeploymentReady(t *testing.T, ctx context.Context, ns, name string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d, err := b.kc.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil && d.Status.ReadyReplicas >= 1 && d.Status.ObservedGeneration == d.Generation {
			return
		}
		time.Sleep(1 * time.Second)
	}
	t.Fatalf("deployment %s/%s did not become ready in %s", ns, name, timeout)
}

func (b *bbEnv) updateAppMode(t *testing.T, ctx context.Context, ns, name, mode, memLimit string) {
	t.Helper()
	d, err := b.kc.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get deployment %s/%s: %v", ns, name, err)
	}
	d.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: mode}}
	if memLimit != "" {
		d.Spec.Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse(memLimit),
		}
	}
	if _, err := b.kc.AppsV1().Deployments(ns).Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update deployment %s/%s: %v", ns, name, err)
	}
}

func TestBlackBox_1_CrashLoopAutoRollbackAndBlameVsDecoy(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	// Deploy healthy web-crash + real loadgen in bb-auto (which has SentinelPolicy defaultMode=auto).
	b.deployApp(t, ctx, "bb-auto", "web-crash", "healthy", "", "")
	b.deployLoadgen(t, ctx, "bb-auto", "web-crash")

	// Deploy decoy unrelated app + decoy unrelated ConfigMap right before breaking web-crash.
	b.deployApp(t, ctx, "bb-auto", "decoy-app", "healthy", "", "")
	decoyCM, err := b.kc.CoreV1().ConfigMaps("bb-auto").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "decoy-cm", Namespace: "bb-auto"},
		Data:       map[string]string{"KEY": "v1"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	decoyCM.Data["KEY"] = "v2-decoy"
	_, _ = b.kc.CoreV1().ConfigMaps("bb-auto").Update(ctx, decoyCM, metav1.UpdateOptions{})
	b.updateAppMode(t, ctx, "bb-auto", "decoy-app", "healthy", "")

	// Now break web-crash -> CrashLoopBackOff!
	b.updateAppMode(t, ctx, "bb-auto", "web-crash", "crash", "")

	targetID := core.EntityID("k8s://bb-auto/deployment/web-crash")
	inc := b.waitIncident(t, targetID, 120*time.Second, func(i core.Incident) bool {
		return i.State == core.IncidentResolved
	})

	// Verify blame is web-crash (NOT decoy-app or decoy-cm).
	if inc.Investigation == nil || inc.Investigation.TriggerChange == nil {
		t.Fatalf("expected trigger_change on incident, got %+v", inc.Investigation)
	}
	if inc.Investigation.TriggerChange.EntityID != targetID {
		t.Fatalf("expected blame on %s, got %s (decoy leak!)", targetID, inc.Investigation.TriggerChange.EntityID)
	}
	if inc.PolicyVerdict == nil || inc.PolicyVerdict.Decision != "allow" {
		t.Fatalf("expected policy allow, got %+v", inc.PolicyVerdict)
	}
	if inc.Verification == nil || !inc.Verification.Passed {
		t.Fatalf("expected passed verification, got %+v", inc.Verification)
	}

	// Verify Kubernetes Deployment actually rolled back to MODE=healthy.
	d, err := b.kc.AppsV1().Deployments("bb-auto").Get(ctx, "web-crash", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "healthy" {
		t.Fatalf("expected Deployment rolled back to MODE=healthy, got %q", got)
	}

	// Verify ledger chain + webhook notification received.
	b.assertLedgerValid(t)
	evs := b.webhookEvents(t)
	var sawWebhook bool
	for _, ev := range evs {
		if ev["incident_id"] == inc.ID {
			sawWebhook = true
		}
	}
	if !sawWebhook {
		t.Fatalf("expected webhook notification for incident %s, got %d events", inc.ID, len(evs))
	}
}

func TestBlackBox_2_ReadyButErrorsUnderTraffic(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	b.deployApp(t, ctx, "bb-auto", "web-traffic", "healthy", "", "")
	b.deployLoadgen(t, ctx, "bb-auto", "web-traffic")
	time.Sleep(5 * time.Second) // let prober build healthy baseline

	// Roll out MODE=http500: /healthz stays 200 (Ready!), /checkout returns 500!
	b.updateAppMode(t, ctx, "bb-auto", "web-traffic", "http500", "")

	targetID := core.EntityID("k8s://bb-auto/deployment/web-traffic")
	inc := b.waitIncident(t, targetID, 120*time.Second, func(i core.Incident) bool {
		return i.State == core.IncidentResolved
	})
	if inc.Verification == nil || !inc.Verification.Passed {
		t.Fatalf("expected real-traffic verification pass, got %+v", inc.Verification)
	}
	d, _ := b.kc.AppsV1().Deployments("bb-auto").Get(ctx, "web-traffic", metav1.GetOptions{})
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "healthy" {
		t.Fatalf("expected web-traffic rolled back to healthy, got %q", got)
	}
	b.assertLedgerValid(t)
}

func TestBlackBox_3_ConfigMapChangeBlamed(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	cm, err := b.kc.CoreV1().ConfigMaps("bb-auto").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "web-cfg-cm", Namespace: "bb-auto"},
		Data:       map[string]string{"MODE": "healthy"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	decoy, err := b.kc.CoreV1().ConfigMaps("bb-auto").Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "decoy-cm2", Namespace: "bb-auto"},
		Data:       map[string]string{"FOO": "bar"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b.deployApp(t, ctx, "bb-auto", "web-cfg", "", "", "web-cfg-cm")
	time.Sleep(3 * time.Second)

	// Edit decoy ConfigMap, then edit web-cfg-cm to MODE=crash and restart web-cfg.
	decoy.Data["FOO"] = "baz"
	_, _ = b.kc.CoreV1().ConfigMaps("bb-auto").Update(ctx, decoy, metav1.UpdateOptions{})
	cm.Data["MODE"] = "crash"
	if _, err := b.kc.CoreV1().ConfigMaps("bb-auto").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1 * time.Second)
	d, err := b.kc.AppsV1().Deployments("bb-auto").Get(ctx, "web-cfg", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec.Template.Annotations == nil {
		d.Spec.Template.Annotations = map[string]string{}
	}
	d.Spec.Template.Annotations["sentinel.io/restartedAt"] = time.Now().UTC().Format(time.RFC3339)
	if _, err := b.kc.AppsV1().Deployments("bb-auto").Update(ctx, d, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	targetID := core.EntityID("k8s://bb-auto/deployment/web-cfg")
	inc := b.waitIncident(t, targetID, 90*time.Second, func(i core.Incident) bool {
		return i.Investigation != nil && i.Investigation.TriggerChange != nil
	})
	wantCM := core.EntityID("k8s://bb-auto/configmap/web-cfg-cm")
	if inc.Investigation.TriggerChange.EntityID != wantCM || inc.Investigation.TriggerChange.Kind != "config_hash" {
		t.Fatalf("expected blame on %s (config_hash), got %+v", wantCM, inc.Investigation.TriggerChange)
	}
}

func TestBlackBox_4_OOMKilledAutoRollback(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	b.deployApp(t, ctx, "bb-auto", "web-oom", "healthy", "128Mi", "")
	b.deployLoadgen(t, ctx, "bb-auto", "web-oom")
	time.Sleep(3 * time.Second)

	// Lower memory limit to 16Mi + MODE=oom -> real kernel cgroup OOMKilled!
	b.updateAppMode(t, ctx, "bb-auto", "web-oom", "oom", "16Mi")

	targetID := core.EntityID("k8s://bb-auto/deployment/web-oom")
	inc := b.waitIncident(t, targetID, 120*time.Second, func(i core.Incident) bool {
		return i.State == core.IncidentResolved
	})
	if inc.Verification == nil || !inc.Verification.Passed {
		t.Fatalf("expected OOM rollback verified, got %+v", inc.Verification)
	}
	d, _ := b.kc.AppsV1().Deployments("bb-auto").Get(ctx, "web-oom", metav1.GetOptions{})
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "healthy" {
		t.Fatalf("expected web-oom rolled back to healthy, got %q", got)
	}
}

func TestBlackBox_5_ObserveModeNoAction(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	// bb-observe has NO SentinelPolicy CR -> stays in cluster default observe mode.
	b.deployApp(t, ctx, "bb-observe", "obs-app", "healthy", "", "")
	time.Sleep(2 * time.Second)
	b.updateAppMode(t, ctx, "bb-observe", "obs-app", "crash", "")

	targetID := core.EntityID("k8s://bb-observe/deployment/obs-app")
	inc := b.waitIncident(t, targetID, 90*time.Second, func(i core.Incident) bool {
		return i.PolicyVerdict != nil
	})
	if inc.PolicyVerdict.Decision != "observe" || inc.State != core.IncidentOpen {
		t.Fatalf("expected observe/open in bb-observe, got state=%s verdict=%+v", inc.State, inc.PolicyVerdict)
	}
	d, _ := b.kc.AppsV1().Deployments("bb-observe").Get(ctx, "obs-app", metav1.GetOptions{})
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "crash" {
		t.Fatalf("observe mode must NOT roll back deployment, but MODE=%q", got)
	}
}

func TestBlackBox_6_ProtectedNamespaceDeny(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	// Even if someone applies a SentinelPolicy CR with defaultMode=auto in "db", base deny MUST win.
	b.deployApp(t, ctx, "db", "db-app", "healthy", "", "")
	time.Sleep(2 * time.Second)
	b.updateAppMode(t, ctx, "db", "db-app", "crash", "")

	targetID := core.EntityID("k8s://db/deployment/db-app")
	inc := b.waitIncident(t, targetID, 90*time.Second, func(i core.Incident) bool {
		return i.PolicyVerdict != nil
	})
	if inc.PolicyVerdict.Decision != "deny" || inc.State != core.IncidentEscalated {
		t.Fatalf("expected deny/escalated in protected db namespace, got state=%s verdict=%+v", inc.State, inc.PolicyVerdict)
	}
	d, _ := b.kc.AppsV1().Deployments("db").Get(ctx, "db-app", metav1.GetOptions{})
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "crash" {
		t.Fatalf("protected namespace must NOT be rolled back, but MODE=%q", got)
	}
}

func TestBlackBox_7_ZeroTrafficSilencedFailsVerification(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	// Deploy web-silenced with NO load generator (measured traffic RPS < 1.0 floor!).
	b.deployApp(t, ctx, "bb-auto", "web-silenced", "healthy", "", "")
	time.Sleep(2 * time.Second)
	b.updateAppMode(t, ctx, "bb-auto", "web-silenced", "crash", "")

	targetID := core.EntityID("k8s://bb-auto/deployment/web-silenced")
	// Sentinel rolls it back, but autonomous verification MUST FAIL because real measured traffic is below floor!
	inc := b.waitIncident(t, targetID, 120*time.Second, func(i core.Incident) bool {
		return i.Verification != nil
	})
	if inc.Verification.Passed || inc.State != core.IncidentEscalated {
		t.Fatalf("expected verification to FAIL (escalated) when loadgen is stopped / zero traffic, got state=%s ver=%+v", inc.State, inc.Verification)
	}
}

func TestBlackBox_8_RealFluxGitOpsSuspendRollbackAndUndo(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	// Wait for real Flux source-controller + kustomize-controller to reconcile healthy flux-app from in-cluster Git repo.
	b.waitDeploymentReady(t, ctx, "bb-flux", "flux-app", 120*time.Second)
	b.deployLoadgen(t, ctx, "bb-flux", "flux-app")
	time.Sleep(4 * time.Second)

	// Push a REAL broken Git commit (MODE=crash) to our in-cluster Git HTTP server!
	resp, err := b.http.Post(b.gitURL+"/set-mode?mode=crash", "text/plain", nil)
	if err != nil {
		t.Fatalf("POST gitserver /set-mode?mode=crash: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Wait for real Flux to reconcile the broken commit and Sentinel to suspend Flux + roll back + verify!
	targetID := core.EntityID("k8s://bb-flux/deployment/flux-app")
	inc := b.waitIncident(t, targetID, 150*time.Second, func(i core.Incident) bool {
		return i.State == core.IncidentResolved
	})

	// Verify real Flux Kustomization is suspended (spec.suspend == true) so Flux did NOT revert the rollback!
	ksGVR := schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	ks, err := b.dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "bb-flux-app", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Flux Kustomization: %v", err)
	}
	suspended, _, _ := unstructured.NestedBool(ks.Object, "spec", "suspend")
	if !suspended {
		t.Fatalf("expected Flux Kustomization spec.suspend == true after Sentinel rollback")
	}

	// Wait across a full Flux 10s reconciliation interval and prove Deployment stays healthy!
	time.Sleep(12 * time.Second)
	d, err := b.kc.AppsV1().Deployments("bb-flux").Get(ctx, "flux-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "healthy" {
		t.Fatalf("expected flux-app to remain rolled back to healthy while Flux is suspended, got %q", got)
	}

	// Call POST /api/v1/incidents/{id}/undo and prove Sentinel resumes Flux (spec.suspend == false)!
	undoResp, err := b.http.Post(b.apiURL+"/api/v1/incidents/"+inc.ID+"/undo", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /undo: %v", err)
	}
	defer func() { _ = undoResp.Body.Close() }()
	if undoResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(undoResp.Body)
		t.Fatalf("POST /undo status=%d body=%s", undoResp.StatusCode, string(body))
	}
	ksAfter, err := b.dyn.Resource(ksGVR).Namespace("flux-system").Get(ctx, "bb-flux-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	suspendedAfter, _, _ := unstructured.NestedBool(ksAfter.Object, "spec", "suspend")
	if suspendedAfter {
		t.Fatalf("expected Flux Kustomization spec.suspend == false after undo")
	}
}

func TestBlackBox_9_LiveInClusterSandboxWithCalicoNetworkPolicy(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)
	client := &http.Client{Timeout: 120 * time.Second}

	// runViaSentinel drives the sandbox ONLY through the installed Sentinel's API.
	// While the run is in flight it observes cluster state created by Sentinel itself.
	type runResp struct {
		Driver string `json:"driver"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		}
		Error string `json:"error"`
	}
	runViaSentinel := func(runID, script string, egress bool) (runResp, bool, bool) {
		body, _ := json.Marshal(map[string]any{
			"run_id": runID, "image": "sentinel-bb-helper:blackbox",
			"command": []string{"/bin/sh", "-c", script}, "timeout": int64(60 * time.Second), "network_egress": egress,
		})
		type outcome struct {
			status int
			rr     runResp
			err    error
		}
		done := make(chan outcome, 1)
		go func() {
			resp, err := client.Post(b.apiURL+"/api/v1/sandbox/runs", "application/json", strings.NewReader(string(body)))
			if err != nil {
				done <- outcome{err: err}
				return
			}
			defer func() { _ = resp.Body.Close() }()
			var rr runResp
			_ = json.NewDecoder(resp.Body).Decode(&rr)
			done <- outcome{status: resp.StatusCode, rr: rr}
		}()
		nsName := "sentinel-sbx-" + runID
		sawPod, sawDenyPolicy := false, false
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if pods, err := b.kc.CoreV1().Pods(nsName).List(ctx, metav1.ListOptions{}); err == nil && len(pods.Items) > 0 {
				sawPod = true
			}
			if nps, err := b.kc.NetworkingV1().NetworkPolicies(nsName).List(ctx, metav1.ListOptions{}); err == nil {
				for _, np := range nps.Items {
					for _, pt := range np.Spec.PolicyTypes {
						if pt == "Egress" && len(np.Spec.Egress) == 0 {
							sawDenyPolicy = true
						}
					}
				}
			}
			select {
			case o := <-done:
				if o.err != nil {
					t.Fatalf("POST /api/v1/sandbox/runs: %v", o.err)
				}
				if o.status != http.StatusOK {
					t.Fatalf("POST /api/v1/sandbox/runs status=%d error=%q", o.status, o.rr.Error)
				}
				return o.rr, sawPod, sawDenyPolicy
			case <-time.After(150 * time.Millisecond):
			}
		}
		t.Fatalf("sandbox run %s did not finish", runID)
		return runResp{}, false, false
	}

	// 1. Command inside Sentinel's sealed k8s sandbox must succeed; Sentinel must create the
	//    ephemeral namespace pod and a deny-all-egress NetworkPolicy.
	okRes, sawPod, sawDeny := runViaSentinel("calico-ok", "echo sandbox-sealed-ok; sleep 6", false)
	if okRes.Driver != "sandbox-k8s" {
		t.Fatalf("expected installed Sentinel to use sandbox-k8s driver, got %q", okRes.Driver)
	}
	if okRes.Result.ExitCode != 0 || !strings.Contains(okRes.Result.Stdout, "sandbox-sealed-ok") {
		t.Fatalf("expected sealed sandbox local command to succeed, got %+v", okRes)
	}
	if !sawPod || !sawDeny {
		t.Fatalf("expected Sentinel-created sandbox pod and deny-all-egress NetworkPolicy in sentinel-sbx-calico-ok (pod=%v policy=%v)", sawPod, sawDeny)
	}

	// 2. Outbound egress from the sealed sandbox MUST be blocked by Calico.
	egressRes, _, sawDeny2 := runViaSentinel("calico-deny", "wget -T 3 -qO- http://webhook-sink.sentinel-system.svc.cluster.local:8080/healthz; rc=$?; sleep 4; exit $rc", false)
	if !sawDeny2 {
		t.Fatalf("expected deny-all-egress NetworkPolicy in sentinel-sbx-calico-deny")
	}
	if egressRes.Result.ExitCode == 0 {
		t.Fatalf("SECURITY FAILURE: sealed sandbox pod reached webhook-sink despite deny-all-egress NetworkPolicy! stdout=%q", egressRes.Result.Stdout)
	}

	// 3. Control: the same egress request with network_egress=true (no deny policy) must succeed,
	//    proving the block above is the NetworkPolicy and not a broken network or DNS.
	openRes, _, sawDeny3 := runViaSentinel("calico-open", "wget -T 5 -qO- http://webhook-sink.sentinel-system.svc.cluster.local:8080/healthz", true)
	if sawDeny3 {
		t.Fatalf("did not expect deny-all-egress NetworkPolicy when network_egress=true")
	}
	if openRes.Result.ExitCode != 0 {
		t.Fatalf("control run with egress allowed could not reach webhook-sink (exit=%d stdout=%q); egress-block assertion would be meaningless", openRes.Result.ExitCode, openRes.Result.Stdout)
	}
}

func TestBlackBox_10_RealArgoCDAutoSyncPauseRollbackAndUndo(t *testing.T) {
	ctx := context.Background()
	b := setupBB(t)

	// Wait for real Argo CD application-controller + repo-server to reconcile healthy argo-app from in-cluster Git repo.
	b.waitDeploymentReady(t, ctx, "bb-argocd", "argo-app", 150*time.Second)
	b.deployLoadgen(t, ctx, "bb-argocd", "argo-app")
	time.Sleep(4 * time.Second)

	// Push a REAL broken Git commit (MODE=crash) for Argo CD to our in-cluster Git HTTP server!
	resp, err := b.http.Post(b.gitURL+"/set-mode?target=argo&mode=crash", "text/plain", nil)
	if err != nil {
		t.Fatalf("POST gitserver /set-mode?target=argo&mode=crash: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Wait for real Argo CD to sync the broken commit and Sentinel to pause Argo CD auto-sync + roll back + verify!
	targetID := core.EntityID("k8s://bb-argocd/deployment/argo-app")
	inc := b.waitIncident(t, targetID, 180*time.Second, func(i core.Incident) bool {
		return i.State == core.IncidentResolved
	})

	// Verify real Argo CD Application has spec.syncPolicy.automated paused (nil/removed) so Argo CD did NOT self-heal it back!
	appGVR := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}
	appObj, err := b.dyn.Resource(appGVR).Namespace("argocd").Get(ctx, "bb-argo-app", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Argo CD Application: %v", err)
	}
	automated, found, _ := unstructured.NestedMap(appObj.Object, "spec", "syncPolicy", "automated")
	if found && len(automated) > 0 {
		t.Fatalf("expected Argo CD Application spec.syncPolicy.automated to be paused (nil), got %+v", automated)
	}

	// Wait across a full Argo CD 10s reconciliation interval and prove Deployment stays healthy!
	time.Sleep(13 * time.Second)
	d, err := b.kc.AppsV1().Deployments("bb-argocd").Get(ctx, "argo-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Spec.Template.Spec.Containers[0].Env[0].Value; got != "healthy" {
		t.Fatalf("expected argo-app to remain rolled back to healthy while Argo CD auto-sync is paused, got %q", got)
	}

	// Call POST /api/v1/incidents/{id}/undo and prove Sentinel resumes Argo CD auto-sync (prune+selfHeal)!
	undoResp, err := b.http.Post(b.apiURL+"/api/v1/incidents/"+inc.ID+"/undo", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /undo: %v", err)
	}
	defer func() { _ = undoResp.Body.Close() }()
	if undoResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(undoResp.Body)
		t.Fatalf("POST /undo status=%d body=%s", undoResp.StatusCode, string(body))
	}
	appAfter, err := b.dyn.Resource(appGVR).Namespace("argocd").Get(ctx, "bb-argo-app", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	selfHeal, _, _ := unstructured.NestedBool(appAfter.Object, "spec", "syncPolicy", "automated", "selfHeal")
	if !selfHeal {
		t.Fatalf("expected Argo CD Application spec.syncPolicy.automated.selfHeal == true after undo, got %+v", appAfter.Object["spec"])
	}
}

// Scenario 10: StatefulSet rollout crash -> Sentinel discovers StatefulSet via API/ownerReferences,
// rolls back via ControllerRevision history, and verifies recovery under live traffic.
func TestBlackBox_Scenario10_StatefulSetCrashRollbackAndVerify(t *testing.T) {
	b := setupBB(t)
	ctx := context.Background()
	ns, name := "bb-auto", "sts-crash"
	replicas := int32(1)

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: name,
			Replicas:    &replicas,
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "app",
						Image:           "sentinel-testapp:blackbox",
						ImagePullPolicy: corev1.PullNever,
						Env:             []corev1.EnvVar{{Name: "MODE", Value: "healthy"}},
						Ports:           []corev1.ContainerPort{{ContainerPort: 8081}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler:        corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8081)}},
							InitialDelaySeconds: 1,
							PeriodSeconds:       1,
						},
					}},
				},
			},
		},
	}
	if _, err := b.kc.AppsV1().StatefulSets(ns).Create(ctx, sts, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create statefulset %s/%s: %v", ns, name, err)
	}
	_, _ = b.kc.CoreV1().Services(ns).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports:    []corev1.ServicePort{{Port: 8081, TargetPort: intstr.FromInt(8081)}},
		},
	}, metav1.CreateOptions{})

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := b.kc.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil && cur.Status.ReadyReplicas >= 1 {
			break
		}
		time.Sleep(1 * time.Second)
	}
	b.deployLoadgen(t, ctx, ns, name)
	time.Sleep(4 * time.Second)

	// Roll out crashing revision on StatefulSet
	cur, err := b.kc.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "MODE", Value: "crash"}}
	if _, err := b.kc.AppsV1().StatefulSets(ns).Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update statefulset to crash: %v", err)
	}

	targetID := core.EntityID("k8s://bb-auto/statefulset/sts-crash")
	inc := b.waitIncident(t, targetID, 120*time.Second, func(i core.Incident) bool {
		return i.State == core.IncidentResolved && i.Verification != nil && i.Verification.Passed
	})
	after, err := b.kc.AppsV1().StatefulSets(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Spec.Template.Spec.Containers[0].Env[0].Value; got != "healthy" {
		t.Fatalf("expected StatefulSet rolled back to MODE=healthy, got %q (incident=%+v)", got, inc)
	}
	b.assertLedgerValid(t)
}

// Scenario 11: Silent HTTP 502 under ClusterIP-direct traffic (no error logs, no /metrics,
// passing /healthz, no synthetic probe). Proves OBI eBPF golden-signals plugin detects the
// regression via learned baseline, blames the exact deploy, and does not alert on a healthy decoy.
func TestBlackBox_Scenario11_SilentHTTP502_eBPF(t *testing.T) {
	b := setupBB(t)
	ctx := context.Background()

	// 1. Wait for eBPF plugin to be active and healthy via /healthz.
	healthDeadline := time.Now().Add(90 * time.Second)
	var lastEbpfHealth string
	for time.Now().Before(healthDeadline) {
		resp, err := b.http.Get(b.apiURL + "/healthz")
		if err == nil {
			var h struct {
				Plugins map[string]string `json:"plugins"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&h)
			_ = resp.Body.Close()
			lastEbpfHealth = h.Plugins["ebpf"]
			if lastEbpfHealth == "ok" {
				break
			}
		}
		time.Sleep(2 * time.Second)
	}
	if lastEbpfHealth != "ok" {
		t.Fatalf("expected /healthz plugins.ebpf == ok, got %q", lastEbpfHealth)
	}

	// 2. Deploy silent-payments and healthy-decoy in bb-observe (ClusterIP-direct, no synthetic probe).
	ns := "bb-observe"
	targetName := "silent-payments"
	decoyName := "healthy-decoy"
	b.deployApp(t, ctx, ns, targetName, "healthy", "", "")
	b.deployApp(t, ctx, ns, decoyName, "healthy", "", "")
	b.deployLoadgen(t, ctx, ns, targetName)
	b.deployLoadgen(t, ctx, ns, decoyName)

	// 3. Let eBPF learn the healthy 0%-error baseline across >=3 scrape windows (5s each).
	time.Sleep(22 * time.Second)

	// 4. Roll out silent-payments to MODE=silent502 (returns 502 with zero logs while /healthz stays 200).
	b.updateAppMode(t, ctx, ns, targetName, "silent502", "")

	// 5. Assert Sentinel detects silent-payments via eBPF and blames the rollout.
	targetID := core.EntityID("k8s://bb-observe/deployment/" + targetName)
	inc := b.waitIncident(t, targetID, 90*time.Second, func(i core.Incident) bool {
		return i.Investigation != nil && i.Investigation.TriggerChange != nil
	})
	hasEbpf502 := false
	for _, s := range inc.Signals {
		if s.Labels["source"] == "ebpf" && s.Labels["status_code"] == "502" {
			hasEbpf502 = true
			break
		}
	}
	if !hasEbpf502 {
		t.Fatalf("expected incident %s to carry eBPF 502 signal, got signals=%+v", inc.ID, inc.Signals)
	}
	if inc.Investigation.TriggerChange.EntityID != targetID {
		t.Fatalf("expected blame on %s, got %+v", targetID, inc.Investigation.TriggerChange)
	}

	// 6. Assert healthy-decoy has zero incidents.
	decoyID := core.EntityID("k8s://bb-observe/deployment/" + decoyName)
	for _, other := range b.listIncidents(t) {
		if other.EntityID == decoyID {
			t.Fatalf("healthy decoy %s must not have any incidents, found %+v", decoyID, other)
		}
	}
	b.assertLedgerValid(t)
}
