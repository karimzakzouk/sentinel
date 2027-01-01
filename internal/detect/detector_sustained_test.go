package detect

import (
	"context"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

func TestDetector_SustainedLogErrors(t *testing.T) {
	det := New(config.DetectionConfig{
		Enabled:           true,
		LogErrorThreshold: 3,
	}, nil, nil)

	// Below threshold -> no detection
	got, err := det.Evaluate(context.Background(), core.Signal{
		EntityID:   "k8s://prod/pod/api-1",
		Kind:       core.SignalLogError,
		Name:       "pod_log_errors",
		Severity:   core.SeverityWarning,
		Value:      2,
		Message:    "ERROR: timeout",
		ObservedAt: time.Now().UTC(),
	})
	if err != nil || got != nil {
		t.Fatalf("expected nil detection below threshold, got=%+v err=%v", got, err)
	}

	// At/above threshold -> sustained_log_errors detection even with zero recent changes
	got, err = det.Evaluate(context.Background(), core.Signal{
		EntityID:   "k8s://prod/pod/api-1",
		Kind:       core.SignalLogError,
		Name:       "pod_log_errors",
		Severity:   core.SeverityWarning,
		Value:      5,
		Message:    "NullPointerException at QuoteService.java:42",
		ObservedAt: time.Now().UTC(),
	})
	if err != nil || got == nil {
		t.Fatalf("expected sustained_log_errors detection, got=%+v err=%v", got, err)
	}
	if got.Kind != "sustained_log_errors" {
		t.Fatalf("kind = %q, want sustained_log_errors", got.Kind)
	}
}
