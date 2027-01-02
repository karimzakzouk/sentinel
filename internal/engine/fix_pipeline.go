package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/fixpath"
	"github.com/karimzakzouk/sentinel/internal/forge"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/logs"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/redact"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// FixPipeline orchestrates Source Resolution -> Fix Agent -> Independent Anti-Gaming Judge -> Real Forge PR.
// Kept generic with zero k8s.io imports.
type FixPipeline struct {
	resolver         *resolver.Resolver
	agent            *fixagent.Agent
	judge            *judge.Judge
	forge            forge.Client
	forgeCfg         config.ForgeConfig
	store            store.Store
	ledger           *ledger.Ledger
	notifier         notify.Notifier
	budget           *llm.BudgetTracker // limits template only; each Run gets a fresh tracker
	daily            *llm.DailyCap
	maxTries         int
	candidates       int
	policyMode       string
	runTimeout       time.Duration
	ds               *deferredRuntime
	endpointReporter interface{ LastUsed() (string, string) }
	sem              chan struct{}
}

func NewFixPipeline(
	res *resolver.Resolver,
	ag *fixagent.Agent,
	jdg *judge.Judge,
	fg forge.Client,
	fgCfg config.ForgeConfig,
	st store.Store,
	led *ledger.Ledger,
	not notify.Notifier,
	budget *llm.BudgetTracker,
) *FixPipeline {
	if not == nil {
		not = notify.NoopNotifier{}
	}
	return &FixPipeline{
		resolver:   res,
		agent:      ag,
		judge:      jdg,
		forge:      fg,
		forgeCfg:   fgCfg,
		store:      st,
		ledger:     led,
		notifier:   not,
		budget:     budget,
		maxTries:   3,
		candidates: 4,
		ds:         newDeferredRuntime(),
	}
}

// WithDailyCap attaches the optional global rolling daily cap.
func (fp *FixPipeline) WithDailyCap(d *llm.DailyCap) *FixPipeline {
	fp.daily = d
	return fp
}

func (fp *FixPipeline) WithEndpointReporter(r interface{ LastUsed() (string, string) }) *FixPipeline {
	fp.endpointReporter = r
	return fp
}

func (fp *FixPipeline) WithRunTimeout(d time.Duration) *FixPipeline {
	fp.runTimeout = d
	return fp
}

func (fp *FixPipeline) WithCandidates(n int) *FixPipeline {
	if n > 0 {
		fp.candidates = n
	}
	return fp
}

func (fp *FixPipeline) WithPolicyMode(mode string) *FixPipeline {
	fp.policyMode = mode
	return fp
}

func (fp *FixPipeline) WithMaxConcurrent(n int) *FixPipeline {
	if n > 0 {
		fp.sem = make(chan struct{}, n)
	}
	return fp
}

// Run resolves the buggy commit, invokes the real LLM Fix Agent, verifies with the Independent Judge,
// and opens a real PR on the fixture/target repository if approved.
func (fp *FixPipeline) Run(ctx context.Context, inc core.Incident, buggyEntity core.Entity, buggyImage, errorLogs string) {
	if fp == nil || fp.resolver == nil || fp.agent == nil || fp.judge == nil {
		return
	}
	src, err := fp.resolver.ResolveWithContext(ctx, buggyEntity, buggyImage, nil)
	if err != nil || src.RepoURL == "" {
		return
	}
	log.Printf("fix-pipeline[%s]: resolved repo=%s commit=%s via %s", inc.ID, src.RepoURL, src.Commit, src.Method)

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	x := &fixExecution{
		job: store.DeferredFix{
			IncidentID: inc.ID,
			Incident:   inc,
			Entity:     buggyEntity,
			RepoURL:    src.RepoURL,
			CommitSHA:  src.Commit,
			BaseBranch: src.BaseBranch,
			BuggyImage: buggyImage,
			ErrorLogs:  errorLogs,
			StartedAt:  fp.now(),
		},
		cancel: cancel,
	}
	fp.ds.mu.Lock()
	if _, running := fp.ds.active[inc.ID]; running {
		fp.ds.mu.Unlock()
		log.Printf("fix-pipeline[%s]: a fix is already running for this incident", inc.ID)
		return
	}
	if ds, ok := fp.store.(store.DeferredFixStore); ok {
		pending, err := ds.ListDeferredFixes(ctx)
		if err != nil {
			fp.ds.mu.Unlock()
			log.Printf("fix-pipeline[%s]: check pending fixes: %v", inc.ID, err)
			return
		}
		for _, d := range pending {
			if d.IncidentID == inc.ID {
				fp.ds.mu.Unlock()
				log.Printf("fix-pipeline[%s]: a deferred fix is already pending for this incident", inc.ID)
				return
			}
		}
	}
	fp.ds.active[inc.ID] = x
	fp.ds.mu.Unlock()
	defer func() {
		fp.ds.mu.Lock()
		delete(fp.ds.active, inc.ID)
		fp.ds.mu.Unlock()
		fp.wakeDeferred()
	}()

	if fp.store != nil {
		fp.captureBaseline(&x.job)
		x.job.PreviousImages = fp.previousImages(ctx, x.job)
	}
	fp.execute(runCtx, x, src)
	if !x.deferred && !x.terminal {
		var stop *deferredStop
		if errors.As(context.Cause(runCtx), &stop) {
			fp.recordStop(ctx, x.job, stop)
		}
	}
}

