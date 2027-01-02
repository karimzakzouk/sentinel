package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

// LocalSandbox runs isolated commands in a scrubbed environment with strict timeouts.
// Sensitive host credentials are stripped so untrusted repo code/tests cannot read them.
type LocalSandbox struct{}

func NewLocal() *LocalSandbox { return &LocalSandbox{} }

func (l *LocalSandbox) Info() plugin.PluginInfo {
	return plugin.PluginInfo{Name: "sandbox-local", Version: "3.0.0", Capabilities: []string{"sandbox"}}
}
func (l *LocalSandbox) Health(context.Context) error { return nil }
func (l *LocalSandbox) Close() error                 { return nil }

func (l *LocalSandbox) Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	if len(req.Command) == 0 {
		return core.SandboxRunResult{}, fmt.Errorf("sandbox command must not be empty")
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argv := req.Command
	if len(argv) == 1 && strings.ContainsAny(strings.TrimSpace(argv[0]), " \t|&;") {
		argv = []string{"sh", "-c", strings.TrimSpace(argv[0])}
	}
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = req.RepoDir
	cmd.Env = scrubbedEnv(req.Env)
	// Put the command in its own process group so a timeout kills grandchildren
	// (for example a server spawned by a test). Killing only the direct child
	// leaves those processes holding stdout/stderr pipes, and Wait can block
	// until the parent context expires.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	dur := time.Since(start)

	exitCode := 0
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return core.SandboxRunResult{
		RunID:    req.RunID,
		ExitCode: exitCode,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		Duration: dur,
		TimedOut: timedOut,
	}, nil
}

func scrubbedEnv(extra map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.Contains(upper, "TOKEN") ||
			strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "API_KEY") ||
			strings.Contains(upper, "PASSWORD") ||
			strings.HasPrefix(upper, "AWS_") {
			continue
		}
		env = append(env, kv)
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}
