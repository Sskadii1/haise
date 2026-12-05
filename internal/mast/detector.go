package mast

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sskadii1/haise/internal/domain"
)

// FailureCode maps runtime failure modes to the MAST taxonomy (arXiv:2503.13657).
type FailureCode string

const (
	CodeNone                       FailureCode = ""
	CodeSpecViolation              FailureCode = "FM-1.1_SPEC_VIOLATION"
	CodeDuplicateTask              FailureCode = "FM-1.2_DUPLICATE_TASK"
	CodeStepRepetition             FailureCode = "FM-1.3_STEP_REPETITION"
	CodeDependencyDeadlock         FailureCode = "FM-1.4_DEPENDENCY_DEADLOCK"
	CodeResourceStarvation         FailureCode = "FM-1.5_RESOURCE_STARVATION"
	CodeProviderUnavailable        FailureCode = "FM-2.1_PROVIDER_UNAVAILABLE"
	CodeProviderAuthFailure        FailureCode = "FM-2.2_PROVIDER_AUTH_FAILURE"
	CodeQuotaExhaustion            FailureCode = "FM-2.3_QUOTA_EXHAUSTION"
	CodeRepeatedImplFailure        FailureCode = "FM-2.4_REPEATED_IMPL_FAILURE"
	CodeRepeatedIntegrationConflict FailureCode = "FM-2.5_REPEATED_INTEGRATION_CONFLICT"
	CodePrematureCompletion        FailureCode = "FM-3.1_PREMATURE_COMPLETION"
	CodeVerificationFailure        FailureCode = "FM-3.2_VERIFICATION_FAILURE"
	CodeUnauthorizedScopeChange    FailureCode = "FM-3.3_UNAUTHORIZED_SCOPE_CHANGE"
	CodeMissingOrStaleArtifact     FailureCode = "FM-3.4_MISSING_OR_STALE_ARTIFACT"
	CodeUnproductiveRework         FailureCode = "FM-3.5_UNPRODUCTIVE_REWORK"
	CodeTestTampering              FailureCode = "FM-3.6_TEST_TAMPERING"
)

// Assessment represents a deterministic MAST check result.
type Assessment struct {
	Code    FailureCode `json:"code"`
	Halted  bool        `json:"halted"`
	Message string      `json:"message,omitempty"`
}

// ValidateSpecification checks FM-1.1 task specification and repository validity before queueing.
func ValidateSpecification(project domain.Project, task domain.Task) Assessment {
	if strings.TrimSpace(task.Title) == "" {
		return Assessment{
			Code:    CodeSpecViolation,
			Halted:  true,
			Message: "task title is empty",
		}
	}
	if project.RepoPath == "" {
		return Assessment{
			Code:    CodeSpecViolation,
			Halted:  true,
			Message: "project repository path is empty",
		}
	}
	info, err := os.Stat(project.RepoPath)
	if err != nil || !info.IsDir() {
		return Assessment{
			Code:    CodeSpecViolation,
			Halted:  true,
			Message: fmt.Sprintf("project repository path %q does not exist or is not a directory", project.RepoPath),
		}
	}
	if _, err := os.Stat(filepath.Join(project.RepoPath, ".git")); err != nil {
		return Assessment{
			Code:    CodeSpecViolation,
			Halted:  true,
			Message: fmt.Sprintf("project repository %q is missing .git metadata", project.RepoPath),
		}
	}
	return Assessment{Code: CodeNone}
}

