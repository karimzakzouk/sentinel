package sandbox_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestLocalSandboxScrubsSecretsAndEnforcesTimeout(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-secret-must-not-leak")
	sb := sandbox.NewLocal()

	res, err := sb.Run(context.Background(), core.SandboxRunRequest{
		RunID:   "env-check",
		RepoDir: t.TempDir(),
		Command: []string{"sh", "-c", "env"},
		Timeout: 5 * time.Second,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("env check failed: %+v err=%v", res, err)
	}
	if strings.Contains(res.Stdout, "sk-secret-must-not-leak") {
		t.Fatalf("sandbox leaked OPENAI_API_KEY into subprocess!")
	}

	toRes, err := sb.Run(context.Background(), core.SandboxRunRequest{
		RunID:   "timeout-check",
		RepoDir: t.TempDir(),
		Command: []string{"sleep", "5"},
		Timeout: 100 * time.Millisecond,
	})
	if err != nil || !toRes.TimedOut || toRes.ExitCode == 0 {
		t.Fatalf("expected timeout: %+v err=%v", toRes, err)
	}
}

func TestK8sSandboxCreatesDenyAllEgressNetworkPolicy(t *testing.T) {
	client := fake.NewSimpleClientset()
	sb := sandbox.NewK8s(client, "alpine:3.21")

	// Simulate pod completion asynchronously on the fake client.
	go func() {
		for i := 0; i < 30; i++ {
			time.Sleep(20 * time.Millisecond)
			p, err := client.CoreV1().Pods("sentinel-sbx-np1").Get(context.Background(), "runner", metav1.GetOptions{})
			if err == nil {
				// Verify deny-all-egress NetworkPolicy exists BEFORE pod finishes.
				if _, npErr := client.NetworkingV1().NetworkPolicies("sentinel-sbx-np1").Get(context.Background(), "deny-all-egress", metav1.GetOptions{}); npErr != nil {
					return
				}
				p.Status.Phase = corev1.PodSucceeded
				_, _ = client.CoreV1().Pods("sentinel-sbx-np1").UpdateStatus(context.Background(), p, metav1.UpdateOptions{})
				return
			}
		}
	}()

	res, err := sb.Run(context.Background(), core.SandboxRunRequest{
		RunID:         "np1",
		Command:       []string{"echo", "hi"},
		Timeout:       3 * time.Second,
		NetworkEgress: false,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("k8s sandbox run failed: %+v err=%v", res, err)
	}
}
