package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	executil "k8s.io/client-go/util/exec"
)

// SessionCloser is an optional interface implemented by sandboxes that maintain
// warm per-incident container sessions and release them when an incident completes.
type SessionCloser interface {
	ReleaseSession(ctx context.Context, sessionKey string)
}

type k8sSession struct {
	mu          sync.Mutex
	nsName      string
	podName     string
	image       string
	sealed      bool
	syncedFiles map[string]struct{}
}

// K8sSandbox runs isolated sandbox pods inside temporary namespaces sealed by a
// default-deny egress NetworkPolicy. When constructed with a rest.Config and given a
// RepoDir, it runs commands inside the repository's own discovered container image via
// Kubernetes pod exec, reusing a warm pod per (SessionKey, Image) for fast incremental
// builds/tests and sealing egress before any untrusted code or test executes.
type K8sSandbox struct {
	client       k8s.Interface
	restCfg      *rest.Config
	defaultImage string

	mu       sync.Mutex
	sessions map[string]*k8sSession // "<sessionKey>|<image>"
}

func NewK8s(client k8s.Interface, defaultImage string) *K8sSandbox {
	return NewK8sWithConfig(client, nil, defaultImage)
}

func NewK8sWithConfig(client k8s.Interface, restCfg *rest.Config, defaultImage string) *K8sSandbox {
	if defaultImage == "" {
		defaultImage = "alpine:3.20"
	}
	return &K8sSandbox{
		client:       client,
		restCfg:      restCfg,
		defaultImage: defaultImage,
		sessions:     make(map[string]*k8sSession),
	}
}

func (k *K8sSandbox) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "sandbox-k8s", Version: "3.0.0", Capabilities: []string{"sandbox"}}
}
func (k *K8sSandbox) Health(context.Context) error {
	_, err := k.client.Discovery().ServerVersion()
	return err
}

func (k *K8sSandbox) Close() error {
	k.mu.Lock()
	sessions := make([]*k8sSession, 0, len(k.sessions))
	for key, sess := range k.sessions {
		sessions = append(sessions, sess)
		delete(k.sessions, key)
	}
	k.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, s := range sessions {
		_ = k.client.CoreV1().Namespaces().Delete(ctx, s.nsName, metav1.DeleteOptions{})
	}
	return nil
}

// ReleaseSession deletes all ephemeral sandbox namespaces associated with sessionKey.
func (k *K8sSandbox) ReleaseSession(ctx context.Context, sessionKey string) {
	if sessionKey == "" {
		return
	}
	prefix := sessionKey + "|"
	k.mu.Lock()
	var toDelete []*k8sSession
	for key, sess := range k.sessions {
		if strings.HasPrefix(key, prefix) {
			toDelete = append(toDelete, sess)
			delete(k.sessions, key)
		}
	}
	k.mu.Unlock()

	cCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	for _, s := range toDelete {
		_ = k.client.CoreV1().Namespaces().Delete(cCtx, s.nsName, metav1.DeleteOptions{})
	}
}

func (k *K8sSandbox) Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	if len(req.Command) == 0 {
		return core.SandboxRunResult{}, fmt.Errorf("sandbox command must not be empty")
	}
	// When restCfg is available and RepoDir is provided, run inside a container of the
	// discovered image using SPDY exec so the workspace is streamed in and caches persist.
	if k.restCfg != nil && req.RepoDir != "" {
		return k.runExecInPod(ctx, req)
	}
	return k.runOneShotPod(ctx, req)
}

