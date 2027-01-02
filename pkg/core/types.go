package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// EntityID is a canonical URI for anything that can break,
// e.g. "k8s://prod/deployment/checkout" or "aws://us-east-1/lambda/billing".
type EntityID string

// Entity is the first core concept: anything in the environment that can break.
type Entity struct {
	ID          EntityID          `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	Scope       string            `json:"scope"`
	Provider    string            `json:"provider"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Attributes  map[string]any    `json:"attributes,omitempty"`
	ObservedAt  time.Time         `json:"observed_at"`
}

// Relation is a directed topology edge between two entities.
type Relation struct {
	From EntityID `json:"from"`
	To   EntityID `json:"to"`
	Kind string   `json:"kind"` // "owns", "selects", "depends_on", "managed_by", "uses_config"
}

type SignalSeverity string

const (
	SeverityInfo     SignalSeverity = "info"
	SeverityWarning  SignalSeverity = "warning"
	SeverityCritical SignalSeverity = "critical"
)

type SignalKind string

const (
	SignalHardFailure  SignalKind = "hard_failure"
	SignalLogError     SignalKind = "log_error"
	SignalMetricSample SignalKind = "metric_sample"
	SignalAlertWebhook SignalKind = "alert_webhook"
	SignalProbeFailure SignalKind = "probe_failure"
)

// Signal is the second core concept: anything saying something is wrong (or normal telemetry).
type Signal struct {
	ID         string            `json:"id"`
	EntityID   EntityID          `json:"entity_id"`
	Kind       SignalKind        `json:"kind"`
	Name       string            `json:"name"`
	Severity   SignalSeverity    `json:"severity"`
	Value      float64           `json:"value"`
	Unit       string            `json:"unit,omitempty"`
	Message    string            `json:"message,omitempty"`
	TemplateID string            `json:"template_id,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	ObservedAt time.Time         `json:"observed_at"`
}

// Change is the third core concept: anything that changed in the environment.
type Change struct {
	ID         string            `json:"id"`
	EntityID   EntityID          `json:"entity_id"`
	Kind       string            `json:"kind"` // "rollout", "config_hash", "secret_hash", "gitops_sync", "scale", "flag_flip"
	Actor      string            `json:"actor,omitempty"`
	Summary    string            `json:"summary"`
	Before     map[string]any    `json:"before,omitempty"`
	After      map[string]any    `json:"after,omitempty"`
	Revision   string            `json:"revision,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	OccurredAt time.Time         `json:"occurred_at"`
}

type RiskTier string

const (
	RiskRead          RiskTier = "read"
	RiskReversibleLow RiskTier = "reversible_low"
	RiskReversibleMed RiskTier = "reversible_med"
	RiskDestructive   RiskTier = "destructive"
)

// ActionSpec describes a typed action exposed by an ActionPlugin (fourth core concept).
type ActionSpec struct {
	ID             string   `json:"id"`
	Plugin         string   `json:"plugin"`
	Description    string   `json:"description"`
	RiskTier       RiskTier `json:"risk_tier"`
	RequiredParams []string `json:"required_params,omitempty"`
	SupportsUndo   bool     `json:"supports_undo"`
}

type ActionRequest struct {
	IdempotencyKey string         `json:"idempotency_key"`
	IncidentID     string         `json:"incident_id"`
	ActionID       string         `json:"action_id"`
	TargetEntity   EntityID       `json:"target_entity"`
	Params         map[string]any `json:"params,omitempty"`
	Reason         string         `json:"reason"`
}

type ActionPreview struct {
	Allowed     bool           `json:"allowed"`
	Summary     string         `json:"summary"`
	BlastRadius int            `json:"blast_radius"`
	Diff        map[string]any `json:"diff,omitempty"`
	Warnings    []string       `json:"warnings,omitempty"`
}

type ActionResult struct {
	IdempotencyKey string         `json:"idempotency_key"`
	Succeeded      bool           `json:"succeeded"`
	Summary        string         `json:"summary"`
	UndoToken      map[string]any `json:"undo_token,omitempty"`
	ExecutedAt     time.Time      `json:"executed_at"`
	Error          string         `json:"error,omitempty"`
}

