package fixpath

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/karimzakzouk/sentinel/internal/codemap"
	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// PipelineRequest carries all inputs for running the 5-stage fix pipeline end to end.
type PipelineRequest struct {
	Incident            core.Incident
	BaseRepoDir         string
	RepoURL             string
	BuggyImage          string
	PreviousImages      []string
	ErrorLogs           string
	ErrorSignature      string
	FailureIdentity     failureid.FailureIdentity
	IncidentEvidence    string
	RootCauseDefect     string
	RecentDeployDiff    string
	TriggerSummary      string
	LastGoodRevision    string
	PolicyMode          string
	FrozenRecipe        *discovery.FrozenRecipe
	FrozenTestFiles     map[string]bool
	NumCandidates       int
	Timeout             time.Duration
	RunSandboxCmd       func(ctx context.Context, wsDir string, cmd []string) (int, string, error)
	TestRunner          fixagent.TestRunner
	CorrespondenceCheck           func(ctx context.Context, out string) failureid.CorrespondenceResult
	CorrespondenceCheckWithSource func(ctx context.Context, out, reproSource string, inc failureid.FailureIdentity) failureid.CorrespondenceResult
	RefreshIncident     func(ctx context.Context) core.Incident
	EvidenceWaitWindow  time.Duration
	OnReproAttempt      func(rec core.ReproAttemptRecord)
}

// PipelineOutcome is the complete result of Stages 0–4.
type PipelineOutcome struct {
	Approved bool
	Proposal fixagent.FixProposal
	Judgment judge.Judgment
	Rollback *core.RollbackRecommendation
	Funnel   core.StageFunnel
	RCA      *core.StructuredRCA
}

