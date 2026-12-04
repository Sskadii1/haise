package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

func openTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "haise.db")
	st, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite failed: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedProject(t *testing.T, st *SQLiteStore) domain.Project {
	t.Helper()
	p, err := st.CreateProject(context.Background(), domain.Project{
		Name:          "demo-proj",
		RepoPath:      t.TempDir(),
		DefaultBranch: "main",
		VerifyCommand: "go test ./...",
	})
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}
	return p
}

func TestWALPragmasAndIdempotentSubmission(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	var mode string
	if err := st.DB().QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	if mode != "wal" {
		t.Fatalf("expected WAL journal_mode, got %q", mode)
	}

	proj := seedProject(t, st)
	t1, existed, err := st.SubmitTask(ctx, domain.Task{
		IdempotencyKey: "req-123",
		ProjectID:      proj.ID,
		Title:          "Add feature X",
		MaxRetries:     2,
	}, nil)
	if err != nil || existed {
		t.Fatalf("first submit failed: existed=%v err=%v", existed, err)
	}

	t2, existed, err := st.SubmitTask(ctx, domain.Task{
		IdempotencyKey: "req-123",
		ProjectID:      proj.ID,
		Title:          "Add feature X duplicate",
	}, nil)
	if err != nil || !existed {
		t.Fatalf("expected idempotent duplicate hit, got existed=%v err=%v", existed, err)
	}
	if t2.ID != t1.ID {
		t.Fatalf("expected identical task ID %s, got %s", t1.ID, t2.ID)
	}
}

func TestDAGDependenciesAndCycleDetection(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	proj := seedProject(t, st)

	a, _, err := st.SubmitTask(ctx, domain.Task{ProjectID: proj.ID, Title: "A", State: domain.StateQueued}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := st.SubmitTask(ctx, domain.Task{ProjectID: proj.ID, Title: "B", State: domain.StateQueued}, []string{a.ID})
	if err != nil {
		t.Fatal(err)
	}

	ready, err := st.ListReadyTasks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 || ready[0].ID != a.ID {
		t.Fatalf("expected only task A ready before completion, got %+v", ready)
	}

	// Attempting to make A depend on B creates cycle A -> B -> A.
	if err := st.AddDependencies(ctx, a.ID, []string{b.ID}); !errors.Is(err, ErrDependencyCycle) {
		t.Fatalf("expected ErrDependencyCycle, got %v", err)
	}
	// Self-dependency must fail.
	if err := st.AddDependencies(ctx, a.ID, []string{a.ID}); !errors.Is(err, ErrDependencyCycle) {
		t.Fatalf("expected ErrDependencyCycle on self-dep, got %v", err)
	}

	// Complete A and confirm B becomes ready.
	leasedA, err := st.AcquireTaskLease(ctx, a.ID, "worker-1", time.Minute, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTaskFenced(ctx, a.ID, leasedA.LeaseToken, domain.StateVerifying, "w1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTaskFenced(ctx, a.ID, leasedA.LeaseToken, domain.StateReviewing, "w1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTaskFenced(ctx, a.ID, leasedA.LeaseToken, domain.StateCompleted, "w1", nil); err != nil {
		t.Fatal(err)
	}

	ready, err = st.ListReadyTasks(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 || ready[0].ID != b.ID {
		t.Fatalf("expected B ready after A completed, got %+v", ready)
	}
}

func TestMonotonicLeaseFencingRejectsStaleResults(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return now })

	proj := seedProject(t, st)
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:  proj.ID,
		Title:      "Fenced task",
		State:      domain.StateQueued,
		MaxRetries: 3,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	lease1, err := st.AcquireTaskLease(ctx, task.ID, "worker-old", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}

	// While lease1 is active, another worker cannot acquire it.
	if _, err := st.AcquireTaskLease(ctx, task.ID, "worker-new", 30*time.Second, domain.StateExecuting); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("expected ErrLeaseHeld, got %v", err)
	}

	// Advance clock past TTL and acquire a new lease with monotonic higher token.
	now = now.Add(45 * time.Second)
	lease2, err := st.AcquireTaskLease(ctx, task.ID, "worker-new", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatalf("expected lease acquisition after expiry, got %v", err)
	}
	if lease2.LeaseToken <= lease1.LeaseToken {
		t.Fatalf("expected strictly monotonic lease token (%d > %d)", lease2.LeaseToken, lease1.LeaseToken)
	}

	// Old worker attempts to record evidence and transition with stale token -> MUST FAIL.
	if _, err := st.SaveEvidenceFenced(ctx, lease1.LeaseToken, domain.EvidenceRecord{
		TaskID:   task.ID,
		Step:     "verify",
		Command:  "go test",
		ExitCode: 0,
		Verified: true,
	}); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease for SaveEvidenceFenced, got %v", err)
	}
	if _, err := st.TransitionTaskFenced(ctx, task.ID, lease1.LeaseToken, domain.StateVerifying, "worker-old", nil); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease for TransitionTaskFenced, got %v", err)
	}

	// New worker succeeds with lease2.LeaseToken.
	if _, err := st.SaveEvidenceFenced(ctx, lease2.LeaseToken, domain.EvidenceRecord{
		TaskID:       task.ID,
		Step:         "verify",
		CommitSHA:    "abc123",
		ArtifactHash: "deadbeef",
		Command:      "go test",
		ExitCode:     0,
		Verified:     true,
	}); err != nil {
		t.Fatalf("expected valid SaveEvidenceFenced for new lease: %v", err)
	}
	if _, err := st.TransitionTaskFenced(ctx, task.ID, lease2.LeaseToken, domain.StateVerifying, "worker-new", nil); err != nil {
		t.Fatalf("expected valid TransitionTaskFenced for new lease: %v", err)
	}
}

