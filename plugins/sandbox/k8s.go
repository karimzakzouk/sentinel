package sandbox

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
)

// K8sSandbox runs isolated sandbox pods inside a temporary namespace sealed by a
// default-deny egress NetworkPolicy.
type K8sSandbox struct {
	client       k8s.Interface
	defaultImage string
}

func NewK8s(client k8s.Interface, defaultImage string) *K8sSandbox {
	if defaultImage == "" {
		defaultImage = "golang:1.24-alpine"
	}
	return &K8sSandbox{client: client, defaultImage: defaultImage}
}

func (k *K8sSandbox) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "sandbox-k8s", Version: "3.0.0", Capabilities: []string{"sandbox"}}
}
func (k *K8sSandbox) Health(context.Context) error {
	_, err := k.client.Discovery().ServerVersion()
	return err
}
func (k *K8sSandbox) Close() error { return nil }

func (k *K8sSandbox) Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	if len(req.Command) == 0 {
		return core.SandboxRunResult{}, fmt.Errorf("sandbox command must not be empty")
	}
	runID := req.RunID
	runID = sanitizeRunID(runID)
	nsName := "sentinel-sbx-" + runID
	start := time.Now()

	// 1. Create ephemeral namespace.
	if _, err := k.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nsName,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "sentinel", "sentinel.io/sandbox": "true"},
		},
	}, metav1.CreateOptions{}); err != nil {
		return core.SandboxRunResult{}, fmt.Errorf("create sandbox namespace: %w", err)
	}
	defer func(cleanCtx context.Context) {
		cCtx, cancel := context.WithTimeout(context.WithoutCancel(cleanCtx), 15*time.Second)
		defer cancel()
		_ = k.client.CoreV1().Namespaces().Delete(cCtx, nsName, metav1.DeleteOptions{})
	}(ctx)

	// 2. Apply default-deny egress NetworkPolicy unless explicitly opened.
	if !req.NetworkEgress {
		if _, err := k.client.NetworkingV1().NetworkPolicies(nsName).Create(ctx, &netv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "deny-all-egress"},
			Spec: netv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{},
				PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress},
			},
		}, metav1.CreateOptions{}); err != nil {
			return core.SandboxRunResult{}, fmt.Errorf("create deny-all-egress policy: %w", err)
		}
	}

	// 3. Launch non-root sandbox pod.
	img := req.Image
	if img == "" {
		img = k.defaultImage
	}
	runAsNonRoot := true
	runAsUser := int64(10001)
	allowPrivEsc := false
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: nsName},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:            "runner",
				Image:           img,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         req.Command,
				SecurityContext: &corev1.SecurityContext{
					RunAsNonRoot:             &runAsNonRoot,
					RunAsUser:                &runAsUser,
					AllowPrivilegeEscalation: &allowPrivEsc,
				},
			}},
		},
	}
	if _, err := k.client.CoreV1().Pods(nsName).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return core.SandboxRunResult{}, fmt.Errorf("create sandbox pod: %w", err)
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p, err := k.client.CoreV1().Pods(nsName).Get(ctx, "runner", metav1.GetOptions{})
		if err != nil {
			return core.SandboxRunResult{}, err
		}
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			exitCode := 0
			if len(p.Status.ContainerStatuses) > 0 && p.Status.ContainerStatuses[0].State.Terminated != nil {
				exitCode = int(p.Status.ContainerStatuses[0].State.Terminated.ExitCode)
			} else if p.Status.Phase == corev1.PodFailed {
				exitCode = 1
			}
			var logText string
			if stream, lErr := k.client.CoreV1().Pods(nsName).GetLogs("runner", &corev1.PodLogOptions{}).Stream(ctx); lErr == nil {
				b, _ := io.ReadAll(io.LimitReader(stream, 2<<20))
				_ = stream.Close()
				logText = string(b)
			}
			return core.SandboxRunResult{
				RunID:    runID,
				ExitCode: exitCode,
				Stdout:   logText,
				Duration: time.Since(start),
			}, nil
		}
		select {
		case <-ctx.Done():
			return core.SandboxRunResult{RunID: runID, ExitCode: -1, TimedOut: true, Duration: time.Since(start)}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return core.SandboxRunResult{RunID: runID, ExitCode: -1, TimedOut: true, Duration: time.Since(start)}, nil
}

// sanitizeRunID makes a caller-supplied run id a valid DNS-1123 namespace suffix.
func sanitizeRunID(id string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(id) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 40 {
		out = strings.Trim(out[:40], "-")
	}
	if out == "" {
		out = uuid.NewString()[:8]
	}
	return out
}