type CheckKind string

const (
	CheckReadiness        CheckKind = "readiness"
	CheckTraffic          CheckKind = "traffic"
	CheckSyntheticProbe   CheckKind = "synthetic_probe"
	CheckMetricRegression CheckKind = "metric_regression"
	CheckSLO              CheckKind = "slo"
)

// CheckResult is the fifth core concept: proof of health.
type CheckResult struct {
	CheckID    string    `json:"check_id"`
	EntityID   EntityID  `json:"entity_id"`
	Kind       CheckKind `json:"kind"`
	Passed     bool      `json:"passed"`
	Value      float64   `json:"value"`
	Baseline   float64   `json:"baseline,omitempty"`
	SampleSize int       `json:"sample_size"`
	Detail     string    `json:"detail"`
	CheckedAt  time.Time `json:"checked_at"`
}

// SandboxService describes an ephemeral dependency container (e.g. Postgres, Redis)
// discovered from CI, docker-compose, k8s manifests, or live cluster env and run as a
// sidecar inside the sealed sandbox pod so tests can reach it over loopback/HostAliases.
type SandboxService struct {
	Name        string            `yaml:"name" json:"name"`
	Image       string            `yaml:"image" json:"image"`
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Ports       []int             `yaml:"ports,omitempty" json:"ports,omitempty"`
	HostAliases []string          `yaml:"host_aliases,omitempty" json:"host_aliases,omitempty"`
	Source      string            `yaml:"source,omitempty" json:"source,omitempty"`
}

// SandboxRunRequest is the sixth core concept: isolated fix verification.
type SandboxRunRequest struct {
	RunID         string            `json:"run_id"`
	SessionKey    string            `json:"session_key,omitempty"` // optional warm-pod session key (e.g. incident ID)
	RepoDir       string            `json:"repo_dir"`
	Image         string            `json:"image,omitempty"`
	Command       []string          `json:"command"`
	Env           map[string]string `json:"env,omitempty"`
	Services      []SandboxService  `json:"services,omitempty"`
	Timeout       time.Duration     `json:"timeout"`
	NetworkEgress bool              `json:"network_egress"` // must default to false (sealed)
}

type SandboxRunResult struct {
	RunID    string        `json:"run_id"`
	ExitCode int           `json:"exit_code"`
	Stdout   string        `json:"stdout"`
	Stderr   string        `json:"stderr"`
	Duration time.Duration `json:"duration"`
	TimedOut bool          `json:"timed_out"`
}

// IncidentState tracks the lifecycle of an incident.
type IncidentState string

const (
	IncidentOpen            IncidentState = "open"
	IncidentInvestigating   IncidentState = "investigating"
	IncidentAwaitingApprove IncidentState = "awaiting_approval"
	IncidentMitigating      IncidentState = "mitigating"
	IncidentVerifyingShort  IncidentState = "verifying_short"
	IncidentVerifyingLong   IncidentState = "verifying_long"
	IncidentResolved        IncidentState = "resolved"
	IncidentEscalated       IncidentState = "escalated"
	IncidentRegressed       IncidentState = "regressed"
)

// InvestigationResult explicitly separates the triggering change from the latent root-cause defect.
type InvestigationResult struct {
	Summary         string         `json:"summary"`
	TriggerChange   *Change        `json:"trigger_change,omitempty"`
	RootCauseDefect string         `json:"root_cause_defect,omitempty"`
	Confidence      float64        `json:"confidence"`
	ProposedAction  *ActionRequest `json:"proposed_action,omitempty"`
	Evidence        []string       `json:"evidence,omitempty"`
	FastPath        bool           `json:"fast_path"`
	CompletedAt     time.Time      `json:"completed_at"`
}

type VerificationTier string

const (
	TierASealedDifferential VerificationTier = "tier_a_sealed_differential"
	TierBExternalCIOrReplay VerificationTier = "tier_b_external_ci_or_replay"
	TierCDraftUnverified    VerificationTier = "tier_c_draft_unverified"
)

// PolicyVerdict records the policy engine decision on an incident's proposed action.
type PolicyVerdict struct {
	Decision string `json:"decision"`
	Rule     string `json:"rule"`
	Reason   string `json:"reason"`
}