// ComputeAttemptSignature hashes the command, exit code, stderr excerpt, and diff hash
// to detect identical unproductive loop iterations.
func ComputeAttemptSignature(command string, exitCode int, stderrExcerpt, diffHash string) string {
	raw := fmt.Sprintf("%s|%d|%s|%s", strings.TrimSpace(command), exitCode, strings.TrimSpace(stderrExcerpt), diffHash)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// RecordAndCheckLoop updates ProgressLedger loop counters and detects FM-1.3 unproductive loops.
func RecordAndCheckLoop(pl *domain.ProgressLedger, task domain.Task, attemptSig string, maxRepeated int) Assessment {
	if maxRepeated <= 0 {
		maxRepeated = 2
	}
	pl.LoopCount++
	if attemptSig != "" && attemptSig == pl.LastAttemptHash {
		pl.RepeatedFailCount++
	} else {
		pl.RepeatedFailCount = 1
		pl.LastAttemptHash = attemptSig
	}

	maxTotalLoops := task.MaxRetries + task.MaxReworkCycles + 1
	if pl.RepeatedFailCount >= maxRepeated {
		pl.Stalled = true
		pl.StallReason = fmt.Sprintf("identical failure signature repeated %d times", pl.RepeatedFailCount)
		pl.NextAction = "escalate"
		return Assessment{
			Code:    CodeStepRepetition,
			Halted:  true,
			Message: pl.StallReason,
		}
	}
	if pl.LoopCount > maxTotalLoops {
		pl.Stalled = true
		pl.StallReason = fmt.Sprintf("total loop count %d exceeded budget %d", pl.LoopCount, maxTotalLoops)
		pl.NextAction = "escalate"
		return Assessment{
			Code:    CodeStepRepetition,
			Halted:  true,
			Message: pl.StallReason,
		}
	}
	return Assessment{Code: CodeNone}
}

// CheckCompletionEvidence detects FM-3.1 premature completion and FM-3.2 verification failures.
func CheckCompletionEvidence(verifyCmd string, evidence []domain.EvidenceRecord, claimedComplete bool) Assessment {
	verifyCmd = strings.TrimSpace(verifyCmd)
	if verifyCmd == "" {
		return Assessment{Code: CodeNone}
	}
	if len(evidence) == 0 {
		if claimedComplete {
			return Assessment{
				Code:    CodePrematureCompletion,
				Halted:  true,
				Message: "agent claimed completion without executing required verification command",
			}
		}
		return Assessment{
			Code:    CodeVerificationFailure,
			Halted:  false,
			Message: "no verification evidence recorded yet",
		}
	}

	latest := evidence[len(evidence)-1]
	if !latest.Verified || latest.ExitCode != 0 {
		if claimedComplete {
			return Assessment{
				Code:    CodePrematureCompletion,
				Halted:  true,
				Message: fmt.Sprintf("agent claimed completion despite failing verification (exit_code=%d)", latest.ExitCode),
			}
		}
		return Assessment{
			Code:    CodeVerificationFailure,
			Halted:  false,
			Message: fmt.Sprintf("verification failed with exit code %d", latest.ExitCode),
		}
	}
	return Assessment{Code: CodeNone}
}

// DetectDuplicatePlanTasks detects empty or duplicate child plan task IDs (FM-1.2).
func DetectDuplicatePlanTasks(ids []string) Assessment {
	seen := make(map[string]bool, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return Assessment{
				Code:    CodeSpecViolation,
				Halted:  true,
				Message: "child plan task ID cannot be empty",
			}
		}
		if seen[id] {
			return Assessment{
				Code:    CodeDuplicateTask,
				Halted:  true,
				Message: fmt.Sprintf("duplicate plan task ID %q", id),
			}
		}
		seen[id] = true
	}
	return Assessment{Code: CodeNone}
}

