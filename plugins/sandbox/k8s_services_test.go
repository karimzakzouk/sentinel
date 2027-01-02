package sandbox

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestK8sSandbox_CreateSessionPodWithSidecarsAndHostAliases(t *testing.T) {
	cs := fake.NewSimpleClientset()
	sbx := NewK8sWithConfig(cs, nil, "golang:1.22")

	// Mark the created pod Running asynchronously so createSessionPod's poll loop succeeds.
	go func() {
		for i := 0; i < 40; i++ {
			pods, _ := cs.CoreV1().Pods("").List(context.Background(), metav1.ListOptions{})
			for _, p := range pods.Items {
				if p.Name == "runner" && p.Status.Phase != corev1.PodRunning {
					cp := p.DeepCopy()
					cp.Status.Phase = corev1.PodRunning
					_, _ = cs.CoreV1().Pods(cp.Namespace).UpdateStatus(context.Background(), cp, metav1.UpdateOptions{})
					return
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	svcs := []core.SandboxService{{
		Name:        "postgres",
		Image:       "postgres:16-alpine",
		Env:         map[string]string{"POSTGRES_USER": "marketly", "POSTGRES_DB": "payments"},
		Ports:       []int{5432},
		HostAliases: []string{"payments-db", "postgres.marketly.svc"},
	}}
	sess, err := sbx.createSessionPod(context.Background(), "inc-test-1", "golang:1.22", svcs, false, 5*time.Second)
	if err != nil {
		t.Fatalf("createSessionPod: %v", err)
	}

	pod, err := cs.CoreV1().Pods(sess.nsName).Get(context.Background(), "runner", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if len(pod.Spec.Containers) != 2 {
		t.Fatalf("expected 2 containers (runner + postgres sidecar), got %d", len(pod.Spec.Containers))
	}
	if pod.Spec.Containers[1].Image != "postgres:16-alpine" {
		t.Fatalf("unexpected sidecar image: %s", pod.Spec.Containers[1].Image)
	}
	if len(pod.Spec.HostAliases) != 1 || pod.Spec.HostAliases[0].IP != "127.0.0.1" {
		t.Fatalf("expected loopback HostAliases, got %+v", pod.Spec.HostAliases)
	}
	// Verify deny-all-egress NetworkPolicy is present in the sandbox namespace
	nps, err := cs.NetworkingV1().NetworkPolicies(sess.nsName).List(context.Background(), metav1.ListOptions{})
	if err != nil || len(nps.Items) != 1 || nps.Items[0].Name != "deny-all-egress" {
		t.Fatalf("expected deny-all-egress NetworkPolicy, got %+v (err=%v)", nps, err)
	}
}
