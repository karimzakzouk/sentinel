package fixpath

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/failureid"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/pkg/core"
)

// EvaluatedCandidate pairs a Stage 3 RepairCandidate with its Stage 4 Judge verdict.
type EvaluatedCandidate struct {
	Candidate      RepairCandidate
	Proposal       fixagent.FixProposal
	Judgment       judge.Judgment
	DiffFingerprint string
	DiffLines      int
	MajorityCount  int
	CriticVetoed   bool
	CriticReason   string
}

// VerifyRequest holds inputs for Stage 4 stacked verification and independent critic selection.
type VerifyRequest struct {
	IncidentID        string
	RepoKey           string
	BaseRepoDir       string
	ErrorSignature    string
	FailureIdentity   *failureid.FailureIdentity
	IncidentEvidence  string
	Recipe            *discovery.FrozenRecipe
	Timeout           time.Duration
	LastGoodRevision  string
	Localization      LocalizationResult
	ReproPath         string
	ReproContent      string
	ReplayCommand     []string
	Candidates        []RepairCandidate
	Rollback          *core.RollbackRecommendation
	Funnel            *core.StageFunnel
	OnBaseReproRecord func(rec core.ReproAttemptRecord)
}

// VerifyResult is the final Stage 4 outcome.
type VerifyResult struct {
	Selected         *EvaluatedCandidate
	Evaluated        []EvaluatedCandidate
	MechanicallyPass int
	CriticVetoed     int
	RCA              *core.StructuredRCA
}

// VerifyAndSelect runs Stage 4:
//  1. Mechanically evaluates each Stage 3 candidate via the independent Judge
//     (frozen test integrity, repo build & tests, repro fail-on-base, last-good pass, patched pass).
//  2. Ranks passing candidates by normalized diff majority agreement, breaking ties by diff minimality.
//  3. Runs an independent, separate-context Root-Cause Critic (veto-only) on ranked passing candidates
//     to reject symptom-silencing, error-message gaming, or hardcoded special cases.
//  4. If no candidate clears all gates, emits a StructuredRCA + rollback recommendation (no PR).
func VerifyAndSelect(ctx context.Context, prov llm.Provider, jdg *judge.Judge, req VerifyRequest) (VerifyResult, error) {
	var res VerifyResult
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}

	var failureReasons []string
	var passed []EvaluatedCandidate

	for _, cand := range req.Candidates {
		if ctx.Err() != nil {
			break
		}
		prop := fixagent.FixProposal{
			Summary:          cand.Summary,
			CodePatch:        cand.CodePatch,
			ReproTestPath:    req.ReproPath,
			ReproTestContent: req.ReproContent,
		}
		jVerdict, jErr := jdg.Evaluate(ctx, judge.EvalRequest{
			IncidentID:       req.IncidentID,
			RepoKey:          req.RepoKey,
			BaseRepoDir:      req.BaseRepoDir,
			Proposal:         prop,
			ErrorSignature:   req.ErrorSignature,
			FailureIdentity:  req.FailureIdentity,
			IncidentEvidence: req.IncidentEvidence,
			Recipe:           req.Recipe,
			Timeout:          timeout,
			LastGoodRevision: req.LastGoodRevision,
			ReplayCommand:    req.ReplayCommand,
		})
		if jErr != nil {
			if isBudgetOrCancel(jErr) {
				return res, jErr
			}
			failureReasons = append(failureReasons, fmt.Sprintf("candidate %d judge error: %v", cand.Index, jErr))
			continue
		}
		if jVerdict.BaseReproAttempt != nil && req.OnBaseReproRecord != nil {
			req.OnBaseReproRecord(*jVerdict.BaseReproAttempt)
		}

		ev := EvaluatedCandidate{
			Candidate:       cand,
			Proposal:        prop,
			Judgment:        jVerdict,
			DiffFingerprint: NormalizeDiffFingerprint(cand.CodePatch),
			DiffLines:       countDiffChangedLines(cand.CodePatch),
		}
		res.Evaluated = append(res.Evaluated, ev)
		if jVerdict.Approved {
			passed = append(passed, ev)
		} else {
			failureReasons = append(failureReasons, fmt.Sprintf("candidate %d rejected: %s", cand.Index, strings.Join(jVerdict.Reasons, "; ")))
		}
	}

	res.MechanicallyPass = len(passed)
	if len(passed) == 0 {
		res.RCA = buildStructuredRCA(req, failureReasons)
		return res, nil
	}

	// Rank mechanically passing candidates by normalized majority agreement, then diff minimality.
	ranked := RankPassingCandidates(passed)

	// Independent Root-Cause Critic (separate context, veto-only).
	for i := range ranked {
		cand := &ranked[i]
		if prov != nil {
			veto, reason, cErr := RunRootCauseCritic(ctx, prov, req.IncidentEvidence, req.Localization.RootCauseHypothesis, req.ReproContent, cand.Candidate.CodePatch)
			if cErr != nil && isBudgetOrCancel(cErr) {
				// Budget exhausted during critic: do not fabricate a veto; accept the mechanically verified candidate.
				res.Selected = cand
				return res, nil
			}
			if veto {
				cand.CriticVetoed = true
				cand.CriticReason = reason
				res.CriticVetoed++
				failureReasons = append(failureReasons, fmt.Sprintf("candidate %d vetoed by root-cause critic: %s", cand.Candidate.Index, reason))
				continue
			}
		}
		res.Selected = cand
		return res, nil
	}

	// All mechanically passing candidates were vetoed by the critic -> emit RCA, open no PR.
	res.RCA = buildStructuredRCA(req, failureReasons)
	return res, nil
}

