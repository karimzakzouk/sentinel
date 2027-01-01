package kubernetes_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/pkg/core"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestSignals_ObservedWaitingAndRolloutShutdownAndDrainBaseline(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()

	// 1. Pod with non-hardcoded waiting reason CreateContainerConfigError -> MUST emit signal
	badWaitPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg-err-pod", Namespace: "prod"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "app",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError", Message: "secret missing"}},
			}},
		},
	}
	// 2. Pod in normal transient startup ContainerCreating -> MUST NOT emit signal
	initPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "init-pod", Namespace: "prod"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "app",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
			}},
		},
	}
	// 3. Deleting pod exiting with SIGTERM (143) during rollout -> MUST NOT emit ContainerCrash
	shutdownPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old-rev-pod", Namespace: "prod", DeletionTimestamp: &now},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "app",
				RestartCount: 1,
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{ExitCode: 143, Reason: "Error"},
				},
			}},
		},
	}

	kc := fake.NewSimpleClientset(badWaitPod, initPod, shutdownPod)
	kp := k8splugin.New(kc, "prod")
	g := graph.New(nil)
	var mu sync.Mutex
	var sigs []core.Signal
	g.OnSignal(func(_ context.Context, s core.Signal) {
		mu.Lock()
		sigs = append(sigs, s)
		mu.Unlock()
	})
	if err := kp.Start(ctx, g); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = kp.Close() }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(sigs)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	gotSigs := append([]core.Signal(nil), sigs...)
	mu.Unlock()

	foundCfgErr := false
	for _, s := range gotSigs {
		if s.Name == "CreateContainerConfigError" {
			foundCfgErr = true
		}
		if s.Name == "ContainerCreating" {
			t.Fatalf("transient ContainerCreating must not emit failure signal: %+v", s)
		}
		if s.EntityID == k8splugin.EntityID("prod", "pod", "old-rev-pod") && s.Name == "ContainerCrash" {
			t.Fatalf("rollout SIGTERM 143 shutdown must not emit ContainerCrash: %+v", s)
		}
	}
	if !foundCfgErr {
		t.Fatalf("expected CreateContainerConfigError signal from observed waiting state, got %+v", gotSigs)
	}

	// 4. Learned Drain baseline: 3 healthy French windows, then 1 new French error template
	logPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "svc-pod",
			Namespace:       "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: "svc", UID: types.UID("sts-1")}},
		},
	}
	for i := 0; i < 3; i++ {
		kp.EvaluatePodLogLines(ctx, g, logPod, "2027-01-01T12:00:01Z requete ok utilisateur 42\n2027-01-01T12:00:02Z sante ok 5ms\n", time.Now().UTC())
	}
	mu.Lock()
	beforeLog := len(sigs)
	mu.Unlock()

	kp.EvaluatePodLogLines(ctx, g, logPod, "2027-01-01T12:05:00Z rupture connexion base donnees port 5432\n", time.Now().UTC())

	mu.Lock()
	afterSigs := sigs[beforeLog:]
	mu.Unlock()
	if len(afterSigs) != 1 || afterSigs[0].Kind != core.SignalLogError || afterSigs[0].Labels["anomaly_reason"] != "new_template" || afterSigs[0].Labels["template"] == "" {
		t.Fatalf("expected learned Drain new_template SignalLogError without English regex, got %+v", afterSigs)
	}
}

func TestEvaluatePodLogLines_RustPanicColdStartDoesNotPoisonBaseline(t *testing.T) {
	ctx := context.Background()
	g := graph.New(nil)
	var mu sync.Mutex
	var sigs []core.Signal
	g.OnSignal(func(_ context.Context, s core.Signal) {
		mu.Lock()
		sigs = append(sigs, s)
		mu.Unlock()
	})

	kp := k8splugin.New(fake.NewSimpleClientset(), "prod")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "search-api-pod",
			Namespace:       "prod",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "search-api-rs", UID: types.UID("rs-1")}},
		},
	}

	// Cold-start Rust tokio panic must emit SignalLogError immediately and NOT poison the baseline.
	rustPanic := "thread 'tokio-runtime-worker' panicked at src/handlers.rs:18:32: called Option::unwrap() on a None value\n"
	kp.EvaluatePodLogLines(ctx, g, pod, rustPanic, time.Now().UTC())
	mu.Lock()
	coldCount := len(sigs)
	mu.Unlock()
	if coldCount != 1 || sigs[0].Kind != core.SignalLogError {
		t.Fatalf("expected cold-start SignalLogError for Rust panic, got %+v", sigs)
	}

	// Warm up baseline with 3 healthy windows, then re-emit the Rust panic -> must still be caught as new_template!
	for i := 0; i < 3; i++ {
		kp.EvaluatePodLogLines(ctx, g, pod, `{"level":"INFO","message":"search-api listening"}`+"\n", time.Now().UTC())
	}
	mu.Lock()
	beforeReturn := len(sigs)
	mu.Unlock()
	kp.EvaluatePodLogLines(ctx, g, pod, rustPanic, time.Now().UTC())
	mu.Lock()
	afterReturn := sigs[beforeReturn:]
	mu.Unlock()
	if len(afterReturn) != 1 || afterReturn[0].Labels["anomaly_reason"] != "new_template" {
		t.Fatalf("expected Rust panic to still fire as new_template after baseline warmup (no poisoning), got %+v", afterReturn)
	}
}
