package debate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

const ContractVersion = "haise.p2.v1"

// ClaimStatus tracks deterministic verification state of a technical claim.
type ClaimStatus string

const (
	ClaimUnverified   ClaimStatus = "UNVERIFIED"
	ClaimSupported    ClaimStatus = "SUPPORTED"
	ClaimRefuted      ClaimStatus = "REFUTED"
	ClaimInconclusive ClaimStatus = "INCONCLUSIVE"
	ClaimSuperseded   ClaimStatus = "SUPERSEDED"
)

// ProvenanceStatus distinguishes reference provenance checks from semantic proof.
type ProvenanceStatus string

const (
	ProvenanceUnchecked  ProvenanceStatus = "PROVENANCE_UNCHECKED"
	ProvenanceValid      ProvenanceStatus = "PROVENANCE_VALID"
	ProvenanceStale      ProvenanceStatus = "PROVENANCE_STALE"
	ProvenanceFabricated ProvenanceStatus = "PROVENANCE_FABRICATED"
	ProvenanceMissing    ProvenanceStatus = "PROVENANCE_MISSING"
)

// EvidenceReference cites a verifiable commit, file/symbol, or execution artifact.
type EvidenceReference struct {
	CommitSHA      string           `json:"commit_sha"`
	FilePath       string           `json:"file_path,omitempty"`
	StartLine      int              `json:"start_line,omitempty"`
	EndLine        int              `json:"end_line,omitempty"`
	Symbol         string           `json:"symbol,omitempty"`
	FileSHA256     string           `json:"file_sha256,omitempty"`
	ArtifactID     string           `json:"artifact_id,omitempty"`
	ArtifactSHA256 string           `json:"artifact_sha256,omitempty"`
	TestResultID   string           `json:"test_result_id,omitempty"`
	VerifiedStatus ProvenanceStatus `json:"verified_status"`
	ValidatorNote  string           `json:"validator_note,omitempty"`
}

// TechnicalClaim is a falsifiable technical assertion made by a Sublead.
type TechnicalClaim struct {
	ClaimID     string              `json:"claim_id"`
	AuthorRole  domain.AgentRole    `json:"author_role"`
	Category    string              `json:"category"` // root_cause | dependency | contract | security | regression | edit_scope
	Target      string              `json:"target,omitempty"`
	Statement   string              `json:"statement"`
	Material    bool                `json:"material"`
	Status      ClaimStatus         `json:"status"`
	References  []EvidenceReference `json:"references"`
	ValidatedBy string              `json:"validated_by,omitempty"`
}

// EngineeringChallenge represents a structured peer objection referencing target claims.
type EngineeringChallenge struct {
	ChallengeID    string              `json:"challenge_id"`
	ChallengerRole domain.AgentRole    `json:"challenger_role"`
	TargetClaimID  string              `json:"target_claim_id"`
	Severity       string              `json:"severity"` // blocking | major | minor
	Rationale      string              `json:"rationale"`
	References     []EvidenceReference `json:"references"`
	Resolved       bool                `json:"resolved"`
	ResolutionNote string              `json:"resolution_note,omitempty"`
}

// Counterexample captures a concrete failing edge case, boundary condition, or regression scenario.
type Counterexample struct {
	CounterexampleID string              `json:"counterexample_id"`
	AuthorRole       domain.AgentRole    `json:"author_role"`
	TargetClaimID    string              `json:"target_claim_id"`
	Scenario         string              `json:"scenario"`
	ExpectedFailure  string              `json:"expected_failure"`
	References       []EvidenceReference `json:"references"`
	Reproduced       bool                `json:"reproduced"`
}

// ProposedPlanTask describes a single dependency-linked work item inside a ProposedEditPlan.
type ProposedPlanTask struct {
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Module          string   `json:"module,omitempty"`
	OwnedFiles      []string `json:"owned_files"`
	DependsOn       []string `json:"depends_on,omitempty"`
	AcceptanceTests []string `json:"acceptance_tests"`
	VerificationCmd string   `json:"verification_cmd,omitempty"`
}

