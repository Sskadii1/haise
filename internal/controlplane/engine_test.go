package controlplane

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

func setupSampleGoRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "calc.go"), []byte("package demo\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "calc_test.go"), []byte("package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmds := [][]string{
		{"git", "-C", dir, "init", "-b", "main"},
		{"git", "-C", dir, "config", "user.name", "HAISE Test"},
		{"git", "-C", dir, "config", "user.email", "haise@example.com"},
		{"git", "-C", dir, "add", "."},
		{"git", "-C", dir, "commit", "-m", "initial commit"},
	}
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", c, err, string(out))
		}
	}
	return dir
}

func waitForState(t *testing.T, st *store.SQLiteStore, taskID string, wanted domain.TaskState, timeout time.Duration) domain.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		task, err := st.GetTask(context.Background(), taskID)
		if err == nil && task.State == wanted {
			return task
		}
		time.Sleep(40 * time.Millisecond)
	}
	task, _ := st.GetTask(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s state %s (current=%s err=%s mast=%s)", taskID, wanted, task.State, task.ErrorMessage, task.MASTFailureCode)
	return domain.Task{}
}

func TestEndToEndApprovalAndReworkLifecycle(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	compute := provider.NewLocalComputeProvider("node-test", dataDir)
	mockProv := provider.NewMockIntelligenceProvider()
	eng, err := NewEngine(Config{
		DataDir:      dataDir,
		NodeID:       "node-test",
		NodeRole:     domain.NodeRoleControlPlane,
		MaxWorkers:   2,
		LeaseTTL:     10 * time.Second,
		PollInterval: 30 * time.Millisecond,
	}, st, compute, []provider.IntelligenceProvider{mockProv})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		eng.Stop()
	}()

	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{
		Name:            "calc-demo",
		RepoPath:        repoDir,
		DefaultBranch:   "main",
		VerifyCommand:   "go test -v ./...",
		RequireApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	spec := provider.MockSpec{
		Summary: "Add Multiply function and unit test",
		Files: []provider.MockFileEdit{
			{
				Path:    "calc.go",
				Content: "package demo\n\nfunc Add(a, b int) int { return a + b }\nfunc Multiply(a, b int) int { return a * b }\n",
			},
			{
				Path:    "calc_test.go",
				Content: "package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(2, 3) != 5 { t.Fatal(\"bad\") } }\nfunc TestMultiply(t *testing.T) { if Multiply(3, 4) != 12 { t.Fatal(\"bad\") } }\n",
			},
		},
	}
	specBytes, _ := json.Marshal(spec)

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Implement Multiply",
		Description:     "Add Multiply and TestMultiply",
		Complexity:      domain.ComplexityComplex,
		ProviderID:      "mock",
		VerifyCommand:   "go test -v ./...",
		RequireApproval: true,
		SpecPayload:     string(specBytes),
		MaxRetries:      2,
		MaxReworkCycles: 2,
		BudgetSeconds:   60,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForState(t, st, task.ID, domain.StateAwaitingApproval, 45*time.Second)

	// Verify blinded Sublead hypotheses were revealed.
	hyps, err := st.ListHypotheses(ctx, task.ID)
	if err != nil || len(hyps) != 2 || !hyps[0].Revealed || !hyps[1].Revealed {
		t.Fatalf("expected 2 revealed sublead hypotheses, got %+v err=%v", hyps, err)
	}

	// Verify immutable evidence and git diff exist.
	evList, err := st.ListEvidence(ctx, task.ID)
	if err != nil || len(evList) == 0 || !evList[0].Verified || evList[0].ExitCode != 0 {
		t.Fatalf("expected passing evidence record, got %+v err=%v", evList, err)
	}
	diffText, err := eng.GetTaskDiff(ctx, task.ID)
	if err != nil || !strings.Contains(diffText, "Multiply") {
		t.Fatalf("expected git diff mentioning Multiply, got %q err=%v", diffText, err)
	}

	// Request rework once, verify task re-runs and returns to AWAITING_APPROVAL.
	if _, err := eng.RequestRework(ctx, awaiting.ID, "reviewer", "please re-verify"); err != nil {
		t.Fatal(err)
	}
	awaiting2 := waitForState(t, st, task.ID, domain.StateAwaitingApproval, 15*time.Second)
	if awaiting2.ReworkCount != 1 {
		t.Fatalf("expected rework_count=1, got %d", awaiting2.ReworkCount)
	}

	// Approve task -> COMPLETED.
	completed, err := eng.ApproveTask(ctx, task.ID, "human", "looks great")
	if err != nil || completed.State != domain.StateCompleted {
		t.Fatalf("expected COMPLETED after approve, got %+v err=%v", completed, err)
	}
}