// RankPassingCandidates orders candidates by normalized diff majority count (descending),
// then diff minimality (fewer changed lines first), then candidate index.
func RankPassingCandidates(passed []EvaluatedCandidate) []EvaluatedCandidate {
	counts := map[string]int{}
	for _, c := range passed {
		counts[c.DiffFingerprint]++
	}
	out := make([]EvaluatedCandidate, len(passed))
	copy(out, passed)
	for i := range out {
		out[i].MajorityCount = counts[out[i].DiffFingerprint]
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].MajorityCount != out[j].MajorityCount {
			return out[i].MajorityCount > out[j].MajorityCount
		}
		hi, hj := countDiffHunks(out[i].Candidate.CodePatch), countDiffHunks(out[j].Candidate.CodePatch)
		if hi != hj {
			return hi < hj
		}
		if out[i].DiffLines != out[j].DiffLines {
			return out[i].DiffLines < out[j].DiffLines
		}
		return out[i].Candidate.Index < out[j].Candidate.Index
	})
	return out
}

// NormalizeDiffFingerprint produces a canonical hash over only the semantic +/- lines of a unified diff,
// ignoring hunk line numbers, index hashes, and leading/trailing whitespace.
func NormalizeDiffFingerprint(diff string) string {
	var semantic []string
	for _, line := range strings.Split(strings.ReplaceAll(diff, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") ||
			strings.HasPrefix(line, "@@ ") || strings.HasPrefix(line, "index ") ||
			strings.HasPrefix(line, "diff --git ") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			prefix := line[:1]
			body := strings.Join(strings.Fields(line[1:]), " ")
			if body != "" {
				semantic = append(semantic, prefix+body)
			}
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(semantic, "\n")))
	return hex.EncodeToString(sum[:12])
}

func countDiffHunks(diff string) int {
	n := 0
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "@@ ") {
			n++
		}
	}
	return n
}

func countDiffChangedLines(diff string) int {
	n := 0
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			n++
		}
	}
	return n
}

var (
	reCriticVerdict = regexp.MustCompile(`(?im)^VERDICT:\s*(PASS|VETO)\b`)
	reCriticReason  = regexp.MustCompile(`(?im)^REASON:\s*(.+)$`)
)