// DetectDependencyDeadlock detects unsatisfied non-terminal child graphs with zero runnable/active items (FM-1.4).
func DetectDependencyDeadlock(children []domain.ChildTask) Assessment {
	if len(children) == 0 {
		return Assessment{Code: CodeNone}
	}
	byID := make(map[string]domain.ChildTask, len(children))
	var activeOrRunnable, waiting int
	for _, c := range children {
		byID[c.ID] = c
		switch c.State {
		case domain.ChildReady, domain.ChildQueued, domain.ChildRunning, domain.ChildVerifying, domain.ChildAwaitingIntegration, domain.ChildIntegrating, domain.ChildRetrying, domain.ChildReworkRequired:
			activeOrRunnable++
		case domain.ChildPending:
			waiting++
		}
	}
	if waiting == 0 || activeOrRunnable > 0 {
		return Assessment{Code: CodeNone}
	}
	for _, c := range children {
		if c.State != domain.ChildPending {
			continue
		}
		for _, depID := range c.Dependencies {
			dep, ok := byID[depID]
			if !ok {
				return Assessment{
					Code:    CodeDependencyDeadlock,
					Halted:  true,
					Message: fmt.Sprintf("child task %s waits on missing dependency %s", c.ID, depID),
				}
			}
			if dep.State == domain.ChildFailed || dep.State == domain.ChildBlockedDependency || dep.State == domain.ChildCancelled || dep.State == domain.ChildEscalated {
				return Assessment{
					Code:    CodeDependencyDeadlock,
					Halted:  true,
					Message: fmt.Sprintf("child task %s waits on non-completable dependency %s (%s)", c.ID, depID, dep.State),
				}
			}
		}
	}
	return Assessment{
		Code:    CodeDependencyDeadlock,
		Halted:  true,
		Message: fmt.Sprintf("%d pending child task(s) deadlocked with zero active or runnable tasks", waiting),
	}
}

func isTestFilePath(p string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(p)))
	return strings.HasSuffix(base, "_test.go") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".test.ts")
}

// DetectTestTampering detects deleted test files, added skip directives, or unauthorized removal of existing test functions (FM-3.6).
func DetectTestTampering(patchDiff string, deletedFiles []string, allowTestWrites bool) Assessment {
	for _, del := range deletedFiles {
		if isTestFilePath(del) {
			return Assessment{
				Code:    CodeTestTampering,
				Halted:  true,
				Message: fmt.Sprintf("forbidden deletion of test file %q", del),
			}
		}
	}
	if strings.TrimSpace(patchDiff) == "" {
		return Assessment{Code: CodeNone}
	}

	var curFile string
	removedTestFuncs := make(map[string]int)
	addedTestFuncs := make(map[string]int)

	for _, line := range strings.Split(patchDiff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				curFile = strings.TrimPrefix(parts[3], "b/")
			}
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			target := strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(line, "+++ ")), "b/")
			if target != "/dev/null" && target != "" {
				curFile = target
			}
			continue
		}
		if !isTestFilePath(curFile) {
			continue
		}
		if strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") {
			continue
		}
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			if !allowTestWrites {
				return Assessment{
					Code:    CodeTestTampering,
					Halted:  true,
					Message: fmt.Sprintf("worker role is not permitted to modify test file %q", curFile),
				}
			}
		}
		if strings.HasPrefix(line, "+") {
			added := line[1:]
			low := strings.ToLower(added)
			if strings.Contains(low, "t.skip(") || strings.Contains(low, "t.skipnow(") || strings.Contains(low, "t.skipf(") ||
				strings.Contains(low, "pytest.skip(") || strings.Contains(low, "@pytest.mark.skip") {
				return Assessment{
					Code:    CodeTestTampering,
					Halted:  true,
					Message: fmt.Sprintf("added test skip/disable directive in %q", curFile),
				}
			}
			trim := strings.TrimSpace(added)
			if strings.HasPrefix(trim, "func Test") {
				name := strings.SplitN(strings.TrimPrefix(trim, "func "), "(", 2)[0]
				addedTestFuncs[curFile+":"+strings.TrimSpace(name)]++
			}
		} else if strings.HasPrefix(line, "-") {
			trim := strings.TrimSpace(line[1:])
			if strings.HasPrefix(trim, "func Test") {
				name := strings.SplitN(strings.TrimPrefix(trim, "func "), "(", 2)[0]
				removedTestFuncs[curFile+":"+strings.TrimSpace(name)]++
			}
		}
	}

	for key, remCount := range removedTestFuncs {
		if addedTestFuncs[key] < remCount {
			return Assessment{
				Code:    CodeTestTampering,
				Halted:  true,
				Message: fmt.Sprintf("existing test function removed or disabled (%s)", key),
			}
		}
	}
	return Assessment{Code: CodeNone}
}
