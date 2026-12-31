package plugin

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/karimzakzouk/sentinel/pkg/core"
	pluginv1 "github.com/karimzakzouk/sentinel/pkg/plugin/proto/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// GRPCPlugin wraps an out-of-process gRPC plugin server speaking sentinel.plugin.v1
// and exposes it through Sentinel's standard SourcePlugin, ActionPlugin, CheckPlugin,
// and SandboxPlugin interfaces.
type GRPCPlugin struct {
	conn    *grpc.ClientConn
	info    PluginInfo
	plugin  pluginv1.PluginServiceClient
	source  pluginv1.SourceServiceClient
	action  pluginv1.ActionServiceClient
	check   pluginv1.CheckServiceClient
	sandbox pluginv1.SandboxServiceClient
	actions []core.ActionSpec
}

// DialGRPC connects to an out-of-process gRPC plugin endpoint and queries its Info/Actions.
func DialGRPC(ctx context.Context, target string, opts ...grpc.DialOption) (*GRPCPlugin, error) {
	if len(opts) == 0 {
		opts = []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	}
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("dial grpc plugin %s: %w", target, err)
	}
	p := &GRPCPlugin{
		conn:    conn,
		plugin:  pluginv1.NewPluginServiceClient(conn),
		source:  pluginv1.NewSourceServiceClient(conn),
		action:  pluginv1.NewActionServiceClient(conn),
		check:   pluginv1.NewCheckServiceClient(conn),
		sandbox: pluginv1.NewSandboxServiceClient(conn),
	}
	infoResp, err := p.plugin.Info(ctx, &pluginv1.InfoRequest{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("query grpc plugin info: %w", err)
	}
	p.info = PluginInfo{
		Name:         infoResp.GetName(),
		Version:      infoResp.GetVersion(),
		Capabilities: infoResp.GetCapabilities(),
	}
	for _, capName := range p.info.Capabilities {
		if capName == "action" {
			actResp, err := p.action.ListActions(ctx, &pluginv1.ListActionsRequest{})
			if err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("list grpc plugin actions: %w", err)
			}
			for _, a := range actResp.GetActions() {
				p.actions = append(p.actions, core.ActionSpec{
					ID:             a.GetId(),
					Plugin:         a.GetPlugin(),
					Description:    a.GetDescription(),
					RiskTier:       core.RiskTier(a.GetRiskTier()),
					RequiredParams: a.GetRequiredParams(),
					SupportsUndo:   a.GetSupportsUndo(),
				})
			}
		}
	}
	return p, nil
}

func (g *GRPCPlugin) Info() PluginInfo { return g.info }

func (g *GRPCPlugin) Health(ctx context.Context) error {
	resp, err := g.plugin.Health(ctx, &pluginv1.HealthRequest{})
	if err != nil {
		return err
	}
	if !resp.GetHealthy() {
		return fmt.Errorf("grpc plugin %s unhealthy: %s", g.info.Name, resp.GetMessage())
	}
	return nil
}

func (g *GRPCPlugin) Close() error { return g.conn.Close() }

func (g *GRPCPlugin) Start(ctx context.Context, sink EventSink) error {
	stream, err := g.source.StreamEvents(ctx, &pluginv1.StreamEventsRequest{})
	if err != nil {
		return err
	}
	go func() {
		for {
			ev, err := stream.Recv()
			if err == io.EOF || err != nil {
				return
			}
			switch payload := ev.Event.(type) {
			case *pluginv1.PluginEvent_EntityUpsert:
				_ = sink.UpsertEntity(ctx, entityFromProto(payload.EntityUpsert))
			case *pluginv1.PluginEvent_EntityDeleteId:
				_ = sink.DeleteEntity(ctx, core.EntityID(payload.EntityDeleteId))
			case *pluginv1.PluginEvent_RelationUpsert:
				r := payload.RelationUpsert
				_ = sink.UpsertRelation(ctx, core.Relation{
					From: core.EntityID(r.GetFrom()),
					To:   core.EntityID(r.GetTo()),
					Kind: r.GetKind(),
				})
			case *pluginv1.PluginEvent_ChangeRecord:
				c := payload.ChangeRecord
				_ = sink.RecordChange(ctx, core.Change{
					ID:         c.GetId(),
					EntityID:   core.EntityID(c.GetEntityId()),
					Kind:       c.GetKind(),
					Actor:      c.GetActor(),
					Summary:    c.GetSummary(),
					Before:     structToMap(c.GetBefore()),
					After:      structToMap(c.GetAfter()),
					Revision:   c.GetRevision(),
					Labels:     c.GetLabels(),
					OccurredAt: tsToTime(c.GetOccurredAt()),
				})
			case *pluginv1.PluginEvent_SignalEmit:
				s := payload.SignalEmit
				_ = sink.EmitSignal(ctx, core.Signal{
					ID:         s.GetId(),
					EntityID:   core.EntityID(s.GetEntityId()),
					Kind:       core.SignalKind(s.GetKind()),
					Name:       s.GetName(),
					Severity:   core.SignalSeverity(s.GetSeverity()),
					Value:      s.GetValue(),
					Unit:       s.GetUnit(),
					Message:    s.GetMessage(),
					TemplateID: s.GetTemplateId(),
					Labels:     s.GetLabels(),
					ObservedAt: tsToTime(s.GetObservedAt()),
				})
			}
		}
	}()
	return nil
}

