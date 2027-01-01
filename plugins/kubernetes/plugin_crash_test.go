package kubernetes

import (
	"context"
	"testing"

	"github.com/karimzakzouk/sentinel/pkg/core"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type captureSink struct {
	signals []core.Signal
}

func (c *captureSink) UpsertEntity(context.Context, core.Entity) error     { return nil }
func (c *captureSink) DeleteEntity(context.Context, core.EntityID) error   { return nil }
func (c *captureSink) UpsertRelation(context.Context, core.Relation) error { return nil }
func (c *captureSink) RecordChange(context.Context, core.Change) error     { return nil }
func (c *captureSink) EmitSignal(_ context.Context, s core.Signal) error {
	c.signals = append(c.signals, s)
	return nil
}

func TestHandlePod_EmitsContainerCrashOnNonOOMRestart(t *testing.T) {
	p := New(fake.NewSimpleClientset(), "prod")
	sink := &captureSink{}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "rec-1", Namespace: "prod"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "app",
				RestartCount: 1,
				LastTerminationState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						Reason:   "Error",
						ExitCode: 139,
					},
				},
			}},
		},
	}
	p.handlePod(context.Background(), sink, pod)
	if len(sink.signals) != 1 {
		t.Fatalf("expected 1 signal, got %d (%+v)", len(sink.signals), sink.signals)
	}
	if sink.signals[0].Name != "ContainerCrash" || sink.signals[0].Kind != core.SignalHardFailure {
		t.Fatalf("unexpected signal: %+v", sink.signals[0])
	}
	// Duplicate update with same restart count must not re-emit
	p.handlePod(context.Background(), sink, pod)
	if len(sink.signals) != 1 {
		t.Fatalf("expected no duplicate signal for same restart count, got %d", len(sink.signals))
	}
}