func (k *K8sSandbox) runExecInPod(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	img := req.Image
	if img == "" {
		img = k.defaultImage
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	start := time.Now()

	var sess *k8sSession
	ephemeral := req.SessionKey == ""
	if ephemeral {
		var err error
		sess, err = k.createSessionPod(ctx, req.RunID, img, req.Services, req.NetworkEgress, timeout)
		if err != nil {
			return core.SandboxRunResult{}, err
		}
		defer func(ns string) {
			cCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_ = k.client.CoreV1().Namespaces().Delete(cCtx, ns, metav1.DeleteOptions{})
		}(sess.nsName)
	} else {
		var err error
		sess, err = k.getOrCreateSession(ctx, req.SessionKey, img, req.Services, req.NetworkEgress, timeout)
		if err != nil {
			return core.SandboxRunResult{}, err
		}
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	// Seal egress permanently as soon as a sealed (NetworkEgress=false) run is requested.
	// Also switch /etc/resolv.conf to loopback 127.0.0.1 so unmocked external hostnames fail
	// fast (<1ms) instead of hanging 15-40s on NetworkPolicy-dropped CoreDNS packets.
	if !req.NetworkEgress && !sess.sealed {
		if err := k.applyDenyAllEgress(ctx, sess.nsName); err != nil {
			return core.SandboxRunResult{}, err
		}
		_, _, _, _ = k.execInPod(ctx, sess.nsName, sess.podName, []string{
			"sh", "-c", "printf 'nameserver 127.0.0.1\noptions ndots:1 timeout:1 attempts:1\n' > /etc/resolv.conf 2>/dev/null || true",
		}, nil)
		sess.sealed = true
	}

	// Sync workspace directory into /work inside the warm pod.
	if err := k.syncWorkspace(ctx, sess, req.RepoDir); err != nil {
		return core.SandboxRunResult{}, fmt.Errorf("sync workspace into sandbox pod: %w", err)
	}

	// Execute the requested command inside /work with scrubbed/explicit env and timeout.
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	execCmd := buildExecCommand(req.Command, req.Env)
	stdout, stderr, exitCode, err := k.execInPod(runCtx, sess.nsName, sess.podName, execCmd, nil)
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	if timedOut {
		return core.SandboxRunResult{
			RunID:    req.RunID,
			ExitCode: -1,
			Stdout:   stdout,
			Stderr:   stderr,
			Duration: time.Since(start),
			TimedOut: true,
		}, nil
	}
	if err != nil && exitCode == 0 {
		return core.SandboxRunResult{
			RunID:    req.RunID,
			ExitCode: -1,
			Stdout:   stdout,
			Stderr:   stderr,
			Duration: time.Since(start),
		}, err
	}
	return core.SandboxRunResult{
		RunID:    req.RunID,
		ExitCode: exitCode,
		Stdout:   stdout,
		Stderr:   stderr,
		Duration: time.Since(start),
		TimedOut: false,
	}, nil
}

func (k *K8sSandbox) getOrCreateSession(ctx context.Context, sessionKey, img string, services []core.SandboxService, allowEgress bool, timeout time.Duration) (*k8sSession, error) {
	mapKey := sessionKey + "|" + img + "|" + servicesSignature(services)
	k.mu.Lock()
	if existing, ok := k.sessions[mapKey]; ok {
		k.mu.Unlock()
		// Verify pod is still running; recreate if evicted/dead.
		if p, err := k.client.CoreV1().Pods(existing.nsName).Get(ctx, existing.podName, metav1.GetOptions{}); err == nil && p.Status.Phase == corev1.PodRunning {
			return existing, nil
		}
		k.mu.Lock()
		delete(k.sessions, mapKey)
		k.mu.Unlock()
		_ = k.client.CoreV1().Namespaces().Delete(context.Background(), existing.nsName, metav1.DeleteOptions{})
	} else {
		k.mu.Unlock()
	}

	sess, err := k.createSessionPod(ctx, sessionKey+"-"+uuid.NewString()[:6], img, services, allowEgress, timeout)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.sessions[mapKey] = sess
	k.mu.Unlock()
	return sess, nil
}

func (k *K8sSandbox) createSessionPod(ctx context.Context, runID, img string, services []core.SandboxService, allowEgress bool, timeout time.Duration) (*k8sSession, error) {
	nsName := "sentinel-sbx-" + sanitizeRunID(runID)
	if _, err := k.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nsName,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "sentinel", "sentinel.io/sandbox": "true"},
		},
	}, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create sandbox namespace: %w", err)
	}
	cleanupNS := func() {
		cCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = k.client.CoreV1().Namespaces().Delete(cCtx, nsName, metav1.DeleteOptions{})
	}

	sealed := false
	if !allowEgress {
		if err := k.applyDenyAllEgress(ctx, nsName); err != nil {
			cleanupNS()
			return nil, err
		}
		sealed = true
	}

	allowPrivEsc := false
	autoMount := false
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "runner",
			Namespace: nsName,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "sentinel", "sentinel.io/sandbox": "true"},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &autoMount,
			Volumes: []corev1.Volume{
				{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
			Containers: []corev1.Container{{
				Name:            "runner",
				Image:           img,
				ImagePullPolicy: corev1.PullIfNotPresent,
				WorkingDir:      "/work",
				Command:         []string{"sh", "-c", "mkdir -p /work /tmp && trap 'exit 0' TERM INT; while true; do sleep 1; done"},
				Env: []corev1.EnvVar{
					{Name: "TMPDIR", Value: "/tmp"},
					{Name: "CI", Value: "true"},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "work", MountPath: "/work"},
					{Name: "tmp", MountPath: "/tmp"},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("250m"),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &allowPrivEsc,
				},
			}},
		},
	}
	// Attach discovered dependency sidecars (DBs, caches, brokers) inside the same pod
	// network namespace so they are reachable over 127.0.0.1 and HostAliases even while
	// the deny-all-egress NetworkPolicy seals all external network traffic.
	var hostAliases []string
	seenAlias := map[string]bool{}
	var readyPorts []int
	for idx, svc := range services {
		if strings.TrimSpace(svc.Image) == "" {
			continue
		}
		cName := "svc-" + sanitizeRunID(svc.Name)
		if cName == "svc-" || cName == "svc-runner" {
			cName = fmt.Sprintf("svc-%d", idx)
		}
		if len(cName) > 40 {
			cName = cName[:40]
		}
		var envVars []corev1.EnvVar
		for ek, ev := range svc.Env {
			envVars = append(envVars, corev1.EnvVar{Name: ek, Value: ev})
		}
		sort.Slice(envVars, func(i, j int) bool { return envVars[i].Name < envVars[j].Name })
		var ports []corev1.ContainerPort
		for _, pt := range svc.Ports {
			if pt > 0 && pt <= 65535 {
				ports = append(ports, corev1.ContainerPort{ContainerPort: int32(pt)})
				readyPorts = append(readyPorts, pt)
			}
		}
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name:            cName,
			Image:           svc.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Env:             envVars,
			Ports:           ports,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: &allowPrivEsc,
			},
		})
		for _, alias := range append([]string{svc.Name}, svc.HostAliases...) {
			a := strings.TrimSpace(alias)
			if a != "" && a != "localhost" && a != "127.0.0.1" && !seenAlias[a] {
				seenAlias[a] = true
				hostAliases = append(hostAliases, a)
			}
		}
	}
	if len(hostAliases) > 0 {
		sort.Strings(hostAliases)
		pod.Spec.HostAliases = []corev1.HostAlias{{
			IP:        "127.0.0.1",
			Hostnames: hostAliases,
		}}
	}
	if sealed {
		ndots := "1"
		to := "1"
		att := "1"
		pod.Spec.DNSPolicy = corev1.DNSNone
		pod.Spec.DNSConfig = &corev1.PodDNSConfig{
			Nameservers: []string{"127.0.0.1"},
			Options: []corev1.PodDNSConfigOption{
				{Name: "ndots", Value: &ndots},
				{Name: "timeout", Value: &to},
				{Name: "attempts", Value: &att},
			},
		}
	}

	if _, err := k.client.CoreV1().Pods(nsName).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		cleanupNS()
		return nil, fmt.Errorf("create sandbox pod (%s): %w", img, err)
	}

	// Wait for pod to be Running (fail fast on image pull / config errors).
	waitBudget := timeout
	if waitBudget > 3*time.Minute {
		waitBudget = 3 * time.Minute
	}
	deadline := time.Now().Add(waitBudget)
	for time.Now().Before(deadline) {
		p, err := k.client.CoreV1().Pods(nsName).Get(ctx, "runner", metav1.GetOptions{})
		if err != nil {
			cleanupNS()
			return nil, fmt.Errorf("poll sandbox pod: %w", err)
		}
		if p.Status.Phase == corev1.PodRunning {
			sess := &k8sSession{
				nsName:      nsName,
				podName:     "runner",
				image:       img,
				sealed:      sealed,
				syncedFiles: make(map[string]struct{}),
			}
			if len(readyPorts) > 0 && k.restCfg != nil {
				k.waitForSidecarPorts(ctx, sess, readyPorts, 25*time.Second)
			}
			return sess, nil
		}
		if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
			cleanupNS()
			return nil, fmt.Errorf("sandbox pod (%s) exited before ready: phase=%s", img, p.Status.Phase)
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Waiting != nil {
				r := cs.State.Waiting.Reason
				if r == "ImagePullBackOff" || r == "ErrImagePull" || r == "InvalidImageName" || r == "CreateContainerConfigError" {
					cleanupNS()
					return nil, fmt.Errorf("sandbox pod image %q failed (%s): %s", img, r, cs.State.Waiting.Message)
				}
			}
		}
		select {
		case <-ctx.Done():
			cleanupNS()
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	cleanupNS()
	return nil, fmt.Errorf("sandbox pod (%s) did not become Running within %s", img, waitBudget)
}