func (g *GRPCPlugin) Actions() []core.ActionSpec {
	return append([]core.ActionSpec(nil), g.actions...)
}

func (g *GRPCPlugin) Preview(ctx context.Context, req core.ActionRequest) (core.ActionPreview, error) {
	pbReq, err := actionReqToProto(req)
	if err != nil {
		return core.ActionPreview{}, err
	}
	resp, err := g.action.Preview(ctx, pbReq)
	if err != nil {
		return core.ActionPreview{}, err
	}
	return core.ActionPreview{
		Allowed:     resp.GetAllowed(),
		Summary:     resp.GetSummary(),
		BlastRadius: int(resp.GetBlastRadius()),
		Diff:        structToMap(resp.GetDiff()),
		Warnings:    resp.GetWarnings(),
	}, nil
}

func (g *GRPCPlugin) Execute(ctx context.Context, req core.ActionRequest) (core.ActionResult, error) {
	pbReq, err := actionReqToProto(req)
	if err != nil {
		return core.ActionResult{}, err
	}
	resp, err := g.action.Execute(ctx, pbReq)
	if err != nil {
		return core.ActionResult{}, err
	}
	return actionResFromProto(resp), nil
}

func (g *GRPCPlugin) Verify(ctx context.Context, req core.ActionRequest, res core.ActionResult) (core.CheckResult, error) {
	pbReq, err := actionReqToProto(req)
	if err != nil {
		return core.CheckResult{}, err
	}
	pbRes, err := actionResToProto(res)
	if err != nil {
		return core.CheckResult{}, err
	}
	resp, err := g.action.Verify(ctx, &pluginv1.VerifyActionRequest{Request: pbReq, Result: pbRes})
	if err != nil {
		return core.CheckResult{}, err
	}
	return checkResFromProto(resp), nil
}

func (g *GRPCPlugin) Undo(ctx context.Context, req core.ActionRequest, res core.ActionResult) (core.ActionResult, error) {
	pbReq, err := actionReqToProto(req)
	if err != nil {
		return core.ActionResult{}, err
	}
	pbRes, err := actionResToProto(res)
	if err != nil {
		return core.ActionResult{}, err
	}
	resp, err := g.action.Undo(ctx, &pluginv1.UndoActionRequest{Request: pbReq, Result: pbRes})
	if err != nil {
		return core.ActionResult{}, err
	}
	return actionResFromProto(resp), nil
}

func (g *GRPCPlugin) CheckKinds() []core.CheckKind {
	return []core.CheckKind{core.CheckSyntheticProbe, core.CheckSLO}
}

func (g *GRPCPlugin) RunCheck(ctx context.Context, entity core.Entity, params map[string]any) (core.CheckResult, error) {
	pbEnt, err := entityToProto(entity)
	if err != nil {
		return core.CheckResult{}, err
	}
	pbParams, err := mapToStruct(params)
	if err != nil {
		return core.CheckResult{}, err
	}
	resp, err := g.check.RunCheck(ctx, &pluginv1.RunCheckRequest{Entity: pbEnt, Params: pbParams})
	if err != nil {
		return core.CheckResult{}, err
	}
	return checkResFromProto(resp), nil
}

