package debate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strings"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/provider"
)

// ValidationSummary aggregates deterministic provenance and semantic conflict results across claims.
type ValidationSummary struct {
	SupportedCount    int
	RefutedCount      int
	InconclusiveCount int
	UnverifiedCount   int
}

// ValidateHypothesisEvidence enforces deterministic verification of every reference in hyp against
// the immutable repository BaselineCommit and recorded task EvidenceRecords.
// Agent self-assertions (Status=SUPPORTED, VerifiedStatus=PROVENANCE_VALID) are stripped and recomputed.
func ValidateHypothesisEvidence(
	ctx context.Context,
	repoPath string,
	baselineCommit string,
	taskID string,
	hyp *EngineeringHypothesis,
	priorTaskEvidence []domain.EvidenceRecord,
) {
	if hyp == nil {
		return
	}
	evidenceByID := make(map[string]domain.EvidenceRecord, len(priorTaskEvidence))
	for _, ev := range priorTaskEvidence {
		evidenceByID[ev.ID] = ev
	}

	// Build a set of valid deterministic execution evidence IDs that corroborate targets.
	for i := range hyp.Claims {
		c := &hyp.Claims[i]
		// Prevent agents from self-certifying assertions.
		c.Status = ClaimUnverified
		c.ValidatedBy = "go_control_plane_validator"

		if len(c.References) == 0 {
			c.References = []EvidenceReference{{
				VerifiedStatus: ProvenanceMissing,
				ValidatorNote:  "claim lacks any evidence reference",
			}}
			c.Status = ClaimUnverified
			continue
		}

		allValid := true
		anyFabricated := false
		anyStale := false
		anyMissing := false
		corroboratedByTest := false

		for j := range c.References {
			ref := &c.References[j]
			// Strip agent-supplied verification status before checking.
			ref.VerifiedStatus = ProvenanceUnchecked
			ref.ValidatorNote = ""

			validateSingleRef(ctx, repoPath, baselineCommit, taskID, ref, evidenceByID, &corroboratedByTest)
			switch ref.VerifiedStatus {
			case ProvenanceFabricated:
				anyFabricated = true
				allValid = false
			case ProvenanceStale:
				anyStale = true
				allValid = false
			case ProvenanceMissing:
				anyMissing = true
				allValid = false
			case ProvenanceValid:
			default:
				allValid = false
			}
		}

		if anyFabricated || anyStale {
			c.Status = ClaimRefuted
		} else if anyMissing || !allValid {
			c.Status = ClaimUnverified
		} else if corroboratedByTest || hasConcreteFileEvidence(c.References) {
			c.Status = ClaimSupported
		} else {
			c.Status = ClaimUnverified
		}
	}

	// Validate references attached to challenges and counterexamples too.
	for i := range hyp.Challenges {
		ch := &hyp.Challenges[i]
		for j := range ch.References {
			var dummy bool
			ch.References[j].VerifiedStatus = ProvenanceUnchecked
			validateSingleRef(ctx, repoPath, baselineCommit, taskID, &ch.References[j], evidenceByID, &dummy)
		}
	}
	for i := range hyp.Counterexamples {
		cx := &hyp.Counterexamples[i]
		for j := range cx.References {
			var dummy bool
			cx.References[j].VerifiedStatus = ProvenanceUnchecked
			validateSingleRef(ctx, repoPath, baselineCommit, taskID, &cx.References[j], evidenceByID, &dummy)
		}
	}
}

func hasConcreteFileEvidence(refs []EvidenceReference) bool {
	for _, r := range refs {
		if r.VerifiedStatus == ProvenanceValid && r.FilePath != "" {
			return true
		}
	}
	return false
}