// VerificationSummary records the outcome of multi-signal verification.
type VerificationSummary struct {
	Passed       bool      `json:"passed"`
	Reason       string    `json:"reason"`
	MannWhitneyP float64   `json:"mann_whitney_p,omitempty"`
	VerifiedAt   time.Time `json:"verified_at"`
}

// ReproAttemptRecord captures size-bounded evidence from a single reproduction test execution
// (either during FixAgent's Phase 1 repro loop or Judge's differential base verification).
type ReproAttemptRecord struct {
	Attempt       int       `json:"attempt"`
	Step          int       `json:"step,omitempty"`
	Phase         string    `json:"phase"` // "fixagent_repro" | "judge_base"
	TestPath      string    `json:"test_path,omitempty"`
	TestSource    string    `json:"test_source,omitempty"`
	Command       []string  `json:"command,omitempty"`
	SandboxImage  string    `json:"sandbox_image,omitempty"`
	ExitCode      int       `json:"exit_code"`
	Output        string    `json:"output,omitempty"`
	Accepted      bool      `json:"accepted"`
	FailureReason string    `json:"failure_reason,omitempty"`
	MatchedFacts  []string  `json:"matched_facts,omitempty"`
	MissingFacts  []string  `json:"missing_facts,omitempty"`
	RejectedAs    string    `json:"rejected_as,omitempty"`
	RecordedAt    time.Time `json:"recorded_at"`
}


// CandidateAttemptRecord is a size-bounded record of one Stage 3 candidate patch and
// its Stage 4 verdict, persisted so eval failures can be diagnosed after the run.
type CandidateAttemptRecord struct {
	Index          int       `json:"index"`
	Summary        string    `json:"summary,omitempty"`
	EditedFiles    []string  `json:"edited_files,omitempty"`
	EditFormat     string    `json:"edit_format,omitempty"`
	SyntaxValid    bool      `json:"syntax_valid"`
	CodePatch      string    `json:"code_patch,omitempty"`
	PatchTruncated bool      `json:"patch_truncated,omitempty"`
	Approved       bool      `json:"approved"`
	JudgeReasons   []string  `json:"judge_reasons,omitempty"`
	CriticVetoed   bool      `json:"critic_vetoed,omitempty"`
	CriticReason   string    `json:"critic_reason,omitempty"`
	BaseOutput     string    `json:"base_output,omitempty"`
	PatchedOutput  string    `json:"patched_output,omitempty"`
	RecordedAt     time.Time `json:"recorded_at"`
}

// RollbackRecommendation captures a Stage 0 model-free rollback recommendation when an incident
// correlates with a recent binary or config deploy. Respects mode & policy (observe mode recommends only).
type RollbackRecommendation struct {
	Recommended    bool   `json:"recommended"`
	Action         string `json:"action"` // "recommend_only" | "eligible_for_rollback"
	PolicyMode     string `json:"policy_mode,omitempty"`
	Reason         string `json:"reason"`
	TriggerSummary string `json:"trigger_summary,omitempty"`
	FromRevision   string `json:"from_revision,omitempty"`
	ToRevision     string `json:"to_revision,omitempty"`
	FromImage      string `json:"from_image,omitempty"`
	ToImage        string `json:"to_image,omitempty"`
}

// StageFunnel records the per-stage outcome of the 5-stage fix pipeline for observability and evals.
type StageFunnel struct {
	Stage0RollbackRecommended bool     `json:"stage0_rollback_recommended,omitempty"`
	Stage0DeterministicRepro  bool     `json:"stage0_deterministic_repro,omitempty"`
	Stage0ReproReason         string   `json:"stage0_repro_reason,omitempty"`
	Stage1LocalizedFiles      []string `json:"stage1_localized_files,omitempty"`
	Stage1Steps               int      `json:"stage1_steps,omitempty"`
	Stage2ReproSource         string   `json:"stage2_repro_source,omitempty"` // "stage0_replay" | "stage2_model" | "none"
	Stage2ReproPath           string   `json:"stage2_repro_path,omitempty"`
	Stage2ReproAccepted       bool     `json:"stage2_repro_accepted,omitempty"`
	Stage2ReproReason         string   `json:"stage2_repro_reason,omitempty"`
	Stage3CandidatesGenerated int      `json:"stage3_candidates_generated,omitempty"`
	Stage3SyntaxValid         int      `json:"stage3_syntax_valid,omitempty"`
	Stage3EditFormatUsed      string   `json:"stage3_edit_format_used,omitempty"`
	Stage4MechanicallyPassed  int      `json:"stage4_mechanically_passed,omitempty"`
	Stage4CriticVetoed        int      `json:"stage4_critic_vetoed,omitempty"`
	Stage4SelectedCandidate   int      `json:"stage4_selected_candidate,omitempty"`
	Stage4Outcome             string   `json:"stage4_outcome,omitempty"` // "pr_opened" | "rca_fallback" | "error"
	Stage4Reason              string   `json:"stage4_reason,omitempty"`
}