// ProposedEditPlan captures a Sublead's structured implementation proposal.
type ProposedEditPlan struct {
	PlanID                 string             `json:"plan_id"`
	Objectives             []string           `json:"objectives"`
	ExplicitRequirements   []string           `json:"explicit_requirements"`
	NonGoals               []string           `json:"non_goals"`
	Tasks                  []ProposedPlanTask `json:"tasks"`
	RegressionRequirements []string           `json:"regression_requirements"`
	RiskClassification     string             `json:"risk_classification"` // low | medium | high | critical
	UnresolvedAssumptions  []string           `json:"unresolved_assumptions"`
}

// VerificationRequest requests a deterministic read-only command execution at BaselineCommit
// to settle contested claims or validate counterexamples.
type VerificationRequest struct {
	RequestID       string           `json:"request_id"`
	RequestedBy     domain.AgentRole `json:"requested_by"`
	TargetClaimID   string           `json:"target_claim_id"`
	OperationID     string           `json:"operation_id,omitempty"`
	Args            []string         `json:"args,omitempty"`
	Command         string           `json:"command,omitempty"`
	ExpectedOutcome string           `json:"expected_outcome"` // exit_zero | exit_nonzero
	Rationale       string           `json:"rationale"`
}

// EngineeringHypothesis is the canonical versioned payload submitted by a Sublead in a round.
type EngineeringHypothesis struct {
	Version              string                 `json:"version"`
	TaskID               string                 `json:"task_id"`
	Attempt              int                    `json:"attempt"`
	Round                int                    `json:"round"`
	AgentRole            domain.AgentRole       `json:"agent_role"`
	ProviderID           string                 `json:"provider_id"`
	BaselineCommit       string                 `json:"baseline_commit"`
	Summary              string                 `json:"summary"`
	Claims               []TechnicalClaim       `json:"claims"`
	Challenges           []EngineeringChallenge `json:"challenges,omitempty"`
	Counterexamples      []Counterexample       `json:"counterexamples,omitempty"`
	VerificationRequests []VerificationRequest  `json:"verification_requests,omitempty"`
	ProposedPlan         *ProposedEditPlan      `json:"proposed_plan,omitempty"`
	AgreeWithPeer        bool                   `json:"agree_with_peer,omitempty"`
	UnresolvedQuestions  []string               `json:"unresolved_questions,omitempty"`
}

// DebateRound captures the validated outcome of one bounded round.
type DebateRound struct {
	Version               string                 `json:"version"`
	TaskID                string                 `json:"task_id"`
	Attempt               int                    `json:"attempt"`
	Round                 int                    `json:"round"`
	BaselineCommit        string                 `json:"baseline_commit"`
	Submissions           []EngineeringHypothesis `json:"submissions"`
	ExecutedVerifications []domain.EvidenceRecord `json:"executed_verifications,omitempty"`
	SupportedClaims       int                    `json:"supported_claims"`
	RefutedClaims         int                    `json:"refuted_claims"`
	InconclusiveClaims    int                    `json:"inconclusive_claims"`
	UnverifiedClaims      int                    `json:"unverified_claims"`
	ActiveBlockingIssues  int                    `json:"active_blocking_issues"`
	RepeatedArguments     int                    `json:"repeated_arguments"`
	HaltReason            string                 `json:"halt_reason,omitempty"`
	CompletedAt           time.Time              `json:"completed_at"`
}