func validateSingleRef(
	ctx context.Context,
	repoPath string,
	baselineCommit string,
	taskID string,
	ref *EvidenceReference,
	evidenceByID map[string]domain.EvidenceRecord,
	corroboratedByTest *bool,
) {
	if strings.TrimSpace(ref.CommitSHA) == "" {
		if ref.FilePath == "" && ref.ArtifactID == "" && ref.TestResultID == "" {
			ref.VerifiedStatus = ProvenanceMissing
			ref.ValidatorNote = "missing commit_sha and artifact/file target"
			return
		}
		ref.VerifiedStatus = ProvenanceStale
		ref.ValidatorNote = "missing commit_sha binding"
		return
	}
	if baselineCommit != "" && ref.CommitSHA != baselineCommit {
		ref.VerifiedStatus = ProvenanceStale
		ref.ValidatorNote = fmt.Sprintf("stale commit %s != baseline %s", ref.CommitSHA, baselineCommit)
		return
	}

	// 1. Validate execution / test artifact reference if present.
	evID := ref.TestResultID
	if evID == "" {
		evID = ref.ArtifactID
	}
	if evID != "" {
		ev, ok := evidenceByID[evID]
		if !ok {
			ref.VerifiedStatus = ProvenanceFabricated
			ref.ValidatorNote = fmt.Sprintf("evidence artifact %q does not exist for task %s", evID, taskID)
			return
		}
		if ev.TaskID != taskID {
			ref.VerifiedStatus = ProvenanceFabricated
			ref.ValidatorNote = fmt.Sprintf("evidence %q belongs to another task", evID)
			return
		}
		if ev.CommitSHA != "" && baselineCommit != "" && ev.CommitSHA != baselineCommit {
			ref.VerifiedStatus = ProvenanceStale
			ref.ValidatorNote = fmt.Sprintf("evidence %q commit %s != baseline %s", evID, ev.CommitSHA, baselineCommit)
			return
		}
		if ref.ArtifactSHA256 != "" && ref.ArtifactSHA256 != ev.ArtifactHash {
			ref.VerifiedStatus = ProvenanceFabricated
			ref.ValidatorNote = fmt.Sprintf("artifact sha256 mismatch: cited %s != recorded %s", ref.ArtifactSHA256, ev.ArtifactHash)
			return
		}
		if ev.Verified && ev.ExitCode == 0 {
			*corroboratedByTest = true
		}
		if ref.FilePath == "" {
			ref.VerifiedStatus = ProvenanceValid
			ref.ValidatorNote = "corroborated by task execution evidence"
			return
		}
	}

	// 2. Validate source file at exact baseline commit via git show.
	if ref.FilePath == "" {
		ref.VerifiedStatus = ProvenanceMissing
		ref.ValidatorNote = "no file_path or test_result_id provided"
		return
	}
	cleanRel := path.Clean(strings.TrimSpace(ref.FilePath))
	if strings.HasPrefix(cleanRel, "/") || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || cleanRel == "." {
		ref.VerifiedStatus = ProvenanceFabricated
		ref.ValidatorNote = fmt.Sprintf("invalid repository relative path %q", ref.FilePath)
		return
	}

	cmd := provider.NewHardenedGitCmd(ctx, repoPath, "show", baselineCommit+":"+cleanRel)
	contentBytes, err := cmd.Output()
	if err != nil {
		ref.VerifiedStatus = ProvenanceFabricated
		ref.ValidatorNote = fmt.Sprintf("file %q does not exist at commit %s", cleanRel, baselineCommit)
		return
	}

	sum := sha256.Sum256(contentBytes)
	actualSHA := hex.EncodeToString(sum[:])
	if ref.FileSHA256 != "" && ref.FileSHA256 != actualSHA {
		ref.VerifiedStatus = ProvenanceFabricated
		ref.ValidatorNote = fmt.Sprintf("file %q sha256 %s != cited %s", cleanRel, actualSHA, ref.FileSHA256)
		return
	}

	content := string(contentBytes)
	lines := strings.Split(content, "\n")
	if ref.StartLine < 0 || ref.EndLine < 0 || (ref.EndLine > 0 && ref.StartLine > ref.EndLine) {
		ref.VerifiedStatus = ProvenanceFabricated
		ref.ValidatorNote = fmt.Sprintf("invalid line range %d-%d", ref.StartLine, ref.EndLine)
		return
	}
	if ref.StartLine > len(lines) || ref.EndLine > len(lines) {
		ref.VerifiedStatus = ProvenanceFabricated
		ref.ValidatorNote = fmt.Sprintf("line range %d-%d exceeds file length %d", ref.StartLine, ref.EndLine, len(lines))
		return
	}

	if ref.Symbol != "" {
		searchSlice := content
		if ref.StartLine > 0 && ref.EndLine >= ref.StartLine {
			searchSlice = strings.Join(lines[ref.StartLine-1:ref.EndLine], "\n")
		}
		if !strings.Contains(searchSlice, ref.Symbol) {
			ref.VerifiedStatus = ProvenanceFabricated
			ref.ValidatorNote = fmt.Sprintf("symbol %q not found in %s", ref.Symbol, cleanRel)
			return
		}
	}

	ref.FileSHA256 = actualSHA
	ref.VerifiedStatus = ProvenanceValid
	ref.ValidatorNote = "baseline commit file provenance verified"
}

