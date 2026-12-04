package debate

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/google/uuid"
)

// SynthesizeAndValidatePlan constructs a deterministic engineering plan from validated debate outputs,
// rejecting agreement without supported evidence, unresolved blocking disagreements, DAG cycles, and missing criteria.
func SynthesizeAndValidatePlan(
	task domain.Task,
	attempt int,
	submissions []*EngineeringHypothesis,
	summary ValidationSummary,
	now time.Time,
) (ResolutionDecision, error) {
	baseDecision := ResolutionDecision{
		Version:             ContractVersion,
		TaskID:              task.ID,
		Attempt:             attempt,
		SupportedClaimCount: summary.SupportedCount,
		RefutedClaimCount:   summary.RefutedCount,
		UnresolvedCount:     summary.InconclusiveCount + summary.UnverifiedCount,
		DecidedAt:           now.UTC(),
	}

	// Check whether both peers declared agreement.
	agreeCount := 0
	for _, s := range submissions {
		if s != nil && s.AgreeWithPeer {
			agreeCount++
		}
	}
	baseDecision.ConsensusReached = len(submissions) >= 2 && agreeCount == len(submissions)

	// Gate 1: Never approve a plan solely because both Subleads agree when supported evidence is zero.
	if summary.SupportedCount == 0 {
		baseDecision.Outcome = "ESCALATED_INSUFFICIENT_EVIDENCE"
		baseDecision.Accepted = false
		baseDecision.Escalate = true
		baseDecision.EvidenceGrounded = false
		if baseDecision.ConsensusReached {
			baseDecision.Reason = "anti-false-consensus gate: Subleads agreed but zero supported evidence-backed claims exist"
		} else {
			baseDecision.Reason = "insufficient verified evidence: zero supported claims"
		}
		return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
	}

	// Gate 2: Escalate unresolved material claims or unaddressed blocking/major challenges.
	if summary.InconclusiveCount > 0 {
		baseDecision.Outcome = "ESCALATED_UNRESOLVED_DISAGREEMENT"
		baseDecision.Accepted = false
		baseDecision.Escalate = true
		baseDecision.EvidenceGrounded = false
		baseDecision.Reason = fmt.Sprintf("unresolved material disagreement: %d inconclusive claim(s) remain", summary.InconclusiveCount)
		return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
	}

	var unresolvedBlocking int
	var materialUnverified int
	for _, s := range submissions {
		if s == nil {
			continue
		}
		for _, c := range s.Claims {
			if c.Material && c.Status == ClaimUnverified {
				materialUnverified++
			}
		}
		for _, ch := range s.Challenges {
			if !ch.Resolved && (ch.Severity == "blocking" || ch.Severity == "major") {
				unresolvedBlocking++
			}
		}
	}
	if unresolvedBlocking > 0 || materialUnverified > 0 {
		baseDecision.Outcome = "ESCALATED_UNRESOLVED_DISAGREEMENT"
		baseDecision.Accepted = false
		baseDecision.Escalate = true
		baseDecision.EvidenceGrounded = false
		baseDecision.Reason = fmt.Sprintf("unresolved challenges=%d, material_unverified=%d", unresolvedBlocking, materialUnverified)
		return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
	}

	// Merge validated ProposedEditPlans (prefer Sublead A base if valid, enriched with non-conflicting Sublead B items).
	var primaryPlan *ProposedEditPlan
	var secondaryPlan *ProposedEditPlan
	for _, s := range submissions {
		if s == nil || s.ProposedPlan == nil {
			continue
		}
		if s.AgentRole == domain.RoleSubleadA && primaryPlan == nil {
			primaryPlan = s.ProposedPlan
		} else if secondaryPlan == nil {
			secondaryPlan = s.ProposedPlan
		}
	}
	if primaryPlan == nil {
		primaryPlan = secondaryPlan
		secondaryPlan = nil
	}
	if primaryPlan == nil {
		baseDecision.Outcome = "ESCALATED_INVALID_PLAN"
		baseDecision.Accepted = false
		baseDecision.Escalate = true
		baseDecision.Reason = "no structured ProposedEditPlan supplied by Subleads"
		return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
	}

	synth := &SynthesizedEngineeringPlan{
		Version:                ContractVersion,
		PlanID:                 "plan-" + uuid.NewString()[:8],
		TaskID:                 task.ID,
		Attempt:                attempt,
		BaselineCommit:         task.BaselineCommit,
		Objectives:             dedupStrings(primaryPlan.Objectives),
		ExplicitRequirements:   dedupStrings(primaryPlan.ExplicitRequirements),
		NonGoals:               dedupStrings(primaryPlan.NonGoals),
		DependencyDAG:          make(map[string][]string),
		FileOwnership:          make(map[string]string),
		ModuleOwnership:        make(map[string]string),
		ImplementationTasks:    append([]ProposedPlanTask{}, primaryPlan.Tasks...),
		RegressionRequirements: dedupStrings(primaryPlan.RegressionRequirements),
		RiskClassification:     primaryPlan.RiskClassification,
		UnresolvedAssumptions:  dedupStrings(primaryPlan.UnresolvedAssumptions),
	}
	if synth.RiskClassification == "" {
		synth.RiskClassification = "medium"
	}
	if secondaryPlan != nil {
		synth.RegressionRequirements = dedupStrings(append(synth.RegressionRequirements, secondaryPlan.RegressionRequirements...))
		synth.UnresolvedAssumptions = dedupStrings(append(synth.UnresolvedAssumptions, secondaryPlan.UnresolvedAssumptions...))
	}

	// Collect supported claim IDs, acceptance tests, and verification requirements.
	for _, s := range submissions {
		if s == nil {
			continue
		}
		for _, c := range s.Claims {
			if c.Status == ClaimSupported {
				synth.SupportedClaimIDs = append(synth.SupportedClaimIDs, c.ClaimID)
			}
		}
	}
	for _, t := range synth.ImplementationTasks {
		synth.AcceptanceTests = append(synth.AcceptanceTests, t.AcceptanceTests...)
		if strings.TrimSpace(t.VerificationCmd) != "" {
			synth.VerificationRequirements = append(synth.VerificationRequirements, t.VerificationCmd)
		}
		if t.Module != "" {
			synth.ModuleOwnership[t.Module] = t.ID
		}
		for _, f := range t.OwnedFiles {
			clean := path.Clean(strings.TrimSpace(f))
			if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
				baseDecision.Outcome = "ESCALATED_INVALID_PLAN"
				baseDecision.Accepted = false
				baseDecision.Escalate = true
				baseDecision.Reason = fmt.Sprintf("invalid plan file path %q", f)
				return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
			}
			if prevOwner, exists := synth.FileOwnership[clean]; exists && prevOwner != t.ID {
				// Two tasks claim write ownership of the same file; ensure there is a dependency edge between them.
				if !hasDirectDep(t.DependsOn, prevOwner) && !hasDirectDepByID(synth.ImplementationTasks, prevOwner, t.ID) {
					baseDecision.Outcome = "ESCALATED_INVALID_PLAN"
					baseDecision.Accepted = false
					baseDecision.Escalate = true
					baseDecision.Reason = fmt.Sprintf("concurrent file ownership conflict on %q between %s and %s without DAG dependency", clean, prevOwner, t.ID)
					return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
				}
			}
			synth.FileOwnership[clean] = t.ID
		}
		synth.DependencyDAG[t.ID] = append([]string{}, t.DependsOn...)
	}
	if strings.TrimSpace(task.VerifyCommand) != "" {
		synth.VerificationRequirements = append(synth.VerificationRequirements, task.VerifyCommand)
	}
	synth.AcceptanceTests = dedupStrings(synth.AcceptanceTests)
	synth.VerificationRequirements = dedupStrings(synth.VerificationRequirements)

	// Deterministic structural plan validation.
	if len(synth.Objectives) == 0 || len(synth.ExplicitRequirements) == 0 || len(synth.ImplementationTasks) == 0 || len(synth.AcceptanceTests) == 0 {
		baseDecision.Outcome = "ESCALATED_INVALID_PLAN"
		baseDecision.Accepted = false
		baseDecision.Escalate = true
		baseDecision.Reason = "plan missing mandatory objectives, explicit_requirements, implementation_tasks, or acceptance_tests"
		return baseDecision, fmt.Errorf("%s", baseDecision.Reason)
	}

	if err := validatePlanDAG(synth.DependencyDAG); err != nil {
		baseDecision.Outcome = "ESCALATED_INVALID_PLAN"
		baseDecision.Accepted = false
		baseDecision.Escalate = true
		baseDecision.Reason = err.Error()
		return baseDecision, err
	}

	_, planHash, err := CanonicalMarshal(synth)
	if err != nil {
		return baseDecision, err
	}
	synth.PlanSHA256 = planHash

	baseDecision.Outcome = "ACCEPTED"
	baseDecision.Accepted = true
	baseDecision.Escalate = false
	baseDecision.EvidenceGrounded = true
	baseDecision.SynthesizedPlan = synth
	baseDecision.Reason = fmt.Sprintf("validated plan %s grounded in %d supported claim(s)", synth.PlanID, summary.SupportedCount)
	return baseDecision, nil
}