func (g *GRPCPlugin) Run(ctx context.Context, req core.SandboxRunRequest) (core.SandboxRunResult, error) {
	resp, err := g.sandbox.Run(ctx, &pluginv1.SandboxRunRequest{
		RunId:         req.RunID,
		RepoDir:       req.RepoDir,
		Image:         req.Image,
		Command:       req.Command,
		Env:           req.Env,
		Timeout:       durationpb.New(req.Timeout),
		NetworkEgress: req.NetworkEgress,
	})
	if err != nil {
		return core.SandboxRunResult{}, err
	}
	var dur time.Duration
	if resp.GetDuration() != nil {
		dur = resp.GetDuration().AsDuration()
	}
	return core.SandboxRunResult{
		RunID:    resp.GetRunId(),
		ExitCode: int(resp.GetExitCode()),
		Stdout:   resp.GetStdout(),
		Stderr:   resp.GetStderr(),
		Duration: dur,
		TimedOut: resp.GetTimedOut(),
	}, nil
}

func entityFromProto(e *pluginv1.Entity) core.Entity {
	if e == nil {
		return core.Entity{}
	}
	return core.Entity{
		ID:          core.EntityID(e.GetId()),
		Kind:        e.GetKind(),
		Name:        e.GetName(),
		Scope:       e.GetScope(),
		Provider:    e.GetProvider(),
		Labels:      e.GetLabels(),
		Annotations: e.GetAnnotations(),
		Attributes:  structToMap(e.GetAttributes()),
		ObservedAt:  tsToTime(e.GetObservedAt()),
	}
}

func entityToProto(e core.Entity) (*pluginv1.Entity, error) {
	attrs, err := mapToStruct(e.Attributes)
	if err != nil {
		return nil, err
	}
	return &pluginv1.Entity{
		Id:          string(e.ID),
		Kind:        e.Kind,
		Name:        e.Name,
		Scope:       e.Scope,
		Provider:    e.Provider,
		Labels:      e.Labels,
		Annotations: e.Annotations,
		Attributes:  attrs,
		ObservedAt:  timestamppb.New(e.ObservedAt),
	}, nil
}

func actionReqToProto(req core.ActionRequest) (*pluginv1.ActionRequest, error) {
	params, err := mapToStruct(req.Params)
	if err != nil {
		return nil, err
	}
	return &pluginv1.ActionRequest{
		IdempotencyKey: req.IdempotencyKey,
		IncidentId:     req.IncidentID,
		ActionId:       req.ActionID,
		TargetEntity:   string(req.TargetEntity),
		Params:         params,
		Reason:         req.Reason,
	}, nil
}

func actionResFromProto(r *pluginv1.ActionResult) core.ActionResult {
	if r == nil {
		return core.ActionResult{}
	}
	return core.ActionResult{
		IdempotencyKey: r.GetIdempotencyKey(),
		Succeeded:      r.GetSucceeded(),
		Summary:        r.GetSummary(),
		UndoToken:      structToMap(r.GetUndoToken()),
		ExecutedAt:     tsToTime(r.GetExecutedAt()),
		Error:          r.GetError(),
	}
}

func actionResToProto(r core.ActionResult) (*pluginv1.ActionResult, error) {
	tok, err := mapToStruct(r.UndoToken)
	if err != nil {
		return nil, err
	}
	return &pluginv1.ActionResult{
		IdempotencyKey: r.IdempotencyKey,
		Succeeded:      r.Succeeded,
		Summary:        r.Summary,
		UndoToken:      tok,
		ExecutedAt:     timestamppb.New(r.ExecutedAt),
		Error:          r.Error,
	}, nil
}

func checkResFromProto(c *pluginv1.CheckResult) core.CheckResult {
	if c == nil {
		return core.CheckResult{}
	}
	return core.CheckResult{
		CheckID:    c.GetCheckId(),
		EntityID:   core.EntityID(c.GetEntityId()),
		Kind:       core.CheckKind(c.GetKind()),
		Passed:     c.GetPassed(),
		Value:      c.GetValue(),
		Baseline:   c.GetBaseline(),
		SampleSize: int(c.GetSampleSize()),
		Detail:     c.GetDetail(),
		CheckedAt:  tsToTime(c.GetCheckedAt()),
	}
}

func mapToStruct(m map[string]any) (*structpb.Struct, error) {
	if len(m) == 0 {
		return nil, nil
	}
	return structpb.NewStruct(m)
}

func structToMap(s *structpb.Struct) map[string]any {
	if s == nil {
		return nil
	}
	return s.AsMap()
}

func tsToTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}