// ReconcileCrossRoundClaims reconciles conflicting peer claims, active challenges, and deterministic
// VerificationRequest outcomes across both Subleads.
// Provenance alone never overrides an active blocking/major challenge or conflicting claim unless
// backed by verified deterministic test execution evidence.
func ReconcileCrossRoundClaims(
	submissions []*EngineeringHypothesis,
	executedVerifications []domain.EvidenceRecord,
	reqOutcomes map[string]VerificationOutcome,
) ValidationSummary {
	claimsByID := make(map[string]*TechnicalClaim)
	claimsByTarget := make(map[string][]*TechnicalClaim)
	for _, sub := range submissions {
		if sub == nil {
			continue
		}
		for i := range sub.Claims {
			c := &sub.Claims[i]
			claimsByID[c.ClaimID] = c
			if c.Target != "" {
				key := c.Category + "::" + c.Target
				claimsByTarget[key] = append(claimsByTarget[key], c)
			}
		}
	}

	// Apply explicit verification outcomes first: deterministic command execution supersedes static citation.
	for _, out := range reqOutcomes {
		if c, ok := claimsByID[out.TargetClaimID]; ok && c.Status != ClaimRefuted {
			if out.Blocked {
				if c.Status == ClaimSupported || c.Status == "" {
					c.Status = ClaimInconclusive
				}
				c.ValidatedBy = "verification_blocked:" + out.EvidenceID
			} else if out.MatchedExpected {
				c.Status = ClaimSupported
				c.ValidatedBy = "deterministic_verification:" + out.EvidenceID
			} else {
				c.Status = ClaimRefuted
				c.ValidatedBy = "deterministic_verification:" + out.EvidenceID
			}
		}
	}

	// Detect conflicting claims from opposite Sublead roles on the same target/category.
	for _, group := range claimsByTarget {
		if len(group) < 2 {
			continue
		}
		distinctAuthors := make(map[domain.AgentRole]bool)
		hasDifferentStatements := false
		firstStmt := ""
		for _, c := range group {
			if c.Status == ClaimRefuted || c.Status == ClaimSuperseded {
				continue
			}
			distinctAuthors[c.AuthorRole] = true
			if firstStmt == "" {
				firstStmt = strings.TrimSpace(c.Statement)
			} else if strings.TrimSpace(c.Statement) != firstStmt {
				hasDifferentStatements = true
			}
		}
		if len(distinctAuthors) >= 2 && hasDifferentStatements {
			for _, c := range group {
				// If a claim wasn't directly settled by deterministic_verification, downgrade to INCONCLUSIVE.
				if !strings.HasPrefix(c.ValidatedBy, "deterministic_verification:") && c.Status == ClaimSupported {
					c.Status = ClaimInconclusive
				}
			}
		}
	}

	// Downgrade any claim facing a valid-provenance unresolved blocking/major challenge or counterexample.
	for _, sub := range submissions {
		if sub == nil {
			continue
		}
		for i := range sub.Challenges {
			ch := &sub.Challenges[i]
			if ch.Resolved {
				continue
			}
			if ch.Severity == "blocking" || ch.Severity == "major" {
				if target, ok := claimsByID[ch.TargetClaimID]; ok {
					if !strings.HasPrefix(target.ValidatedBy, "deterministic_verification:") && target.Status == ClaimSupported {
						target.Status = ClaimInconclusive
					}
				}
			}
		}
		for i := range sub.Counterexamples {
			cx := &sub.Counterexamples[i]
			if target, ok := claimsByID[cx.TargetClaimID]; ok {
				if cx.Reproduced {
					target.Status = ClaimRefuted
				} else if !strings.HasPrefix(target.ValidatedBy, "deterministic_verification:") && target.Status == ClaimSupported {
					target.Status = ClaimInconclusive
				}
			}
		}
	}

	var sum ValidationSummary
	for _, sub := range submissions {
		if sub == nil {
			continue
		}
		for _, c := range sub.Claims {
			switch c.Status {
			case ClaimSupported:
				sum.SupportedCount++
			case ClaimRefuted:
				sum.RefutedCount++
			case ClaimInconclusive:
				sum.InconclusiveCount++
			case ClaimUnverified:
				sum.UnverifiedCount++
			}
		}
	}
	return sum
}

// VerificationOutcome records whether a VerificationRequest matched its expected command result or was blocked by policy.
type VerificationOutcome struct {
	RequestID       string
	TargetClaimID   string
	EvidenceID      string
	MatchedExpected bool
	Blocked         bool
}