func validatePlanDAG(dag map[string][]string) error {
	// Verify all dependency targets exist in DAG.
	for taskID, deps := range dag {
		for _, dep := range deps {
			if dep == taskID {
				return fmt.Errorf("plan DAG cycle: self-dependency on %s", taskID)
			}
			if _, exists := dag[dep]; !exists {
				return fmt.Errorf("plan references unknown dependency task %q from %q", dep, taskID)
			}
		}
	}

	// Standard 3-color DFS cycle check (0=unvisited, 1=visiting, 2=done).
	state := make(map[string]int, len(dag))
	var visit func(node string) error
	visit = func(node string) error {
		switch state[node] {
		case 1:
			return fmt.Errorf("plan DAG cycle detected involving %q", node)
		case 2:
			return nil
		}
		state[node] = 1
		for _, dep := range dag[node] {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[node] = 2
		return nil
	}
	for id := range dag {
		if err := visit(id); err != nil {
			return err
		}
	}
	return nil
}

func hasDirectDep(deps []string, target string) bool {
	for _, d := range deps {
		if d == target {
			return true
		}
	}
	return false
}

func hasDirectDepByID(tasks []ProposedPlanTask, id, target string) bool {
	for _, t := range tasks {
		if t.ID == id {
			return hasDirectDep(t.DependsOn, target)
		}
	}
	return false
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}