func (fp *FixPipeline) execute(ctx context.Context, x *fixExecution, src resolver.ResolvedSource) {
	inc := x.job.Incident
	errorLogs := x.job.ErrorLogs
	// The job carries the incident as it was when the fix was enqueued. Later signals (for
	// example eBPF HTTP error-rate samples carrying method/route) are merged into the stored
	// incident afterwards, so reload the latest stored copy before Stage 0 reads the signals.
	if latest, err := fp.store.GetIncident(context.WithoutCancel(ctx), inc.ID); err == nil && len(latest.Signals) >= len(inc.Signals) {
		inc = latest
	}
	if x.resumed {
		incCopy := inc
		if latest, err := fp.store.GetIncident(context.WithoutCancel(ctx), inc.ID); err == nil {
			incCopy = latest
		}
		inc = incCopy
		stop, err := fp.deferredStopReason(context.WithoutCancel(ctx), x.job)
		if err != nil {
			x.detail = fmt.Sprintf("could not verify incident relevance: %v", err)
			return
		}
		if stop != nil {
			fp.recordStop(ctx, x.job, stop)
			x.terminal = true
			return
		}
	}

	if fp.sem != nil {
		select {
		case fp.sem <- struct{}{}:
			defer func() { <-fp.sem }()
		case <-ctx.Done():
			x.detail = "cancelled while waiting for fix concurrency slot"
			return
		}
	}

	if !x.resumed && fp.runTimeout > 0 {
		var cancelTimeout context.CancelFunc
		ctx, cancelTimeout = context.WithTimeout(ctx, fp.runTimeout)
		defer cancelTimeout()
	}

	baseDir, err := os.MkdirTemp("", "sentinel-base-*")
	if err != nil {
		log.Printf("fix-pipeline[%s]: mkdir base: %v", inc.ID, err)
		return
	}
	defer func() { _ = os.RemoveAll(baseDir) }()

	cloneToken := ""
	if fp.forgeCfg.TokenEnv != "" {
		cloneToken = os.Getenv(fp.forgeCfg.TokenEnv)
	}
	repoForge := fp.forge
	forgeProvider := fp.forgeCfg.Provider
	if dc, ok := fp.forge.(forge.DiscoveryClient); ok {
		detected := dc.ForRepo(ctx, src.RepoURL)
		repoForge = detected
		forgeProvider = detected.Provider()
	} else {
		forgeProvider, _ = forge.DetectForge(ctx, src.RepoURL, fp.forgeCfg.Provider, fp.forgeCfg.BaseURL, cloneToken, nil)
	}
	candidates := src.CandidateCommits
	if len(candidates) == 0 && src.Commit != "" {
		candidates = []string{src.Commit}
	}
	if err := gitCloneAndCheckout(ctx, src.RepoURL, candidates, baseDir, forgeProvider, cloneToken); err != nil {
		log.Printf("fix-pipeline[%s]: clone failed: %v", inc.ID, err)
		x.detail = fmt.Sprintf("clone failed: %v", err)
		if fp.ledger != nil {
			_, _ = fp.ledger.Record(ctx, inc.ID, "fix_pipeline", "clone_failed", map[string]string{"error": err.Error()})
		}
		return
	}

	errSig := extractErrorSignature(inc, errorLogs)
	repoFiles := failureid.ListRepoFiles(baseDir)
	failID := failureid.ExtractFromIncident(inc, errorLogs, repoFiles)
	incEvidence := buildIncidentEvidenceText(inc, errorLogs)
	rootCause := inc.Title
	if inc.Investigation != nil && inc.Investigation.RootCauseDefect != "" {
		rootCause = inc.Investigation.RootCauseDefect
	}

	var approvedProp fixagent.FixProposal
	var finalJudgment judge.Judgment

	// Fresh per-incident budget: limits come from configuration, spend starts at zero for this incident.
	var incidentBudget *llm.BudgetTracker
	if fp.budget != nil {
		maxTok, maxUSD := fp.budget.Limits()
		incidentBudget = llm.NewBudgetTracker(maxTok, maxUSD)
		incidentBudget.RestoreUsage(x.job.UsedTokens, x.job.UsedUSD)
		x.budget = incidentBudget
		if x.resumed {
			incidentBudget.OnUsage(func() { fp.persistRunningBudget(ctx, x) })
		}
	}
	ctx = llm.WithBudget(ctx, incidentBudget)

	for deferred := 0; deferred < 1; deferred++ {
		if bErr := incidentBudget.Check(); bErr != nil {
			fp.recordBudgetExceeded(ctx, inc, bErr)
			return
		}
		if dErr := fp.daily.Check(ctx); dErr != nil {
			fp.recordBudgetExceeded(ctx, inc, dErr)
			return
		}

		var exhaustedErr *llm.AllEndpointsExhaustedError

		// Pre-discover and freeze the repository's test recipe on BASE once before the agent runs,
		// so the agent can execute its repro-first and fix feedback loops in the sealed sandbox
		// against the exact same frozen recipe and read-only test file list that Judge enforces.
		var frozenRecipe *discovery.FrozenRecipe
		var frozenTestSet map[string]bool
		sbxSession := fp.judge.NewSession(inc.ID)
		defer sbxSession.Release(ctx)
		discRecipe, frozenHashes, discErr := fp.judge.DiscoverRecipeForEntity(ctx, inc.ID, inc.EntityID, src.RepoURL, baseDir, 5*time.Minute)
		if discErr != nil {
			if errors.Is(discErr, llm.ErrBudgetExceeded) {
				fp.recordBudgetExceeded(ctx, inc, discErr)
				return
			}
			if errors.As(discErr, &exhaustedErr) {
				log.Printf("fix-pipeline[%s]: all LLM endpoints exhausted during recipe discovery: %v", inc.ID, exhaustedErr)
			} else {
				log.Printf("fix-pipeline[%s]: pre-discovery error (falling back to Judge discovery): %v", inc.ID, discErr)
			}
		} else {
			frozenRecipe = &discRecipe
			frozenTestSet = make(map[string]bool, len(frozenHashes))
			for p := range frozenHashes {
				frozenTestSet[p] = true
			}
		}

		feedback := ""
		if exhaustedErr == nil {
			recentDiff, triggerSummary, lastGoodRev := extractRecentDeployDiff(ctx, baseDir, inc, x.job.PreviousImages)
			var runSeq int
			var testRunner fixagent.TestRunner
			if frozenRecipe != nil && frozenRecipe.Verified && len(frozenRecipe.TestCommand) > 0 {
				recCopy := *frozenRecipe
				testRunner = func(rCtx context.Context, wsDir string) (fixagent.TestRunResult, error) {
					runSeq++
					res, rErr := sbxSession.Run(rCtx, fmt.Sprintf("%s-r%d", inc.ID, runSeq), wsDir, recCopy, 2*time.Minute)
					if rErr != nil {
						return fixagent.TestRunResult{}, rErr
					}
					out := res.Stdout + "\n" + res.Stderr
					cnt, ok := discovery.ParseTestCount(out)
					return fixagent.TestRunResult{ExitCode: res.ExitCode, Output: out, TestCount: cnt, CountOK: ok}, nil
				}
			}

			var runSandboxCmd func(ctx context.Context, wsDir string, cmd []string) (int, string, error)
			if frozenRecipe != nil && frozenRecipe.Verified {
				recCopy := *frozenRecipe
				runSandboxCmd = func(rCtx context.Context, wsDir string, cmd []string) (int, string, error) {
					runSeq++
					customRec := recCopy
					customRec.TestCommand = cmd
					res, rErr := sbxSession.Run(rCtx, fmt.Sprintf("%s-s0-%d", inc.ID, runSeq), wsDir, customRec, 90*time.Second)
					if rErr != nil {
						return 1, "", rErr
					}
					return res.ExitCode, res.Stdout + "\n" + res.Stderr, nil
				}
			}

			outcome, pipeErr := fixpath.RunFiveStage(ctx, fp.agent.Provider(), fp.judge, fixpath.PipelineRequest{
				Incident:         inc,
				BaseRepoDir:      baseDir,
				RepoURL:          src.RepoURL,
				BuggyImage:       x.job.BuggyImage,
				PreviousImages:   splitNonEmpty(x.job.PreviousImages, ","),
				ErrorLogs:        errorLogs,
				ErrorSignature:   errSig,
				FailureIdentity:  failID,
				IncidentEvidence: incEvidence,
				RootCauseDefect:  rootCause,
				RecentDeployDiff: recentDiff,
				TriggerSummary:   triggerSummary,
				LastGoodRevision: lastGoodRev,
				PolicyMode:       fp.policyMode,
				FrozenRecipe:     frozenRecipe,
				FrozenTestFiles:  frozenTestSet,
				NumCandidates:    fp.candidates,
				Timeout:          2 * time.Minute,
				RunSandboxCmd:    runSandboxCmd,
				TestRunner:       testRunner,
				RefreshIncident: func(rCtx context.Context) core.Incident {
					if latest, gErr := fp.store.GetIncident(rCtx, inc.ID); gErr == nil && latest.ID != "" {
						return latest
					}
					return inc
				},
				EvidenceWaitWindow: 20 * time.Second,
				CorrespondenceCheckWithSource: func(cCtx context.Context, out, reproSource string, localizedFailID failureid.FailureIdentity) failureid.CorrespondenceResult {
					outID := failureid.ExtractFromOutput(out, repoFiles)
					outID.ReproSource = reproSource
					corr := failureid.Match(localizedFailID, outID)
					if !corr.Matched && localizedFailID.Ambiguous && !outID.IsCompileOrSetupError && corr.RejectedAs != "environmental_failure" && corr.RejectedAs != "not_executed" {
						if llmCorr, cErr := fp.judge.ProposeCorrespondence(cCtx, localizedFailID, incEvidence, outID); cErr == nil {
							corr = llmCorr
						} else if fp.agent != nil && fp.agent.Provider() != nil {
							if llmCorr2, cErr2 := failureid.ProposeCorrespondence(cCtx, fp.agent.Provider(), localizedFailID, incEvidence, outID); cErr2 == nil {
								corr = llmCorr2
							}
						}
					}
					return corr
				},
				OnReproAttempt: func(rec core.ReproAttemptRecord) {
					fp.recordReproAttempt(context.WithoutCancel(ctx), inc.ID, rec)
				},
			})

			// Persist StageFunnel, RollbackRecommendation, and StructuredRCA on incident & ledger.
			fp.recordStageFunnel(context.WithoutCancel(ctx), inc.ID, outcome.Funnel, outcome.Rollback, outcome.RCA)
			fp.recordCandidateAttempts(context.WithoutCancel(ctx), inc.ID, outcome.Candidates)
			log.Printf("fix-pipeline[%s]: funnel s0_rb=%v s0_repro=%v s1_files=%v s1_steps=%d s2_src=%s s2_ok=%v s3_valid=%d s3_fmt=%s s4_pass=%d s4_veto=%d outcome=%s",
				inc.ID, outcome.Funnel.Stage0RollbackRecommended, outcome.Funnel.Stage0DeterministicRepro, outcome.Funnel.Stage1LocalizedFiles, outcome.Funnel.Stage1Steps, outcome.Funnel.Stage2ReproSource, outcome.Funnel.Stage2ReproAccepted, outcome.Funnel.Stage3SyntaxValid, outcome.Funnel.Stage3EditFormatUsed, outcome.Funnel.Stage4MechanicallyPassed, outcome.Funnel.Stage4CriticVetoed, outcome.Funnel.Stage4Outcome)

			tokens, usd := 0, 0.0
			if incidentBudget != nil {
				tokens, usd = incidentBudget.Totals()
			}
			epName, epModel := "", ""
			if fp.endpointReporter != nil {
				epName, epModel = fp.endpointReporter.LastUsed()
			}
			if fp.ledger != nil {
				_, _ = fp.ledger.Record(ctx, inc.ID, "fix_pipeline", "attempt_result", map[string]any{
					"attempt":  1,
					"approved": outcome.Approved,
					"tier":     outcome.Judgment.Tier,
					"endpoint": epName,
					"model":    epModel,
					"reasons":  outcome.Judgment.Reasons,
					"tokens":   tokens,
					"est_usd":  usd,
					"funnel":   outcome.Funnel,
				})
			}

			if pipeErr != nil {
				if errors.Is(pipeErr, llm.ErrBudgetExceeded) {
					fp.recordBudgetExceeded(ctx, inc, pipeErr)
					return
				}
				if errors.As(pipeErr, &exhaustedErr) {
					log.Printf("fix-pipeline[%s]: all LLM endpoints exhausted: %v", inc.ID, exhaustedErr)
				} else {
					log.Printf("fix-pipeline[%s]: 5-stage pipeline error: %v", inc.ID, pipeErr)
					feedback = pipeErr.Error()
				}
			} else if outcome.Approved {
				approvedProp = outcome.Proposal
				finalJudgment = outcome.Judgment
				log.Printf("fix-pipeline[%s]: 5-stage approved tier=%s endpoint=%s model=%s selected=%d tokens=%d est_usd=%.4f",
					inc.ID, finalJudgment.Tier, epName, epModel, outcome.Funnel.Stage4SelectedCandidate, tokens, usd)
			} else {
				feedback = outcome.Funnel.Stage4Reason
				if feedback == "" {
					feedback = "no candidate cleared all Stage 4 verification and critic gates"
				}
			}
		}

		if finalJudgment.Approved {
			break
		}
		if exhaustedErr != nil {
			// Sanitize the persisted copy; the current execution already used the original logs.
			x.job.ErrorLogs = redact.Text(x.job.ErrorLogs)
			fp.deferFix(ctx, x, exhaustedErr)
			return
		}

		log.Printf("fix-pipeline[%s]: all %d attempts rejected by Judge; no PR opened", inc.ID, fp.maxTries)
		failSummary := strings.TrimSpace(feedback)
		if len(failSummary) > 300 {
			failSummary = failSummary[:300] + "..."
		}
		if failSummary == "" {
			failSummary = fmt.Sprintf("all %d attempts failed or were rejected by the judge", fp.maxTries)
		}
		x.detail = failSummary
		fp.setFixState(context.WithoutCancel(ctx), inc.ID, "fix failed: "+failSummary, nil, nil)
		return
	}

	if !finalJudgment.Approved {
		return
	}
	if !fp.checkDeferredBeforePublishing(ctx, x) {
		return
	}

	if repoForge == nil {
		x.detail = "approved without forge"
		return
	}
	repoRef, err := forge.ParseRepoURL(src.RepoURL)
	if err != nil {
		log.Printf("fix-pipeline[%s]: parse repo url %q: %v", inc.ID, src.RepoURL, err)
		return
	}
	owner, repo := repoRef.Owner, repoRef.Repo
	branch := "sentinel/fix-" + inc.ID
	baseBranch := src.BaseBranch
	if baseBranch == "" {
		baseBranch = fp.forgeCfg.BaseBranch
	}
	if baseBranch == "" {
		baseBranch = resolver.DiscoverRemoteHeadBranch(ctx, baseDir)
	}
	if baseBranch == "" {
		if dc, ok := repoForge.(forge.DiscoveryClient); ok {
			if b, bErr := dc.DefaultBranch(ctx, owner, repo); bErr == nil && b != "" {
				baseBranch = b
			}
		}
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	tok := ""
	if fp.forgeCfg.TokenEnv != "" {
		tok = os.Getenv(fp.forgeCfg.TokenEnv)
	}
	if err := commitAndPushFix(ctx, baseDir, branch, approvedProp, forgeProvider, tok); err != nil {
		log.Printf("fix-pipeline[%s]: git push failed: %v", inc.ID, err)
		if fp.ledger != nil {
			_, _ = fp.ledger.Record(ctx, inc.ID, "fix_pipeline", "push_failed", map[string]string{"error": err.Error()})
		}
		return
	}

	triggerDesc := ""
	if inc.Investigation != nil && inc.Investigation.TriggerChange != nil {
		triggerDesc = inc.Investigation.TriggerChange.Summary
	}
	prBody := forge.FormatPRBody(
		finalJudgment.Tier,
		approvedProp.Summary,
		rootCause,
		triggerDesc,
		strings.Join(finalJudgment.Reasons, "; "),
	)
	if !finalJudgment.Approved || finalJudgment.Tier == core.TierCDraftUnverified {
		log.Printf("fix-pipeline[%s]: refusing PR creation for unverified/unapproved judgment (approved=%v tier=%s)", inc.ID, finalJudgment.Approved, finalJudgment.Tier)
		return
	}
	pr, err := repoForge.CreatePullRequest(ctx, forge.PullRequestInput{
		Owner:            owner,
		Repo:             repo,
		Title:            fmt.Sprintf("fix(%s): %s", inc.ID, truncateStr(approvedProp.Summary, 60)),
		Body:             prBody,
		HeadBranch:       branch,
		BaseBranch:       baseBranch,
		Draft:            finalJudgment.Tier == core.TierCDraftUnverified,
		VerificationTier: finalJudgment.Tier,
	})
	if err != nil {
		log.Printf("fix-pipeline[%s]: CreatePullRequest failed: %v", inc.ID, err)
		if fp.ledger != nil {
			_, _ = fp.ledger.Record(ctx, inc.ID, "fix_pipeline", "pr_failed", map[string]string{"error": err.Error()})
		}
		return
	}

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if latest, gErr := fp.store.GetIncident(saveCtx, inc.ID); gErr == nil {
		latest.PRURL = pr.URL
		latest.VerificationTier = finalJudgment.Tier
		latest.FixStatus = "pr_opened"
		latest.FixNextRetryAt = nil
		latest.FixDeferralExpiresAt = nil
		latest.UpdatedAt = time.Now().UTC()
		_ = fp.store.SaveIncident(saveCtx, latest)
	}
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(saveCtx, inc.ID, "forge", "pr_opened", map[string]any{
			"pr_url":            pr.URL,
			"pr_number":         pr.Number,
			"branch":            branch,
			"verification_tier": finalJudgment.Tier,
		})
	}
	_ = fp.notifier.Notify(saveCtx, notify.Event{
		Title:      "Fix PR opened: " + pr.URL,
		Severity:   inc.Severity,
		IncidentID: inc.ID,
		EntityID:   inc.EntityID,
		State:      core.IncidentResolved,
		Summary:    fmt.Sprintf("Tier=%s PR=%s", finalJudgment.Tier, pr.URL),
	})
	log.Printf("fix-pipeline[%s]: opened REAL PR %s (tier=%s)", inc.ID, pr.URL, finalJudgment.Tier)
}

