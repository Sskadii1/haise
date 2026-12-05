package mast

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sskadii1/haise/internal/domain"
)

func TestValidateSpecification(t *testing.T) {
	nonGitDir := t.TempDir()
	res := ValidateSpecification(domain.Project{RepoPath: nonGitDir}, domain.Task{Title: "Fix bug"})
	if !res.Halted || res.Code != CodeSpecViolation {
		t.Fatalf("expected FM-1.1 spec violation on non-git dir, got %+v", res)
	}

	gitDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	res = ValidateSpecification(domain.Project{RepoPath: gitDir}, domain.Task{Title: "Fix bug"})
	if res.Halted || res.Code != CodeNone {
		t.Fatalf("expected valid spec on git repo, got %+v", res)
	}
}

func TestStepRepetitionLoopDetection(t *testing.T) {
	pl := &domain.ProgressLedger{TaskID: "t1"}
	task := domain.Task{ID: "t1", MaxRetries: 3, MaxReworkCycles: 2}
	sig := ComputeAttemptSignature("go test ./...", 1, "FAIL: panic", "hash1")

	res1 := RecordAndCheckLoop(pl, task, sig, 2)
	if res1.Halted {
		t.Fatalf("first occurrence should not halt loop: %+v", res1)
	}
	res2 := RecordAndCheckLoop(pl, task, sig, 2)
	if !res2.Halted || res2.Code != CodeStepRepetition {
		t.Fatalf("second identical failure signature must halt with FM-1.3, got %+v", res2)
	}
}

func TestPrematureCompletionDetection(t *testing.T) {
	res := CheckCompletionEvidence("go test ./...", nil, true)
	if !res.Halted || res.Code != CodePrematureCompletion {
		t.Fatalf("expected FM-3.1 premature completion when evidence missing, got %+v", res)
	}

	failing := []domain.EvidenceRecord{{Command: "go test ./...", ExitCode: 1, Verified: false}}
	resFail := CheckCompletionEvidence("go test ./...", failing, true)
	if !resFail.Halted || resFail.Code != CodePrematureCompletion {
		t.Fatalf("expected FM-3.1 premature completion when latest evidence failed, got %+v", resFail)
	}

	passing := []domain.EvidenceRecord{{Command: "go test ./...", ExitCode: 0, Verified: true}}
	resOK := CheckCompletionEvidence("go test ./...", passing, true)
	if resOK.Halted || resOK.Code != CodeNone {
		t.Fatalf("expected clean check with passing evidence, got %+v", resOK)
	}
}

func TestP3MASTDetectors(t *testing.T) {
	if res := DetectDuplicatePlanTasks([]string{"t1", "t1"}); !res.Halted || res.Code != CodeDuplicateTask {
		t.Fatalf("expected duplicate task detection, got %+v", res)
	}

	deadlocked := []domain.ChildTask{
		{ID: "c1", State: domain.ChildFailed},
		{ID: "c2", State: domain.ChildPending, Dependencies: []string{"c1"}},
	}
	if res := DetectDependencyDeadlock(deadlocked); !res.Halted || res.Code != CodeDependencyDeadlock {
		t.Fatalf("expected deadlock detection, got %+v", res)
	}

	tamperDiff := "diff --git a/app_test.go b/app_test.go\n--- a/app_test.go\n+++ b/app_test.go\n@@ -1,3 +1,4 @@\n func TestFoo(t *testing.T) {\n+\tt.Skip(\"hide\")\n }\n"
	if res := DetectTestTampering(tamperDiff, nil, true); !res.Halted || res.Code != CodeTestTampering {
		t.Fatalf("expected test tampering skip detection, got %+v", res)
	}
	if res := DetectTestTampering("", []string{"app_test.go"}, true); !res.Halted || res.Code != CodeTestTampering {
		t.Fatalf("expected test deletion detection, got %+v", res)
	}
}