func TestEngineMASTHaltsRepeatedVerificationFailures(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	compute := provider.NewLocalComputeProvider("node-test", dataDir)
	mockProv := provider.NewMockIntelligenceProvider()
	eng, err := NewEngine(Config{
		DataDir:      dataDir,
		NodeID:       "node-test",
		MaxWorkers:   1,
		PollInterval: 30 * time.Millisecond,
	}, st, compute, []provider.IntelligenceProvider{mockProv})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		eng.Stop()
	}()

	repoDir := setupSampleGoRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "fail_test.go"), []byte("package demo\n\nimport \"testing\"\n\nfunc TestDeterministicFail(t *testing.T) {\n\tt.Fatal(\"deterministic failure\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][]string{
		{"git", "-C", repoDir, "add", "fail_test.go"},
		{"git", "-C", repoDir, "commit", "-m", "add deterministic fail test"},
	} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", c, err, string(out))
		}
	}

	proj, err := st.CreateProject(ctx, domain.Project{
		Name:     "fail-demo",
		RepoPath: repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Task always produces identical failing test -> MAST FM-1.3 must halt on 2nd failure instead of looping forever.
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Failing loop test",
		ProviderID:      "mock",
		VerifyCommand:   "go test -run TestDeterministicFail ./...",
		MaxRetries:      10,
		MaxReworkCycles: 10,
		BudgetSeconds:   30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	esc := waitForState(t, st, task.ID, domain.StateEscalated, 20*time.Second)
	if esc.MASTFailureCode != string(mast.CodeStepRepetition) {
		t.Fatalf("expected FM-1.3_STEP_REPETITION escalation, got %q", esc.MASTFailureCode)
	}
}

func TestEnginePauseResumeAndCancelActiveTask(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	compute := provider.NewLocalComputeProvider("node-test", dataDir)
	mockProv := provider.NewMockIntelligenceProvider()
	eng, err := NewEngine(Config{
		DataDir:      dataDir,
		NodeID:       "node-test",
		MaxWorkers:   2,
		PollInterval: 30 * time.Millisecond,
	}, st, compute, []provider.IntelligenceProvider{mockProv})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() {
		cancel()
		eng.Stop()
	}()

	repoDir := setupSampleGoRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "slow_test.go"), []byte("package demo\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSlowCancel(t *testing.T) {\n\ttime.Sleep(15 * time.Second)\n}\n\nfunc TestSlowPause(t *testing.T) {\n\ttime.Sleep(1200 * time.Millisecond)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][]string{
		{"git", "-C", repoDir, "add", "slow_test.go"},
		{"git", "-C", repoDir, "commit", "-m", "add slow verify tests"},
	} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", c, err, string(out))
		}
	}

	proj, err := st.CreateProject(ctx, domain.Project{
		Name:     "cancel-pause-demo",
		RepoPath: repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Submit long-running verification task and cancel it while in VERIFYING.
	slowTask, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:     proj.ID,
		Title:         "Slow verify cancel test",
		ProviderID:    "mock",
		VerifyCommand: "go test -run TestSlowCancel ./...",
		BudgetSeconds: 30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	verifying := waitForState(t, st, slowTask.ID, domain.StateVerifying, 15*time.Second)
	wsPath := verifying.WorkspacePath
	if wsPath == "" {
		t.Fatalf("expected non-empty workspace path while verifying")
	}

	cancelled, err := eng.CancelTask(ctx, slowTask.ID, "operator", "abort slow verification")
	if err != nil || cancelled.State != domain.StateCancelled {
		t.Fatalf("expected CANCELLED, got %+v err=%v", cancelled, err)
	}
	// Worktree directory must be removed after cancellation.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(wsPath); os.IsNotExist(statErr) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected worktree %s cleaned up after CancelTask, statErr=%v", wsPath, statErr)
	}

	// 2. Submit a second task, pause it, verify PAUSED, resume it, verify COMPLETED.
	pauseTask, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Pause and resume test",
		ProviderID:      "mock",
		VerifyCommand:   "go test -run TestSlowPause ./...",
		RequireApproval: false,
		BudgetSeconds:   30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()
	_ = waitForState(t, st, pauseTask.ID, domain.StateVerifying, 15*time.Second)

	paused, err := eng.PauseTask(ctx, pauseTask.ID, "operator", "hold briefly")
	if err != nil || paused.State != domain.StatePaused {
		t.Fatalf("expected PAUSED, got %+v err=%v", paused, err)
	}
	if _, err := eng.ResumeTask(ctx, pauseTask.ID, "operator"); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}
	completed := waitForState(t, st, pauseTask.ID, domain.StateCompleted, 20*time.Second)
	if completed.State != domain.StateCompleted {
		t.Fatalf("expected COMPLETED after resume, got %s", completed.State)
	}
}