// StructuredRCA is emitted when no candidate passes all Stage 4 verification gates.
type StructuredRCA struct {
	RootCause          string                  `json:"root_cause"`
	LocalizedLocations []string                `json:"localized_locations,omitempty"`
	FailureReasons     []string                `json:"failure_reasons,omitempty"`
	Rollback           *RollbackRecommendation `json:"rollback,omitempty"`
	StageFunnel        *StageFunnel            `json:"stage_funnel,omitempty"`
}

type Incident struct {
	ID                   string               `json:"id"`
	EntityID             EntityID             `json:"entity_id"`
	Scope                string               `json:"scope"`
	State                IncidentState        `json:"state"`
	Severity             SignalSeverity       `json:"severity"`
	Title                string               `json:"title"`
	Signals              []Signal             `json:"signals"`
	Investigation        *InvestigationResult `json:"investigation,omitempty"`
	PolicyVerdict        *PolicyVerdict       `json:"policy_verdict,omitempty"`
	Verification         *VerificationSummary `json:"verification,omitempty"`
	ActionResults        []ActionResult       `json:"action_results,omitempty"`
	Checks               []CheckResult        `json:"checks,omitempty"`
	PRURL                string               `json:"pr_url,omitempty"`
	VerificationTier     VerificationTier     `json:"verification_tier,omitempty"`
	FixStatus            string               `json:"fix_status,omitempty"`
	FixNextRetryAt       *time.Time           `json:"fix_next_retry_at,omitempty"`
	FixDeferralExpiresAt *time.Time           `json:"fix_deferral_expires_at,omitempty"`
	FixNotRequired       bool                 `json:"fix_not_required,omitempty"`
	ReproAttempts        []ReproAttemptRecord `json:"repro_attempts,omitempty"`
	CandidateAttempts    []CandidateAttemptRecord `json:"candidate_attempts,omitempty"`
	RollbackRecommendation *RollbackRecommendation `json:"rollback_recommendation,omitempty"`
	StageFunnel          *StageFunnel          `json:"stage_funnel,omitempty"`
	StructuredRCA        *StructuredRCA        `json:"structured_rca,omitempty"`
	OpenedAt             time.Time            `json:"opened_at"`
	UpdatedAt            time.Time            `json:"updated_at"`
}

// LedgerEntry is a tamper-evident hash-chained audit record.
type LedgerEntry struct {
	Seq         int64     `json:"seq"`
	Timestamp   time.Time `json:"timestamp"`
	IncidentID  string    `json:"incident_id,omitempty"`
	Actor       string    `json:"actor"`
	Kind        string    `json:"kind"`
	PayloadJSON string    `json:"payload_json"`
	PrevHash    string    `json:"prev_hash"`
	Hash        string    `json:"hash"`
}

// ComputeHash deterministically computes SHA-256 over the canonical fields of a LedgerEntry.
func (e LedgerEntry) ComputeHash() string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%d|%s|%s|%s|%s|%s",
		e.PrevHash,
		e.Seq,
		e.Timestamp.UTC().Format(time.RFC3339Nano),
		e.IncidentID,
		e.Actor,
		e.Kind,
		e.PayloadJSON,
	)
	return hex.EncodeToString(h.Sum(nil))
}

// MustJSON marshals v to compact JSON, returning "{}" on error.
func MustJSON(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
