package judge

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
)

type reprovMockSandbox struct {
	plugin.SandboxPlugin
	runs          []core.SandboxRunRequest
	reprovisioned bool
}

func (m *reprovMockSandbox) Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	m.runs = append(m.runs, req)
	cmd := strings.Join(req.Command, " ")
	if req.NetworkEgress && strings.Contains(cmd, "apt-get") {
		m.reprovisioned = true
		return core.SandboxRunResult{ExitCode: 0, Stdout: "installed"}, nil
	}
	if strings.Contains(cmd, "ctest") {
		if !m.reprovisioned {
			return core.SandboxRunResult{ExitCode: 127, Stderr: "sh: 1: ctest: not found"}, nil
		}
		return core.SandboxRunResult{ExitCode: 0, Stdout: "100% tests passed"}, nil
	}
	return core.SandboxRunResult{ExitCode: 0}, nil
}

func TestRunInSandboxSessionAutoReprovisionsOnExit127(t *testing.T) {
	sbx := &reprovMockSandbox{}
	j := &Judge{sandbox: sbx}
	recipe := discovery.FrozenRecipe{
		SandboxImage:  "gcc:13-bookworm",
		SetupCommands: [][]string{{"sh", "-c", "apt-get install -y cmake"}},
		TestCommand:   []string{"ctest", "--output-on-failure"},
	}
	res, err := j.RunInSandboxSession(context.Background(), "inc-reco", "run-1", t.TempDir(), recipe, time.Minute)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected auto-reprovisioned retry to succeed (exit 0), got exit %d", res.ExitCode)
	}
	if !sbx.reprovisioned || len(sbx.runs) < 3 {
		t.Fatalf("expected exit 127 -> egress setup reprovision -> sealed retry, got runs=%d reprov=%v", len(sbx.runs), sbx.reprovisioned)
	}
	if !sbx.runs[1].NetworkEgress || sbx.runs[2].NetworkEgress {
		t.Fatalf("expected reprovision with egress=true and retry with egress=false")
	}
}
