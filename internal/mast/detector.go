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
	CodeNone                FailureCode = ""
	CodeSpecViolation       FailureCode = "FM-1.1_SPEC_VIOLATION"
	CodeStepRepetition      FailureCode = "FM-1.3_STEP_REPETITION"
	CodePrematureCompletion FailureCode = "FM-3.1_PREMATURE_COMPLETION"
	CodeVerificationFailure FailureCode = "FM-3.2_VERIFICATION_FAILURE"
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
