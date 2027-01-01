package sandbox

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestLocalSandboxTimeoutKillsGrandchildren(t *testing.T) {
	sb := NewLocal()
	start := time.Now()
	res, err := sb.Run(context.Background(), core.SandboxRunRequest{
		Command: []string{"sh", "-c", "sleep 30 & wait"},
		Timeout: 300 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Fatalf("expected timeout, got %+v", res)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeout did not stop grandchildren promptly: %s", time.Since(start))
	}
}