// SynthesizedEngineeringPlan is the deterministically validated output passed to execution.
type SynthesizedEngineeringPlan struct {
	Version                 string             `json:"version"`
	PlanID                  string             `json:"plan_id"`
	TaskID                  string             `json:"task_id"`
	Attempt                 int                `json:"attempt"`
	BaselineCommit          string             `json:"baseline_commit"`
	Objectives              []string           `json:"objectives"`
	ExplicitRequirements    []string           `json:"explicit_requirements"`
	NonGoals                []string           `json:"non_goals"`
	DependencyDAG           map[string][]string `json:"dependency_dag"`
	FileOwnership           map[string]string  `json:"file_ownership"`
	ModuleOwnership         map[string]string  `json:"module_ownership"`
	ImplementationTasks     []ProposedPlanTask `json:"implementation_tasks"`
	AcceptanceTests         []string           `json:"acceptance_tests"`
	RegressionRequirements  []string           `json:"regression_requirements"`
	RiskClassification      string             `json:"risk_classification"`
	UnresolvedAssumptions   []string           `json:"unresolved_assumptions"`
	VerificationRequirements []string          `json:"verification_requirements"`
	SupportedClaimIDs       []string           `json:"supported_claim_ids"`
	PlanSHA256              string             `json:"plan_sha256"`
}

// ResolutionDecision records why a plan was accepted or escalated.
type ResolutionDecision struct {
	Version             string                      `json:"version"`
	TaskID              string                      `json:"task_id"`
	Attempt             int                         `json:"attempt"`
	Outcome             string                      `json:"outcome"` // ACCEPTED | SKIPPED_TRIVIAL | ESCALATED_UNRESOLVED_DISAGREEMENT | ESCALATED_INSUFFICIENT_EVIDENCE | ESCALATED_NO_PROGRESS | ESCALATED_INVALID_PLAN | ESCALATED_BUDGET_EXCEEDED
	Accepted            bool                        `json:"accepted"`
	Escalate            bool                        `json:"escalate"`
	Reason              string                      `json:"reason"`
	ConsensusReached    bool                        `json:"consensus_reached"`
	EvidenceGrounded    bool                        `json:"evidence_grounded"`
	SupportedClaimCount int                         `json:"supported_claim_count"`
	RefutedClaimCount   int                         `json:"refuted_claim_count"`
	UnresolvedCount     int                         `json:"unresolved_count"`
	SynthesizedPlan     *SynthesizedEngineeringPlan `json:"synthesized_plan,omitempty"`
	DecidedAt           time.Time                   `json:"decided_at"`
}

// DebateTelemetry captures P2 research and operational metrics prepared for P9 ablations.
// Unavailable token counts are explicitly recorded as "UNKNOWN" without fabrication.
type DebateTelemetry struct {
	Version                   string    `json:"version"`
	TaskID                    string    `json:"task_id"`
	Attempt                   int       `json:"attempt"`
	Complexity                string    `json:"complexity"`
	SubleadAProviderID        string    `json:"sublead_a_provider_id"`
	SubleadBProviderID        string    `json:"sublead_b_provider_id"`
	IndependentAnalysisMs     int64     `json:"independent_analysis_ms"`
	DebateDurationMs          int64     `json:"debate_duration_ms"`
	TotalDurationMs           int64     `json:"total_duration_ms"`
	ProviderCalls             int       `json:"provider_calls"`
	ClaimsTotal               int       `json:"claims_total"`
	ClaimsSupported           int       `json:"claims_supported"`
	ClaimsRefuted             int       `json:"claims_refuted"`
	ClaimsUnresolved          int       `json:"claims_unresolved"`
	RepeatedArguments         int       `json:"repeated_arguments"`
	VerificationActions       int       `json:"verification_actions"`
	DebateRounds              int       `json:"debate_rounds"`
	PlanAcceptanceOutcome     string    `json:"plan_acceptance_outcome"`
	HumanInterventionRequired bool      `json:"human_intervention_required"`
	ObservableTokenUsage      string    `json:"observable_token_usage"`
	InputTokens               *int64    `json:"input_tokens,omitempty"`
	OutputTokens              *int64    `json:"output_tokens,omitempty"`
	PeakRSSBytes              uint64    `json:"peak_rss_bytes"`
	RecordedAt                time.Time `json:"recorded_at"`
}

// CanonicalMarshal produces deterministic Go encoding/json bytes (sorted struct fields & map keys)
// and returns the hex SHA-256 commitment digest.
func CanonicalMarshal(v any) ([]byte, string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}