func extractErrorSignature(inc core.Incident, logsText string) string {
	for _, s := range inc.Signals {
		if tmpl := s.Labels["template"]; tmpl != "" {
			if sig := logs.StableSignatureFromTemplate(tmpl); sig != "" {
				return sig
			}
		}
	}
	return logs.ExtractSignatureFromLogs(logsText)
}

func gitCloneAndCheckout(ctx context.Context, repoURL string, candidateCommits []string, destDir, provider, token string) error {
	cloneURL := repoURL
	isHTTP := strings.HasPrefix(cloneURL, "https://") || strings.HasPrefix(cloneURL, "http://")
	if isHTTP && !strings.HasSuffix(cloneURL, ".git") {
		cloneURL += ".git"
	}
	args := []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	if authHdr := forge.GitAuthHeader(provider, token); authHdr != "" && isHTTP {
		args = append(args, "-c", "http.extraHeader="+authHdr)
	}
	args = append(args, "clone", cloneURL, destDir)
	cmd := exec.CommandContext(ctx, "git", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git clone: %w (%s)", err, string(out))
	}
	if len(candidateCommits) == 0 {
		return nil
	}
	var verifiedSHA string
	for _, cand := range candidateCommits {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if sha, ok := resolver.VerifyCommitExists(ctx, destDir, cand); ok {
			verifiedSHA = sha
			break
		}
		// Try fetching the specific commit once (e.g. non-default branch or unadvertised commit)
		fetchArgs := []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", destDir}
		if authHdr := forge.GitAuthHeader(provider, token); authHdr != "" && isHTTP {
			fetchArgs = append(fetchArgs, "-c", "http.extraHeader="+authHdr)
		}
		fetchArgs = append(fetchArgs, "fetch", "origin", cand)
		_ = exec.CommandContext(ctx, "git", fetchArgs...).Run()
		if sha, ok := resolver.VerifyCommitExists(ctx, destDir, cand); ok {
			verifiedSHA = sha
			break
		}
	}
	if verifiedSHA == "" {
		return fmt.Errorf("none of candidate commits %v exist in repository %s", candidateCommits, repoURL)
	}
	co := exec.CommandContext(ctx, "git", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", destDir, "checkout", verifiedSHA)
	if out, err := co.CombinedOutput(); err != nil {
		return fmt.Errorf("git checkout %s: %w (%s)", verifiedSHA, err, string(out))
	}
	return nil
}

func commitAndPushFix(ctx context.Context, baseDir, branch string, prop fixagent.FixProposal, provider, token string) error {
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", baseDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Sentinel Bot",
			"GIT_AUTHOR_EMAIL=sentinel-bot@users.noreply.github.com",
			"GIT_COMMITTER_NAME=Sentinel Bot",
			"GIT_COMMITTER_EMAIL=sentinel-bot@users.noreply.github.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, string(out))
		}
		return nil
	}
	if err := run("checkout", "-b", branch); err != nil {
		return err
	}
	apply := exec.CommandContext(ctx, "git", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", baseDir, "apply", "--whitespace=nowarn", "-")
	apply.Stdin = strings.NewReader(prop.CodePatch)
	if out, err := apply.CombinedOutput(); err != nil {
		return fmt.Errorf("git apply: %w (%s)", err, string(out))
	}
	if prop.ReproTestPath != "" && prop.ReproTestContent != "" {
		reproRel := judge.ResolveReproTestPath(baseDir, prop.ReproTestPath, prop.ReproTestContent)
		if orig := filepath.ToSlash(filepath.Clean(prop.ReproTestPath)); reproRel != orig {
			_ = os.Remove(filepath.Join(baseDir, filepath.FromSlash(orig)))
		}
		abs := filepath.Join(baseDir, filepath.FromSlash(reproRel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(abs, []byte(prop.ReproTestContent), 0o644); err != nil {
			return err
		}
		// Keep build-system registration (CMake target, binary-crate test module) in the committed PR
		// so the reproduction test is actually compiled by the repository's own build.
		_, _, _ = judge.RegisterReproInBuildConfig(baseDir, reproRel)
	}
	if err := run("add", "-A"); err != nil {
		return err
	}
	if err := run("commit", "-m", "fix: "+truncateStr(prop.Summary, 72)); err != nil {
		return err
	}
	pushArgs := []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false", "-C", baseDir}
	if authHdr := forge.GitAuthHeader(provider, token); authHdr != "" {
		pushArgs = append(pushArgs, "-c", "http.extraHeader="+authHdr)
	}
	pushArgs = append(pushArgs, "push", "origin", branch)
	pushCmd := exec.CommandContext(ctx, "git", pushArgs...)
	if out, err := pushCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push: %w (%s)", err, string(out))
	}
	return nil
}

func truncateStr(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func (fp *FixPipeline) recordBudgetExceeded(ctx context.Context, inc core.Incident, bErr error) {
	statusMsg := fmt.Sprintf("fix skipped: LLM budget exceeded (%v)", bErr)
	log.Printf("fix-pipeline[%s]: %s", inc.ID, statusMsg)
	saveCtx := context.WithoutCancel(ctx)
	if fp.store != nil {
		if latest, gErr := fp.store.GetIncident(saveCtx, inc.ID); gErr == nil {
			latest.FixStatus = statusMsg
			latest.FixNextRetryAt = nil
			latest.FixDeferralExpiresAt = nil
			latest.UpdatedAt = time.Now().UTC()
			_ = fp.store.SaveIncident(saveCtx, latest)
		}
	}
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(saveCtx, inc.ID, "fix_pipeline", "fix_skipped_budget_exceeded", map[string]any{"status": statusMsg})
	}
	if fp.notifier != nil {
		_ = fp.notifier.Notify(saveCtx, notify.Event{
			Title:      "Fix skipped: LLM budget exceeded",
			Severity:   inc.Severity,
			IncidentID: inc.ID,
			EntityID:   inc.EntityID,
			State:      inc.State,
			Summary:    statusMsg,
		})
	}
}

// extractRecentDeployDiff extracts the git diff between the last known good revision and HEAD
// when change tracking / blame identified a trigger change or previous image.
func extractRecentDeployDiff(ctx context.Context, baseDir string, inc core.Incident, prevImages string) (string, string, string) {
	var triggerSummary string
	var candidates []string
	hasTrigger := false

	if inc.Investigation != nil && inc.Investigation.TriggerChange != nil {
		tc := inc.Investigation.TriggerChange
		hasTrigger = true
		triggerSummary = strings.TrimSpace(tc.Summary)
		for _, k := range []string{"revision", "commit", "sha", "tag"} {
			if v, ok := tc.Before[k].(string); ok && strings.TrimSpace(v) != "" {
				candidates = append(candidates, strings.TrimSpace(v))
			}
		}
		if prevImg := imageString(tc.Before["images"]); prevImg != "" {
			if tag := imageTagRef(prevImg); tag != "" {
				candidates = append(candidates, tag)
			}
		}
	}
	if prevImages != "" {
		if tag := imageTagRef(prevImages); tag != "" {
			candidates = append(candidates, tag)
		}
	}

	headOut, err := exec.CommandContext(ctx, "git", "-C", baseDir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", triggerSummary, ""
	}
	headSHA := strings.TrimSpace(string(headOut))

	for _, cand := range candidates {
		if prevSHA, ok := resolver.VerifyCommitExists(ctx, baseDir, cand); ok && prevSHA != headSHA {
			logOut, _ := exec.CommandContext(ctx, "git", "-C", baseDir, "log", "--oneline", prevSHA+".."+headSHA).Output()
			diffOut, dErr := exec.CommandContext(ctx, "git", "-C", baseDir, "diff", "--stat", "-p", prevSHA+".."+headSHA).Output()
			if dErr == nil && len(strings.TrimSpace(string(diffOut))) > 0 {
				var b strings.Builder
				fmt.Fprintf(&b, "Commits (%s..%s):\n%s\nDiff:\n%s", prevSHA[:minInt(8, len(prevSHA))], headSHA[:minInt(8, len(headSHA))], strings.TrimSpace(string(logOut)), string(diffOut))
				return b.String(), triggerSummary, prevSHA
			}
		}
	}

	if hasTrigger {
		showOut, sErr := exec.CommandContext(ctx, "git", "-C", baseDir, "show", "--stat", "-p", "HEAD").Output()
		if sErr == nil && len(strings.TrimSpace(string(showOut))) > 0 {
			parent := ""
			if pOut, pErr := exec.CommandContext(ctx, "git", "-C", baseDir, "rev-parse", "--verify", "HEAD^").Output(); pErr == nil {
				parent = strings.TrimSpace(string(pOut))
			}
			return string(showOut), triggerSummary, parent
		}
	}
	return "", triggerSummary, ""
}

func imageTagRef(img string) string {
	img = strings.TrimSpace(img)
	if idx := strings.IndexByte(img, ','); idx >= 0 {
		img = strings.TrimSpace(img[:idx])
	}
	if at := strings.IndexByte(img, '@'); at >= 0 {
		img = img[:at]
	}
	if colon := strings.LastIndexByte(img, ':'); colon >= 0 {
		tag := strings.TrimSpace(img[colon+1:])
		if tag != "" && !strings.Contains(tag, "/") {
			return tag
		}
	}
	return ""
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (fp *FixPipeline) recordReproAttempt(ctx context.Context, incidentID string, rec core.ReproAttemptRecord) {
	if fp.store != nil {
		if latest, err := fp.store.GetIncident(ctx, incidentID); err == nil {
			latest.ReproAttempts = append(latest.ReproAttempts, rec)
			if len(latest.ReproAttempts) > failureid.MaxPersistedAttempts {
				latest.ReproAttempts = latest.ReproAttempts[len(latest.ReproAttempts)-failureid.MaxPersistedAttempts:]
			}
			latest.UpdatedAt = time.Now().UTC()
			_ = fp.store.SaveIncident(ctx, latest)
		}
	}
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(ctx, incidentID, "fix_pipeline", "repro_attempt", map[string]any{
			"attempt":        rec.Attempt,
			"step":           rec.Step,
			"phase":          rec.Phase,
			"test_path":      rec.TestPath,
			"command":        rec.Command,
			"exit_code":      rec.ExitCode,
			"accepted":       rec.Accepted,
			"rejected_as":    rec.RejectedAs,
			"failure_reason": rec.FailureReason,
			"matched_facts":  rec.MatchedFacts,
			"missing_facts":  rec.MissingFacts,
		})
	}
}

func buildIncidentEvidenceText(inc core.Incident, rawLogs string) string {
	var parts []string
	if inc.Title != "" {
		parts = append(parts, inc.Title)
	}
	for _, s := range inc.Signals {
		if s.Message != "" {
			parts = append(parts, s.Message)
		}
	}
	if strings.TrimSpace(rawLogs) != "" {
		parts = append(parts, rawLogs)
	}
	return strings.Join(parts, "\n")
}

func (fp *FixPipeline) recordStageFunnel(ctx context.Context, incidentID string, funnel core.StageFunnel, rollback *core.RollbackRecommendation, rca *core.StructuredRCA) {
	if fp.store != nil {
		if latest, err := fp.store.GetIncident(ctx, incidentID); err == nil {
			fCopy := funnel
			latest.StageFunnel = &fCopy
			if rollback != nil {
				latest.RollbackRecommendation = rollback
			}
			if rca != nil {
				latest.StructuredRCA = rca
			}
			latest.UpdatedAt = time.Now().UTC()
			_ = fp.store.SaveIncident(ctx, latest)
		}
	}
	if fp.ledger != nil {
		_, _ = fp.ledger.Record(ctx, incidentID, "fix_pipeline", "stage_funnel", map[string]any{
			"funnel":   funnel,
			"rollback": rollback,
			"rca":      rca,
		})
	}
}

func splitNonEmpty(s, sep string) []string {
	var out []string
	for _, p := range strings.Split(s, sep) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

const maxPersistedCandidateBytes = 20000
const maxPersistedCandidateOutput = 6000

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// recordCandidateAttempts persists Stage 3 candidate diffs and their Stage 4 verdicts
// on the incident so eval artifacts contain them for diagnosis.
func (fp *FixPipeline) recordCandidateAttempts(ctx context.Context, incidentID string, cands []fixpath.EvaluatedCandidate) {
	if len(cands) == 0 || fp.store == nil {
		return
	}
	latest, err := fp.store.GetIncident(ctx, incidentID)
	if err != nil {
		return
	}
	for _, c := range cands {
		patch := c.Candidate.CodePatch
		trunc := false
		if len(patch) > maxPersistedCandidateBytes {
			patch = patch[:maxPersistedCandidateBytes]
			trunc = true
		}
		latest.CandidateAttempts = append(latest.CandidateAttempts, core.CandidateAttemptRecord{
			Index:          c.Candidate.Index,
			Summary:        c.Candidate.Summary,
			EditedFiles:    c.Candidate.EditedFiles,
			EditFormat:     string(c.Candidate.EditFormat),
			SyntaxValid:    c.Candidate.SyntaxValid,
			CodePatch:      patch,
			PatchTruncated: trunc,
			Approved:       c.Judgment.Approved,
			JudgeReasons:   c.Judgment.Reasons,
			CriticVetoed:   c.CriticVetoed,
			CriticReason:   c.CriticReason,
			BaseOutput:     tailStr(c.Judgment.BaseOutput, maxPersistedCandidateOutput),
			PatchedOutput:  tailStr(c.Judgment.PatchedOutput, maxPersistedCandidateOutput),
			RecordedAt:     time.Now().UTC(),
		})
	}
	if len(latest.CandidateAttempts) > 30 {
		latest.CandidateAttempts = latest.CandidateAttempts[len(latest.CandidateAttempts)-30:]
	}
	latest.UpdatedAt = time.Now().UTC()
	_ = fp.store.SaveIncident(ctx, latest)
	if fp.ledger != nil {
		for _, c := range cands {
			_, _ = fp.ledger.Record(ctx, incidentID, "fix_pipeline", "candidate_attempt", map[string]any{
				"index":    c.Candidate.Index,
				"approved": c.Judgment.Approved,
				"reasons":  c.Judgment.Reasons,
				"vetoed":   c.CriticVetoed,
			})
		}
	}
}