func TestBlindedHypothesisCommitRevealAndCrashRecovery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "persist.db")
	st, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	proj := seedProject(t, st)
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:  proj.ID,
		Title:      "Complex persisted task",
		Complexity: domain.ComplexityComplex,
		State:      domain.StateQueued,
		MaxRetries: 2,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Commit Sublead A only -> reveal blocked, ListHypotheses redacts payload.
	if _, err := st.CommitHypothesis(ctx, domain.HypothesisRecord{
		TaskID:      task.ID,
		AgentRole:   domain.RoleSubleadA,
		Round:       1,
		PayloadJSON: `{"plan":"A"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevealHypothesesIfBothCommitted(ctx, task.ID, 1); !errors.Is(err, ErrBlindedRevealBlocked) {
		t.Fatalf("expected ErrBlindedRevealBlocked when only A committed, got %v", err)
	}
	listed, err := st.ListHypotheses(ctx, task.ID)
	if err != nil || len(listed) != 1 || listed[0].PayloadJSON != "" {
		t.Fatalf("expected blinded payload to remain redacted before reveal, got %+v err=%v", listed, err)
	}

	// Commit Sublead B -> reveal succeeds.
	if _, err := st.CommitHypothesis(ctx, domain.HypothesisRecord{
		TaskID:      task.ID,
		AgentRole:   domain.RoleSubleadB,
		Round:       1,
		PayloadJSON: `{"plan":"B"}`,
	}); err != nil {
		t.Fatal(err)
	}
	revealed, err := st.RevealHypothesesIfBothCommitted(ctx, task.ID, 1)
	if err != nil || len(revealed) != 2 {
		t.Fatalf("expected 2 revealed hypotheses, got %d err=%v", len(revealed), err)
	}

	// Move task into EXECUTING with a lease and checkpoint, then simulate crash & reopen DB.
	leased, err := st.AcquireTaskLease(ctx, task.ID, "ctrl-1", time.Minute, domain.StateAnalyzing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveCheckpoint(ctx, domain.Checkpoint{
		TaskID:      task.ID,
		State:       domain.StateAnalyzing,
		Step:        "sublead_analysis",
		BaselineSHA: "000000",
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	st2, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = st2.Close() }()

	recovered, err := st2.RecoverInFlightTasks(ctx, "ctrl-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(recovered) != 1 || recovered[0].State != domain.StateQueued || recovered[0].RetryCount != 1 {
		t.Fatalf("expected task recovered to QUEUED with retry_count=1, got %+v", recovered)
	}
	if recovered[0].LeaseToken <= leased.LeaseToken {
		t.Fatalf("expected recovery to bump fencing token (%d > %d)", recovered[0].LeaseToken, leased.LeaseToken)
	}
}