// RunFiveStage executes the evidence-based 5-stage fix pipeline:
//   Stage 0: Model-free rollback correlation + deterministic replay repro
//   Stage 1: Seeded, read-only Tree-sitter RepoMap localization
//   Stage 2: Isolated model-written repro (only when Stage 0 had no replay)
//   Stage 3: Decoupled multi-candidate plain-text repair + adaptive format + syntax gate
//   Stage 4: Stacked mechanical verification + majority/minimality ranking + independent critic veto + RCA fallback
func RunFiveStage(ctx context.Context, prov llm.Provider, jdg *judge.Judge, req PipelineRequest) (PipelineOutcome, error) {
	var out PipelineOutcome
	out.Funnel = core.StageFunnel{}

	crashVitals := extractCrashVitals(req.Incident)
	logTail := req.ErrorLogs
	if len(logTail) > 4000 {
		logTail = logTail[len(logTail)-4000:]
	}

	// --- STAGE 0: Model-Free Fast Path (Rollback Correlation + Deterministic Replay) ---
	out.Rollback = CorrelateDeploy(
		req.Incident,
		req.RecentDeployDiff,
		req.TriggerSummary,
		req.LastGoodRevision,
		req.BuggyImage,
		req.PreviousImages,
		req.PolicyMode,
	)
	if out.Rollback != nil && out.Rollback.Recommended {
		out.Funnel.Stage0RollbackRecommended = true
	}

	waitWin := req.EvidenceWaitWindow
	if waitWin == 0 && req.RefreshIncident != nil {
		waitWin = 20 * time.Second
	}
	var capReq *CapturedRequest
	req.Incident, capReq = WaitForRequestEvidence(ctx, req.Incident, req.ErrorLogs, req.FailureIdentity, req.FrozenRecipe, req.RefreshIncident, waitWin, 2*time.Second)
	var detRepro *DeterministicRepro
	if req.RunSandboxCmd != nil {
		var reason string
		detRepro, reason = TryDeterministicReplay(ctx, prov, req.FrozenRecipe, req.Incident, req.ErrorLogs, req.FailureIdentity, req.BaseRepoDir, func(rCtx context.Context, cmd []string) (int, string, error) {
			return req.RunSandboxCmd(rCtx, req.BaseRepoDir, cmd)
		})
		out.Funnel.Stage0DeterministicRepro = detRepro != nil
		out.Funnel.Stage0ReproReason = reason
		// A replay that exits non-zero is not automatically the incident. If its
		// observed failure does not correspond to the incident facts, do not let it
		// suppress Stage 2; fall through to a model-written repro.
		if detRepro != nil {
			repoFiles := failureid.ListRepoFiles(req.BaseRepoDir)
			outID := failureid.ExtractFromOutput(detRepro.BaseOutput, repoFiles)
			corr := failureid.Match(req.FailureIdentity, outID)
			if req.CorrespondenceCheckWithSource != nil {
				corr = req.CorrespondenceCheckWithSource(ctx, detRepro.BaseOutput, "", req.FailureIdentity)
			} else if req.CorrespondenceCheck != nil {
				corr = req.CorrespondenceCheck(ctx, detRepro.BaseOutput)
			}
			if !corr.Matched {
				reason = fmt.Sprintf("stage 0 replay failed on base but did not correspond to the incident (%s); falling back to Stage 2", corr.Reason)
				detRepro = nil
				out.Funnel.Stage0DeterministicRepro = false
				out.Funnel.Stage0ReproReason = reason
			}
		}
	} else {
		out.Funnel.Stage0ReproReason = "sandbox replay runner not configured"
	}

	// Build Tree-sitter RepoMap once for Stage 1, 2, 3.
	rm, _ := codemap.Build(req.BaseRepoDir)

	// --- STAGE 1: Seeded, Read-Only Structured Localization ---
	loc, locErr := Localize(ctx, prov, LocalizationRequest{
		IncidentID:       req.Incident.ID,
		RepoMap:          rm,
		FailureIdentity:  req.FailureIdentity,
		CapturedRequest:  capReq,
		RootCauseDefect:  req.RootCauseDefect,
		CrashVitals:      crashVitals,
		LogTail:          logTail,
		RecentDeployDiff: req.RecentDeployDiff,
		MaxSteps:         5,
	})
	out.Funnel.Stage1Steps = loc.Steps
	for _, l := range loc.Locations {
		out.Funnel.Stage1LocalizedFiles = append(out.Funnel.Stage1LocalizedFiles, l.File)
		req.FailureIdentity.LocalizedFiles = append(req.FailureIdentity.LocalizedFiles, l.File)
		if l.Symbol != "" {
			req.FailureIdentity.LocalizedSymbols = append(req.FailureIdentity.LocalizedSymbols, l.Symbol)
		}
	}
	if locErr != nil {
		out.Funnel.Stage4Outcome = "error"
		out.Funnel.Stage4Reason = locErr.Error()
		out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{locErr.Error()})
		return out, locErr
	}

	// --- STAGE 2: Isolated Repro Generation (Fallback Only) ---
	var reproPath, reproContent, reproBaseOut string
	if detRepro != nil {
		out.Funnel.Stage2ReproSource = "stage0_replay"
		out.Funnel.Stage2ReproAccepted = true
		reproBaseOut = detRepro.BaseOutput
	} else if req.FrozenRecipe != nil && req.FrozenRecipe.Verified && len(req.FrozenRecipe.TestCommand) > 0 && req.TestRunner != nil {
		reproWS, err := os.MkdirTemp("", "sentinel-repro-*")
		if err != nil {
			return out, err
		}
		if err := judge.SnapshotBaseRepo(ctx, req.BaseRepoDir, reproWS); err != nil {
			_ = os.RemoveAll(reproWS)
			return out, err
		}
		art, reason, rErr := GenerateIsolatedRepro(ctx, prov, ReproStageRequest{
			IncidentID:          req.Incident.ID,
			WorkspaceDir:        reproWS,
			RepoMap:             rm,
			Localization:        loc,
			FailureIdentity:     req.FailureIdentity,
			CrashVitals:         crashVitals,
			LogTail:             logTail,
			TestCommand:         req.FrozenRecipe.TestCommand,
			BaselineTestCount:   req.FrozenRecipe.BaselineTestCount,
			FrozenTestFiles:               req.FrozenTestFiles,
			DiscoveredTestFiles:           req.FrozenRecipe.DiscoveredTestFiles,
			DependencySummary:             req.FrozenRecipe.DependencySummary,
			SkipPatterns:                  req.FrozenRecipe.SkipPatterns,
			LastGoodRevision:              req.LastGoodRevision,
			SandboxImage:                  req.FrozenRecipe.SandboxImage,
			MaxAttempts:                   4,
			TestRunner:                    req.TestRunner,
			CorrespondenceCheck:           req.CorrespondenceCheck,
			CorrespondenceCheckWithSource: req.CorrespondenceCheckWithSource,
			OnReproAttempt:      req.OnReproAttempt,
		})
		_ = os.RemoveAll(reproWS)
		if rErr != nil {
			out.Funnel.Stage2ReproSource = "stage2_model"
			out.Funnel.Stage2ReproReason = rErr.Error()
			out.Funnel.Stage4Outcome = "error"
			out.Funnel.Stage4Reason = rErr.Error()
			out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{rErr.Error()})
			return out, rErr
		}
		out.Funnel.Stage2ReproSource = "stage2_model"
		if art != nil {
			out.Funnel.Stage2ReproAccepted = true
			out.Funnel.Stage2ReproPath = art.Path
			reproPath = art.Path
			reproContent = art.Content
			reproBaseOut = art.BaseOutput
		} else {
			out.Funnel.Stage2ReproAccepted = false
			out.Funnel.Stage2ReproReason = reason
			out.Funnel.Stage4Outcome = "rca_fallback"
			out.Funnel.Stage4Reason = "Stage 2 could not produce a valid reproduction test: " + reason
			out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{out.Funnel.Stage4Reason})
			return out, nil
		}
	} else {
		out.Funnel.Stage2ReproSource = "none"
		out.Funnel.Stage2ReproReason = "no verified sandbox test recipe; refusing unverified PR (structured RCA + rollback fallback)"
		out.Funnel.Stage4Outcome = "rca_fallback"
		out.Funnel.Stage4Reason = "no empirically verified sandbox test recipe; refusing unverified PR"
		out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{out.Funnel.Stage4Reason})
		return out, nil
	}

	// --- STAGE 3: Decoupled Multi-Candidate Plain-Text Repair ---
	k := req.NumCandidates
	if k <= 0 {
		k = 4
	}
	var skipPatterns []string
	if req.FrozenRecipe != nil {
		skipPatterns = req.FrozenRecipe.SkipPatterns
	}
	var replayCmd []string
	if detRepro != nil {
		replayCmd = detRepro.Command
	}
	var stage3Runner fixagent.TestRunner
	if req.TestRunner != nil && req.FrozenRecipe != nil && req.FrozenRecipe.Verified {
		var runnerMu sync.Mutex
		stage3Runner = func(rCtx context.Context, wsDir string) (fixagent.TestRunResult, error) {
			runnerMu.Lock()
			defer runnerMu.Unlock()
			if len(replayCmd) > 0 && req.RunSandboxCmd != nil {
				code, out, err := req.RunSandboxCmd(rCtx, wsDir, replayCmd)
				if err != nil {
					return fixagent.TestRunResult{}, err
				}
				if code != 0 {
					return fixagent.TestRunResult{ExitCode: code, Output: out}, nil
				}
			}
			return req.TestRunner(rCtx, wsDir)
		}
	}
	cands, usedFmt, cErr := GenerateCandidates(ctx, prov, RepairRequest{
		IncidentID:           req.Incident.ID,
		BaseRepoDir:          req.BaseRepoDir,
		RepoMap:              rm,
		Localization:         loc,
		CrashVitals:          crashVitals,
		LogTail:              logTail,
		RecentDeployDiff:     req.RecentDeployDiff,
		ReproPath:            reproPath,
		ReproContent:         reproContent,
		ReproBaseOutput:      reproBaseOut,
		FrozenTestFiles:      req.FrozenTestFiles,
		SkipPatterns:         skipPatterns,
		NumCandidates:        k,
		MaxRetries:           2,
		TestRunner:           stage3Runner,
		MaxTestFeedbackIters: 3,
	})
	out.Funnel.Stage3CandidatesGenerated = len(cands)
	out.Funnel.Stage3SyntaxValid = len(cands)
	out.Funnel.Stage3EditFormatUsed = string(usedFmt)
	if cErr != nil {
		out.Funnel.Stage4Outcome = "error"
		out.Funnel.Stage4Reason = cErr.Error()
		out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{cErr.Error()})
		return out, cErr
	}
	if len(cands) == 0 {
		out.Funnel.Stage4Outcome = "rca_fallback"
		out.Funnel.Stage4Reason = "Stage 3 produced 0 syntax-valid candidate patches"
		out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{out.Funnel.Stage4Reason})
		return out, nil
	}

	// --- STAGE 4: Stacked Verification + Majority/Minimality Ranking + Independent Critic ---
	failIDCopy := req.FailureIdentity
	vRes, vErr := VerifyAndSelect(ctx, prov, jdg, VerifyRequest{
		IncidentID:        req.Incident.ID,
		RepoKey:           req.RepoURL,
		BaseRepoDir:       req.BaseRepoDir,
		ErrorSignature:    req.ErrorSignature,
		FailureIdentity:   &failIDCopy,
		IncidentEvidence:  req.IncidentEvidence,
		Recipe:            req.FrozenRecipe,
		Timeout:           req.Timeout,
		LastGoodRevision:  req.LastGoodRevision,
		Localization:      loc,
		ReproPath:         reproPath,
		ReproContent:      reproContent,
		ReplayCommand:     replayCmd,
		Candidates:        cands,
		Rollback:          out.Rollback,
		Funnel:            &out.Funnel,
		OnBaseReproRecord: req.OnReproAttempt,
	})
	out.Funnel.Stage4MechanicallyPassed = vRes.MechanicallyPass
	out.Funnel.Stage4CriticVetoed = vRes.CriticVetoed
	if vErr != nil {
		out.Funnel.Stage4Outcome = "error"
		out.Funnel.Stage4Reason = vErr.Error()
		out.RCA = buildStructuredRCA(VerifyRequest{Localization: loc, Rollback: out.Rollback, Funnel: &out.Funnel}, []string{vErr.Error()})
		return out, vErr
	}

	// If Stage 2 used a model-generated repro and 0/K Stage 3 candidates could make the patched
	// test suite pass, the repro's expected post-fix behavior may contradict existing tests or
	// framework semantics. Run ONE bounded Stage 2->3->4 re-attempt with the failure evidence.
	if vRes.Selected == nil && vRes.MechanicallyPass == 0 && detRepro == nil &&
		req.TestRunner != nil && req.FrozenRecipe != nil && req.FrozenRecipe.Verified && ctx.Err() == nil {
		var s4Reasons []string
		for _, ev := range vRes.Evaluated {
			if len(ev.Judgment.Reasons) > 0 {
				s4Reasons = append(s4Reasons, strings.Join(ev.Judgment.Reasons, "; "))
			}
		}
		reproFeedback := fmt.Sprintf(
			"All %d repair candidates failed the patched test suite against your previous reproduction test (%s). Failure summary: %s. "+
				"Verify that your reproduction test's expected post-fix behavior is consistent with the repository's existing tests and runtime framework semantics, then write a corrected reproduction test.",
			len(cands), reproPath, strings.Join(s4Reasons, " | "),
		)
		if len(reproFeedback) > 1500 {
			reproFeedback = reproFeedback[:1500]
		}
		retryRepro, _, retryErr := GenerateIsolatedRepro(ctx, prov, ReproStageRequest{
			WorkspaceDir:                  req.BaseRepoDir,
			RepoMap:                       rm,
			Localization:                  loc,
			FailureIdentity:               req.FailureIdentity,
			CrashVitals:                   crashVitals,
			LogTail:                       logTail,
			TestCommand:                   req.FrozenRecipe.TestCommand,
			BaselineTestCount:             req.FrozenRecipe.BaselineTestCount,
			FrozenTestFiles:               req.FrozenTestFiles,
			DiscoveredTestFiles:           req.FrozenRecipe.DiscoveredTestFiles,
			SkipPatterns:                  req.FrozenRecipe.SkipPatterns,
			SandboxImage:                  req.FrozenRecipe.SandboxImage,
			DependencySummary:             req.FrozenRecipe.DependencySummary,
			InitialFeedback:               reproFeedback,
			MaxAttempts:                   2,
			TestRunner:                    req.TestRunner,
			LastGoodRevision:              req.LastGoodRevision,
			CorrespondenceCheckWithSource: req.CorrespondenceCheckWithSource,
			OnReproAttempt:                req.OnReproAttempt,
		})
		if retryErr == nil && retryRepro != nil {
			reproPath = retryRepro.Path
			reproContent = retryRepro.Content
			reproBaseOut = retryRepro.BaseOutput
			out.Funnel.Stage2ReproPath = reproPath
			retryCands, _, rcErr := GenerateCandidates(ctx, prov, RepairRequest{
				IncidentID:           req.Incident.ID,
				BaseRepoDir:          req.BaseRepoDir,
				RepoMap:              rm,
				Localization:         loc,
				CrashVitals:          crashVitals,
				LogTail:              logTail,
				RecentDeployDiff:     req.RecentDeployDiff,
				ReproPath:            reproPath,
				ReproContent:         reproContent,
				ReproBaseOutput:      reproBaseOut,
				FrozenTestFiles:      req.FrozenTestFiles,
				SkipPatterns:         skipPatterns,
				NumCandidates:        k,
				MaxRetries:           2,
				TestRunner:           stage3Runner,
				MaxTestFeedbackIters: 3,
			})
			if rcErr == nil && len(retryCands) > 0 {
				retryVRes, rvErr := VerifyAndSelect(ctx, prov, jdg, VerifyRequest{
					IncidentID:        req.Incident.ID,
					RepoKey:           req.RepoURL,
					BaseRepoDir:       req.BaseRepoDir,
					ErrorSignature:    req.ErrorSignature,
					FailureIdentity:   &failIDCopy,
					IncidentEvidence:  req.IncidentEvidence,
					Recipe:            req.FrozenRecipe,
					Timeout:           req.Timeout,
					LastGoodRevision:  req.LastGoodRevision,
					Localization:      loc,
					ReproPath:         reproPath,
					ReproContent:      reproContent,
					ReplayCommand:     replayCmd,
					Candidates:        retryCands,
					Rollback:          out.Rollback,
					Funnel:            &out.Funnel,
					OnBaseReproRecord: req.OnReproAttempt,
				})
				if rvErr == nil {
					vRes = retryVRes
					out.Funnel.Stage4MechanicallyPassed = vRes.MechanicallyPass
					out.Funnel.Stage4CriticVetoed = vRes.CriticVetoed
				}
			}
		}
	}

	if vRes.Selected != nil {
		out.Approved = true
		out.Proposal = vRes.Selected.Proposal
		out.Judgment = vRes.Selected.Judgment
		out.Funnel.Stage4SelectedCandidate = vRes.Selected.Candidate.Index
		out.Funnel.Stage4Outcome = "pr_opened"
		out.Funnel.Stage4Reason = fmt.Sprintf("candidate %d selected (majority=%d, diff_lines=%d)",
			vRes.Selected.Candidate.Index, vRes.Selected.MajorityCount, vRes.Selected.DiffLines)
		return out, nil
	}

	out.Funnel.Stage4Outcome = "rca_fallback"
	if vRes.RCA != nil && len(vRes.RCA.FailureReasons) > 0 {
		out.Funnel.Stage4Reason = strings.Join(vRes.RCA.FailureReasons, "; ")
	} else {
		out.Funnel.Stage4Reason = "no candidate passed Stage 4 verification and critic gates"
	}
	out.RCA = vRes.RCA
	return out, nil
}

func extractCrashVitals(inc core.Incident) string {
	var vitals []string
	for _, s := range inc.Signals {
		if s.Kind == core.SignalHardFailure && s.Message != "" {
			vitals = append(vitals, s.Message)
		}
	}
	return strings.Join(vitals, "; ")
}
