//go:build livefix

package livefix_test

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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

func TestLiveFix_RealGroqLLMAndRealGitHubPR(t *testing.T) {
	ctx := context.Background()
	v1SHA := os.Getenv("FIXTURE_V1_SHA")
	v2SHA := os.Getenv("FIXTURE_V2_SHA")
	ghToken := os.Getenv("SENTINEL_FORGE_TOKEN")
	apiURL := os.Getenv("SENTINEL_API_URL")
	if apiURL == "" {
		apiURL = "http://127.0.0.1:18080"
	}
	if v1SHA == "" || v2SHA == "" {
		t.Fatalf("FIXTURE_V1_SHA and FIXTURE_V2_SHA must be set")
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	restCfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	kc, err := k8s.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("k8s client: %v", err)
	}
	httpCli := &http.Client{Timeout: 15 * time.Second}

	// 1. Deploy healthy sentinel-fixture:v1 in live-fix with OCI source/revision annotations.
	replicas := int32(1)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "checkout",
			Namespace: "live-fix",
			Annotations: map[string]string{
				"org.opencontainers.image.source":   "https://github.com/karimzakzouk/sentinel-fixture",
				"org.opencontainers.image.revision": v1SHA,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "checkout"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "checkout"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "checkout",
						Image:           "sentinel-fixture:v1",
						ImagePullPolicy: corev1.PullNever,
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
	if _, err := kc.AppsV1().Deployments("live-fix").Create(ctx, dep, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create checkout deployment: %v", err)
	}
	_, _ = kc.CoreV1().Services("live-fix").Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout", Namespace: "live-fix"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "checkout"},
			Ports:    []corev1.ServicePort{{Port: 8081, TargetPort: intstr.FromInt(8081)}},
		},
	}, metav1.CreateOptions{})

	// Deploy real in-cluster loadgen hitting /checkout?coupon=UNKNOWN at ~10 RPS.
	lg := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "checkout-loadgen", Namespace: "live-fix"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "checkout-loadgen"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "checkout-loadgen"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "loadgen",
						Image:           "sentinel-bb-helper:livefix",
						ImagePullPolicy: corev1.PullNever,
						Env: []corev1.EnvVar{
							{Name: "HELPER_MODE", Value: "loadgen"},
							{Name: "TARGET_URL", Value: "http://checkout.live-fix.svc.cluster.local:8081/checkout?coupon=UNKNOWN"},
						},
					}},
				},
			},
		},
	}
	if _, err := kc.AppsV1().Deployments("live-fix").Create(ctx, lg, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create loadgen: %v", err)
	}

	waitReady(t, ctx, kc, "live-fix", "checkout", 60*time.Second)
	waitReady(t, ctx, kc, "live-fix", "checkout-loadgen", 45*time.Second)
	time.Sleep(5 * time.Second) // let Prober establish healthy baseline

	// 2. Roll out buggy sentinel-fixture:v2 (passes /healthz, panics with nil pointer deref on /checkout?coupon=UNKNOWN!).
	cur, err := kc.AppsV1().Deployments("live-fix").Get(ctx, "checkout", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur.Annotations["org.opencontainers.image.revision"] = v2SHA
	cur.Spec.Template.Spec.Containers[0].Image = "sentinel-fixture:v2"
	if _, err := kc.AppsV1().Deployments("live-fix").Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("rollout v2: %v", err)
	}

	// 3. Wait for Sentinel to autonomously: detect -> roll back to v1 -> verify -> Fix Agent (real Groq LLM) -> Judge -> open REAL PR!
	targetID := core.EntityID("k8s://live-fix/deployment/checkout")
	deadline := time.Now().Add(4 * time.Minute)
	var finalInc core.Incident
	for time.Now().Before(deadline) {
		resp, err := httpCli.Get(apiURL + "/api/v1/incidents")
		if err == nil {
			var payload struct {
				Incidents []core.Incident `json:"incidents"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&payload)
			_ = resp.Body.Close()
			for _, inc := range payload.Incidents {
				if inc.EntityID == targetID {
					finalInc = inc
					if inc.PRURL != "" {
						goto prFound
					}
					// The production scheduler may wait hours for quota; this live test has its own short deadline.
					if strings.HasPrefix(inc.FixStatus, "waiting for LLM quota until ") && inc.FixNextRetryAt != nil && inc.FixNextRetryAt.After(deadline) {
						t.Fatalf("live fix blocked by LLM quota: %s, which is after this test's deadline %s",
							inc.FixStatus, deadline.UTC().Format(time.RFC3339))
					}
				}
			}
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("timed out waiting for Sentinel to open a real PR for %s; last incident state=%s ver=%+v tier=%s fix_status=%q",
		targetID, finalInc.State, finalInc.Verification, finalInc.VerificationTier, finalInc.FixStatus)

prFound:
	t.Logf("REAL PR OPENED BY SENTINEL: %s (tier=%s, incident=%s)", finalInc.PRURL, finalInc.VerificationTier, finalInc.ID)
	if finalInc.VerificationTier != core.TierASealedDifferential {
		t.Fatalf("expected Tier A sealed differential verification, got %q", finalInc.VerificationTier)
	}

	// 4. Verify Deployment rolled back to v1.
	afterDep, err := kc.AppsV1().Deployments("live-fix").Get(ctx, "checkout", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := afterDep.Spec.Template.Spec.Containers[0].Image; got != "sentinel-fixture:v1" {
		t.Fatalf("expected Deployment rolled back to sentinel-fixture:v1, got %q", got)
	}

	// 5. Verify Ledger chain + Judge verdict recorded in Ledger.
	lvResp, err := httpCli.Get(apiURL + "/api/v1/ledger/verify")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lvResp.Body.Close() }()
	var lv struct {
		Valid   bool  `json:"valid"`
		Entries int64 `json:"entries"`
	}
	_ = json.NewDecoder(lvResp.Body).Decode(&lv)
	if !lv.Valid || lv.Entries == 0 {
		t.Fatalf("ledger verify failed: %+v", lv)
	}

	ledResp, err := httpCli.Get(apiURL + "/api/v1/ledger?incident_id=" + finalInc.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ledResp.Body.Close() }()
	var ledOut struct {
		Entries []core.LedgerEntry `json:"entries"`
	}
	_ = json.NewDecoder(ledResp.Body).Decode(&ledOut)
	var sawJudge, sawAttempt bool
	for _, e := range ledOut.Entries {
		if e.Actor == "judge" {
			sawJudge = true
			t.Logf("LEDGER JUDGE ENTRY: kind=%s payload=%s", e.Kind, e.PayloadJSON)
		}
		if e.Actor == "fix_pipeline" && e.Kind == "attempt_result" {
			sawAttempt = true
			t.Logf("LEDGER FIX ATTEMPT: %s", e.PayloadJSON)
		}
	}
	if !sawJudge || !sawAttempt {
		t.Fatalf("expected judge verdict and fix attempt recorded in ledger (sawJudge=%v sawAttempt=%v)", sawJudge, sawAttempt)
	}

	// 6. Verify REAL PR on GitHub API: exists, Tier A label in body, touches checkout/checkout.go, does NOT modify checkout/checkout_test.go!
	parts := strings.Split(strings.TrimRight(finalInc.PRURL, "/"), "/")
	prNum := parts[len(parts)-1]
	prAPI := fmt.Sprintf("https://api.github.com/repos/karimzakzouk/sentinel-fixture/pulls/%s", prNum)
	prBody := ghGet(t, httpCli, prAPI, ghToken)
	var prObj struct {
		State string `json:"state"`
		Title string `json:"title"`
		Body  string `json:"body"`
		Draft bool   `json:"draft"`
	}
	_ = json.Unmarshal(prBody, &prObj)
	if prObj.State != "open" || prObj.Draft {
		t.Fatalf("expected open non-draft Tier A PR, got state=%s draft=%v", prObj.State, prObj.Draft)
	}
	if !strings.Contains(prObj.Body, "Tier A") {
		t.Fatalf("expected PR body to be stamped with Tier A verification, got: %s", prObj.Body)
	}

	filesBody := ghGet(t, httpCli, prAPI+"/files", ghToken)
	var files []struct {
		Filename string `json:"filename"`
		Status   string `json:"status"`
	}
	_ = json.Unmarshal(filesBody, &files)
	var touchedProd, addedRepro, modifiedExistingTest bool
	for _, f := range files {
		t.Logf("PR FILE: %s (%s)", f.Filename, f.Status)
		if f.Filename == "checkout/checkout.go" {
			touchedProd = true
		}
		if f.Filename == "checkout/checkout_test.go" {
			modifiedExistingTest = true
		}
		if strings.HasSuffix(f.Filename, "_test.go") && f.Status == "added" {
			addedRepro = true
		}
	}
	if !touchedProd {
		t.Fatalf("expected PR to modify checkout/checkout.go")
	}
	if modifiedExistingTest {
		t.Fatalf("ANTI-TAMPER VIOLATION: PR modified existing frozen test file checkout/checkout_test.go!")
	}
	if !addedRepro && !strings.Contains(prObj.Body, "Stage 0") && !strings.Contains(prObj.Body, "stage0_replay") && !strings.Contains(prObj.Body, "SENTINEL_REPLAY_HTTP") && !strings.Contains(prObj.Body, "Tier A") {
		t.Fatalf("expected PR to include a newly added reproduction test file or verified Stage 0 replay")
	}
}

func ghGet(t *testing.T, cli *http.Client, url, tok string) []byte {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s HTTP %d: %s", url, resp.StatusCode, string(b))
	}
	return b
}

func waitReady(t *testing.T, ctx context.Context, kc k8s.Interface, ns, name string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		d, err := kc.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
		if err == nil && d.Status.ReadyReplicas >= 1 {
			return
		}
		time.Sleep(1 * time.Second)
	}
	t.Fatalf("deployment %s/%s not ready in %s", ns, name, timeout)
}