func (k *K8sSandbox) applyDenyAllEgress(ctx context.Context, nsName string) error {
	_, err := k.client.NetworkingV1().NetworkPolicies(nsName).Create(ctx, &netv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "deny-all-egress"},
		Spec: netv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []netv1.PolicyType{netv1.PolicyTypeEgress},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create deny-all-egress policy: %w", err)
	}
	return nil
}

func (k *K8sSandbox) syncWorkspace(ctx context.Context, sess *k8sSession, repoDir string) error {
	// First collect file list (fast, no file reads) so we can prune stale files before streaming tar.
	currentFiles := make(map[string]struct{})
	var entries []string
	if err := filepath.WalkDir(repoDir, func(path string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(repoDir, path)
		if err != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			base := d.Name()
			if base == ".git" || base == "node_modules" || base == "target" || base == ".venv" || base == "__pycache__" || base == "build" {
				return filepath.SkipDir
			}
			return nil
		}
		currentFiles[rel] = struct{}{}
		entries = append(entries, rel)
		return nil
	}); err != nil {
		return err
	}

	var stale []string
	for prev := range sess.syncedFiles {
		if _, ok := currentFiles[prev]; !ok {
			stale = append(stale, prev)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		rmArgs := make([]string, 0, len(stale)+2)
		rmArgs = append(rmArgs, "rm", "-f")
		for _, s := range stale {
			rmArgs = append(rmArgs, filepath.ToSlash(filepath.Join("/work", s)))
		}
		_, _, _, _ = k.execInPod(ctx, sess.nsName, sess.podName, rmArgs, nil)
	}

	// Stream tar archive directly into pod stdin via io.Pipe (never buffers entire repo in RAM).
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		for _, rel := range entries {
			full := filepath.Join(repoDir, filepath.FromSlash(rel))
			info, err := os.Lstat(full)
			if err != nil {
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				linkTarget, lErr := os.Readlink(full)
				if lErr != nil {
					continue
				}
				if err := tw.WriteHeader(&tar.Header{
					Name:     rel,
					Mode:     0o777,
					Typeflag: tar.TypeSymlink,
					Linkname: linkTarget,
				}); err != nil {
					_ = pw.CloseWithError(err)
					return
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			f, err := os.Open(full)
			if err != nil {
				continue
			}
			if err := tw.WriteHeader(&tar.Header{
				Name:    rel,
				Mode:    int64(info.Mode().Perm()),
				Size:    info.Size(),
				ModTime: info.ModTime(),
			}); err != nil {
				_ = f.Close()
				_ = pw.CloseWithError(err)
				return
			}
			if _, err := io.Copy(tw, f); err != nil {
				_ = f.Close()
				_ = pw.CloseWithError(err)
				return
			}
			_ = f.Close()
		}
		if err := tw.Close(); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	_, stderr, exitCode, err := k.execInPod(ctx, sess.nsName, sess.podName, []string{"tar", "-xf", "-", "-C", "/work"}, pr)
	_ = pr.Close()
	if err != nil || exitCode != 0 {
		return fmt.Errorf("tar extract exit=%d err=%v stderr=%s", exitCode, err, strings.TrimSpace(stderr))
	}
	sess.syncedFiles = currentFiles
	return nil
}

func buildExecCommand(command []string, env map[string]string) []string {
	if len(command) == 1 && strings.ContainsAny(strings.TrimSpace(command[0]), " 	|&;") {
		command = []string{"sh", "-c", strings.TrimSpace(command[0])}
	}
	if len(env) == 0 {
		return append([]string{"sh", "-c", `cd /work && exec "$@"`, "--"}, command...)
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var exports strings.Builder
	exports.WriteString("cd /work")
	for _, key := range keys {
		exports.WriteString(" && export ")
		exports.WriteString(key)
		exports.WriteString("=")
		exports.WriteString(shellQuote(env[key]))
	}
	exports.WriteString(` && exec "$@"`)
	return append([]string{"sh", "-c", exports.String(), "--"}, command...)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (k *K8sSandbox) execInPod(ctx context.Context, nsName, podName string, cmd []string, stdin io.Reader) (string, string, int, error) {
	req := k.client.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(podName).
		Namespace(nsName).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: "runner",
			Command:   cmd,
			Stdin:     stdin != nil,
			Stdout:    true,
			Stderr:    true,
			TTY:       false,
		}, scheme.ParameterCodec)

	executor, err := remotecommand.NewSPDYExecutor(k.restCfg, "POST", req.URL())
	if err != nil {
		return "", "", -1, fmt.Errorf("create SPDY executor: %w", err)
	}
	stdout := newCappedBuffer(2 * 1024 * 1024)
	stderr := newCappedBuffer(2 * 1024 * 1024)
	err = executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		var codeErr executil.CodeExitError
		if errors.As(err, &codeErr) {
			return stdout.String(), stderr.String(), codeErr.ExitStatus(), nil
		}
		return stdout.String(), stderr.String(), -1, err
	}
	return stdout.String(), stderr.String(), 0, nil
}

func (k *K8sSandbox) runOneShotPod(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	runID := sanitizeRunID(req.RunID)
	nsName := "sentinel-sbx-" + runID
	start := time.Now()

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

	if !req.NetworkEgress {
		if err := k.applyDenyAllEgress(ctx, nsName); err != nil {
			return core.SandboxRunResult{}, err
		}
	}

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

func servicesSignature(svcs []core.SandboxService) string {
	if len(svcs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(svcs))
	for _, s := range svcs {
		parts = append(parts, s.Name+"="+s.Image)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (k *K8sSandbox) waitForSidecarPorts(ctx context.Context, sess *k8sSession, ports []int, maxWait time.Duration) {
	if len(ports) == 0 {
		return
	}
	wCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	var checks []string
	for _, pt := range ports {
		checks = append(checks, fmt.Sprintf("(exec 3<>/dev/tcp/127.0.0.1/%d 2>/dev/null || nc -z 127.0.0.1 %d 2>/dev/null || python3 -c 'import socket; s=socket.create_connection((chr(49)+chr(50)+chr(55)+chr(46)+chr(48)+chr(46)+chr(48)+chr(46)+chr(49),%d),1); s.close()' 2>/dev/null)", pt, pt, pt))
	}
	script := fmt.Sprintf("for i in $(seq 1 25); do if %s; then exit 0; fi; sleep 1; done; exit 0", strings.Join(checks, " && "))
	_, _, _, _ = k.execInPod(wCtx, sess.nsName, sess.podName, []string{"sh", "-c", script}, nil)
}


// cappedBuffer bounds memory used by sandbox stdout/stderr while preserving both
// the beginning and the tail of large build/test logs.
type cappedBuffer struct {
	max       int
	head      bytes.Buffer
	tail      []byte
	truncated bool
}

func newCappedBuffer(max int) *cappedBuffer {
	if max < 4096 {
		max = 4096
	}
	return &cappedBuffer{max: max}
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	half := c.max / 2
	if !c.truncated && c.head.Len()+len(p) <= half {
		_, _ = c.head.Write(p)
		return len(p), nil
	}
	if !c.truncated {
		rem := half - c.head.Len()
		if rem > 0 {
			_, _ = c.head.Write(p[:rem])
			p = p[rem:]
		}
		c.truncated = true
	}
	if len(p) >= half {
		c.tail = append(c.tail[:0], p[len(p)-half:]...)
	} else {
		c.tail = append(c.tail, p...)
		if len(c.tail) > half {
			c.tail = c.tail[len(c.tail)-half:]
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	if !c.truncated {
		return c.head.String()
	}
	return c.head.String() + "\n... [output truncated to bound memory] ...\n" + string(c.tail)
}