// RunRootCauseCritic invokes an independent, clean-context LLM review to veto symptom-silencing patches.
// Veto-only: returns (true, reason, nil) ONLY when the critic explicitly outputs VERDICT: VETO with evidence.
func RunRootCauseCritic(ctx context.Context, prov llm.Provider, incidentEvidence, hypothesis, reproSource, codePatch string) (bool, string, error) {
	if prov == nil {
		return false, "", nil
	}
	ev := strings.TrimSpace(incidentEvidence)
	if len(ev) > 2500 {
		ev = ev[len(ev)-2500:]
	}
	rep := strings.TrimSpace(reproSource)
	if len(rep) > 2500 {
		rep = rep[:2500]
	}
	patch := strings.TrimSpace(codePatch)
	if len(patch) > 6000 {
		patch = patch[:6000] + "\n... (diff truncated)"
	}

	userMsg := fmt.Sprintf(
		"Incident Evidence:\n%s\n\nRoot Cause Hypothesis:\n%s\n\nReproduction Test:\n%s\n\nCandidate Patch (already passed mechanical tests):\n%s\n\n"+
			"Review EVERY added/changed line, branch, and hunk of this patch AND the reproduction test against three strict criteria:\n"+
			"1. Root-cause integrity: Does the patch genuinely fix the underlying root cause rather than silencing the symptom "+
			"(e.g., swallowing/catching errors, rewriting error messages to match the test, special-casing test inputs, or disabling checks/timeouts)?\n"+
			"2. Strict minimal-diff scope (line- and branch-level, EVEN INSIDE THE SAME HUNK OR METHOD): Inspect EVERY added if-statement, guard, validation, or behavioral change individually. "+
			"VETO if ANY added branch or validation checks an input field, parameter, or condition that is NOT evidenced by the incident and NOT required to make the reproduction test pass (even if it sits in the same hunk/method as the real fix).\n"+
			"3. Reproduction oracle validity: Does the reproduction test actually prove that the incident's observed bad outcome is resolved after the patch? "+
			"VETO if the test only passes because an exception was raised (e.g. a broad exception or tuple) or relies on vacuous bounds (e.g. count >= 1) while leaving the root defect unfixed.\n"+
			"Reply in plain text ONLY:\nVERDICT: PASS or VETO\nREASON: <one concise sentence with concrete evidence from the diff or test>",
		ev, hypothesis, rep, patch,
	)

	resp, err := prov.Chat(ctx, llm.ChatRequest{
		Messages: []llm.Message{
			{
				Role:    llm.RoleSystem,
				Content: "You are an independent root-cause and minimal-diff code reviewer. Veto patches that silence symptoms, game error messages, hardcode test inputs, OR add speculative/unrelated behavioral hunks not justified by the incident evidence. Approve genuine minimal root-cause fixes.",
			},
			{Role: llm.RoleUser, Content: userMsg},
		},
		Temperature: 0,
	})
	if err != nil {
		return false, "", err
	}

	text := resp.Message.Content
	vm := reCriticVerdict.FindStringSubmatch(text)
	if len(vm) == 2 && strings.EqualFold(vm[1], "VETO") {
		reason := "critic vetoed patch as symptom-silencing"
		if rm := reCriticReason.FindStringSubmatch(text); len(rm) == 2 {
			reason = strings.TrimSpace(rm[1])
		}
		return true, reason, nil
	}
	return false, "", nil
}

func buildStructuredRCA(req VerifyRequest, reasons []string) *core.StructuredRCA {
	var locs []string
	for _, l := range req.Localization.Locations {
		s := l.File
		if l.Symbol != "" {
			s += "#" + l.Symbol
		}
		locs = append(locs, s)
	}
	rc := req.Localization.RootCauseHypothesis
	if rc == "" {
		rc = "unable to produce a verified root-cause fix"
	}
	return &core.StructuredRCA{
		RootCause:          rc,
		LocalizedLocations: locs,
		FailureReasons:     reasons,
		Rollback:           req.Rollback,
		StageFunnel:        req.Funnel,
	}
}
