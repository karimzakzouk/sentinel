package plugin_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	pluginv1 "github.com/karimzakzouk/sentinel/pkg/plugin/proto/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type testGRPCServer struct {
	pluginv1.UnimplementedPluginServiceServer
	pluginv1.UnimplementedSourceServiceServer
	pluginv1.UnimplementedActionServiceServer
	pluginv1.UnimplementedCheckServiceServer
	pluginv1.UnimplementedSandboxServiceServer
	mu      sync.Mutex
	enabled bool
}

func (s *testGRPCServer) Info(context.Context, *pluginv1.InfoRequest) (*pluginv1.InfoResponse, error) {
	return &pluginv1.InfoResponse{Name: "remote-flags", Version: "1.0.0", Capabilities: []string{"source", "action", "check", "sandbox"}}, nil
}
func (s *testGRPCServer) Health(context.Context, *pluginv1.HealthRequest) (*pluginv1.HealthResponse, error) {
	return &pluginv1.HealthResponse{Healthy: true, Message: "ok"}, nil
}
func (s *testGRPCServer) StreamEvents(_ *pluginv1.StreamEventsRequest, stream grpc.ServerStreamingServer[pluginv1.PluginEvent]) error {
	_ = stream.Send(&pluginv1.PluginEvent{
		Event: &pluginv1.PluginEvent_EntityUpsert{
			EntityUpsert: &pluginv1.Entity{Id: "flags://prod/new_checkout", Kind: "flag", Name: "new_checkout", Scope: "prod", Provider: "remote-flags"},
		},
	})
	_ = stream.Send(&pluginv1.PluginEvent{
		Event: &pluginv1.PluginEvent_SignalEmit{
			SignalEmit: &pluginv1.Signal{Id: "s1", EntityId: "flags://prod/new_checkout", Kind: "hard_failure", Name: "flag_error", Severity: "critical"},
		},
	})
	return nil
}
func (s *testGRPCServer) ListActions(context.Context, *pluginv1.ListActionsRequest) (*pluginv1.ListActionsResponse, error) {
	return &pluginv1.ListActionsResponse{
		Actions: []*pluginv1.ActionSpec{{Id: "flags.disable", Plugin: "remote-flags", RiskTier: "reversible_low", SupportsUndo: true}},
	}, nil
}
func (s *testGRPCServer) Preview(context.Context, *pluginv1.ActionRequest) (*pluginv1.ActionPreview, error) {
	return &pluginv1.ActionPreview{Allowed: true, Summary: "disable flag", BlastRadius: 1}, nil
}
func (s *testGRPCServer) Execute(_ context.Context, req *pluginv1.ActionRequest) (*pluginv1.ActionResult, error) {
	s.mu.Lock()
	s.enabled = false
	s.mu.Unlock()
	tok, _ := structpb.NewStruct(map[string]any{"prev": true})
	return &pluginv1.ActionResult{IdempotencyKey: req.GetIdempotencyKey(), Succeeded: true, Summary: "disabled", UndoToken: tok, ExecutedAt: timestamppb.New(time.Now())}, nil
}
func (s *testGRPCServer) Verify(_ context.Context, req *pluginv1.VerifyActionRequest) (*pluginv1.CheckResult, error) {
	return &pluginv1.CheckResult{CheckId: "flags.verify", EntityId: req.GetRequest().GetTargetEntity(), Kind: "slo", Passed: true, SampleSize: 1}, nil
}
func (s *testGRPCServer) Undo(_ context.Context, req *pluginv1.UndoActionRequest) (*pluginv1.ActionResult, error) {
	s.mu.Lock()
	s.enabled = true
	s.mu.Unlock()
	return &pluginv1.ActionResult{IdempotencyKey: req.GetRequest().GetIdempotencyKey() + ":undo", Succeeded: true, Summary: "restored"}, nil
}
func (s *testGRPCServer) RunCheck(_ context.Context, req *pluginv1.RunCheckRequest) (*pluginv1.CheckResult, error) {
	s.mu.Lock()
	en := s.enabled
	s.mu.Unlock()
	return &pluginv1.CheckResult{CheckId: "flags.check", EntityId: req.GetEntity().GetId(), Kind: "slo", Passed: !en, SampleSize: 1}, nil
}
func (s *testGRPCServer) Run(_ context.Context, req *pluginv1.SandboxRunRequest) (*pluginv1.SandboxRunResult, error) {
	return &pluginv1.SandboxRunResult{RunId: req.GetRunId(), ExitCode: 0, Stdout: "ok", Duration: durationpb.New(10 * time.Millisecond)}, nil
}

