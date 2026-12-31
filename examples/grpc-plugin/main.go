package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	pluginv1 "github.com/karimzakzouk/sentinel/pkg/plugin/proto/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// FeatureFlagPlugin is an example out-of-process gRPC plugin demonstrating how any external
// system (e.g. LaunchDarkly, internal CD, AWS) plugs into Sentinel without touching Sentinel core.
type FeatureFlagPlugin struct {
	pluginv1.UnimplementedPluginServiceServer
	pluginv1.UnimplementedActionServiceServer
	pluginv1.UnimplementedCheckServiceServer
	mu    sync.Mutex
	flags map[string]bool
}

func NewFeatureFlagPlugin() *FeatureFlagPlugin {
	return &FeatureFlagPlugin{flags: map[string]bool{"new_checkout": true}}
}

func (f *FeatureFlagPlugin) Info(context.Context, *pluginv1.InfoRequest) (*pluginv1.InfoResponse, error) {
	return &pluginv1.InfoResponse{
		Name:         "example-feature-flags",
		Version:      "1.0.0",
		Capabilities: []string{"action", "check"},
	}, nil
}

func (f *FeatureFlagPlugin) Health(context.Context, *pluginv1.HealthRequest) (*pluginv1.HealthResponse, error) {
	return &pluginv1.HealthResponse{Healthy: true, Message: "ok"}, nil
}

func (f *FeatureFlagPlugin) ListActions(context.Context, *pluginv1.ListActionsRequest) (*pluginv1.ListActionsResponse, error) {
	return &pluginv1.ListActionsResponse{
		Actions: []*pluginv1.ActionSpec{{
			Id:             "flags.disable",
			Plugin:         "example-feature-flags",
			Description:    "Disable a feature flag",
			RiskTier:       "reversible_low",
			RequiredParams: []string{"flag"},
			SupportsUndo:   true,
		}},
	}, nil
}

func (f *FeatureFlagPlugin) Preview(_ context.Context, req *pluginv1.ActionRequest) (*pluginv1.ActionPreview, error) {
	flagName := req.GetParams().GetFields()["flag"].GetStringValue()
	if flagName == "" {
		return &pluginv1.ActionPreview{Allowed: false, Summary: "missing flag param"}, nil
	}
	return &pluginv1.ActionPreview{
		Allowed:     true,
		Summary:     fmt.Sprintf("disable feature flag %q", flagName),
		BlastRadius: 1,
	}, nil
}

func (f *FeatureFlagPlugin) Execute(_ context.Context, req *pluginv1.ActionRequest) (*pluginv1.ActionResult, error) {
	flagName := req.GetParams().GetFields()["flag"].GetStringValue()
	f.mu.Lock()
	prev := f.flags[flagName]
	f.flags[flagName] = false
	f.mu.Unlock()
	tok, _ := structpb.NewStruct(map[string]any{"flag": flagName, "prev": prev})
	return &pluginv1.ActionResult{
		IdempotencyKey: req.GetIdempotencyKey(),
		Succeeded:      true,
		Summary:        fmt.Sprintf("disabled flag %q", flagName),
		UndoToken:      tok,
		ExecutedAt:     timestamppb.New(time.Now().UTC()),
	}, nil
}

func (f *FeatureFlagPlugin) Undo(_ context.Context, req *pluginv1.UndoActionRequest) (*pluginv1.ActionResult, error) {
	fields := req.GetResult().GetUndoToken().GetFields()
	flagName := fields["flag"].GetStringValue()
	prev := fields["prev"].GetBoolValue()
	f.mu.Lock()
	f.flags[flagName] = prev
	f.mu.Unlock()
	return &pluginv1.ActionResult{
		IdempotencyKey: req.GetRequest().GetIdempotencyKey() + ":undo",
		Succeeded:      true,
		Summary:        fmt.Sprintf("restored flag %q to %v", flagName, prev),
		ExecutedAt:     timestamppb.New(time.Now().UTC()),
	}, nil
}

func (f *FeatureFlagPlugin) RunCheck(_ context.Context, req *pluginv1.RunCheckRequest) (*pluginv1.CheckResult, error) {
	flagName := req.GetParams().GetFields()["flag"].GetStringValue()
	f.mu.Lock()
	enabled := f.flags[flagName]
	f.mu.Unlock()
	return &pluginv1.CheckResult{
		CheckId:    "flags.state",
		EntityId:   req.GetEntity().GetId(),
		Kind:       "slo",
		Passed:     !enabled,
		SampleSize: 1,
		Detail:     fmt.Sprintf("flag %q enabled=%v", flagName, enabled),
		CheckedAt:  timestamppb.New(time.Now().UTC()),
	}, nil
}

func main() {
	addr := flag.String("addr", "127.0.0.1:50051", "gRPC listen address")
	flag.Parse()
	lis, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("listen %s: %v", *addr, err)
	}
	srv := grpc.NewServer()
	p := NewFeatureFlagPlugin()
	pluginv1.RegisterPluginServiceServer(srv, p)
	pluginv1.RegisterActionServiceServer(srv, p)
	pluginv1.RegisterCheckServiceServer(srv, p)
	log.Printf("example-feature-flags gRPC plugin listening on %s", *addr)
	if err := srv.Serve(lis); err != nil {
		log.Fatalf("serve: %v", err)
	}
}