type memSink struct {
	mu       sync.Mutex
	entities []core.Entity
	signals  []core.Signal
	sigCh    chan struct{}
}

func (m *memSink) UpsertEntity(_ context.Context, e core.Entity) error {
	m.mu.Lock()
	m.entities = append(m.entities, e)
	m.mu.Unlock()
	return nil
}
func (m *memSink) DeleteEntity(context.Context, core.EntityID) error { return nil }
func (m *memSink) UpsertRelation(context.Context, core.Relation) error { return nil }
func (m *memSink) RecordChange(context.Context, core.Change) error { return nil }
func (m *memSink) EmitSignal(_ context.Context, s core.Signal) error {
	m.mu.Lock()
	m.signals = append(m.signals, s)
	m.mu.Unlock()
	select {
	case m.sigCh <- struct{}{}:
	default:
	}
	return nil
}

func TestGRPCPluginHostEndToEnd(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	impl := &testGRPCServer{enabled: true}
	pluginv1.RegisterPluginServiceServer(srv, impl)
	pluginv1.RegisterSourceServiceServer(srv, impl)
	pluginv1.RegisterActionServiceServer(srv, impl)
	pluginv1.RegisterCheckServiceServer(srv, impl)
	pluginv1.RegisterSandboxServiceServer(srv, impl)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	ctx := context.Background()
	gp, err := plugin.DialGRPC(ctx, lis.Addr().String())
	if err != nil {
		t.Fatalf("dial grpc: %v", err)
	}
	defer func() { _ = gp.Close() }()

	reg := plugin.NewRegistry()
	if err := reg.Register(gp); err != nil {
		t.Fatalf("register grpc plugin: %v", err)
	}
	if err := gp.Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}

	sink := &memSink{sigCh: make(chan struct{}, 1)}
	if err := gp.Start(ctx, sink); err != nil {
		t.Fatalf("start stream: %v", err)
	}
	select {
	case <-sink.sigCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for streamed gRPC signal")
	}

	ap, _, ok := reg.ActionFor("flags.disable")
	if !ok {
		t.Fatal("expected flags.disable registered")
	}
	req := core.ActionRequest{IdempotencyKey: "k1", ActionID: "flags.disable", TargetEntity: "flags://prod/new_checkout"}
	prev, err := ap.Preview(ctx, req)
	if err != nil || !prev.Allowed {
		t.Fatalf("preview: %+v err=%v", prev, err)
	}
	res, err := ap.Execute(ctx, req)
	if err != nil || !res.Succeeded {
		t.Fatalf("execute: %+v err=%v", res, err)
	}
	chk, err := gp.RunCheck(ctx, core.Entity{ID: "flags://prod/new_checkout"}, nil)
	if err != nil || !chk.Passed {
		t.Fatalf("expected check passed after disable: %+v err=%v", chk, err)
	}
	if _, err := ap.Undo(ctx, req, res); err != nil {
		t.Fatalf("undo: %v", err)
	}
	sbRes, err := gp.Run(ctx, core.SandboxRunRequest{RunID: "r1", Command: []string{"true"}})
	if err != nil || sbRes.ExitCode != 0 {
		t.Fatalf("sandbox run: %+v err=%v", sbRes, err)
	}
}
