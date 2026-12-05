package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

// Scenario 25: Serialized integration order produces deterministic candidate commit lineage across multi-child DAG.
func TestP3_25_SerializedIntegrationOrderAndCommitLineage(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "A", Title: "Base module", OwnedFiles: []string{"a.txt"}, AcceptanceTests: []string{"a"}},
		{ID: "B", Title: "Dependent module", OwnedFiles: []string{"b.txt"}, DependsOn: []string{"A"}, AcceptanceTests: []string{"b"}},
		{ID: "C", Title: "Parallel sibling", OwnedFiles: []string{"c.txt"}, AcceptanceTests: []string{"c"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 4
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Serialized integration lineage",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, provider.MockSpec{Summary: "3 integrated modules"}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForStates(t, st, task.ID, 35*time.Second, domain.StateAwaitingApproval)
	cp, err := st.GetIntegrationCheckpoint(ctx, awaiting.ID, 1)
	if err != nil || len(cp.IntegratedChildIDs) != 3 {
		t.Fatalf("expected 3 integrated children in checkpoint, got cp=%+v err=%v", cp, err)
	}
	if cp.CandidateCommit == cp.BaselineCommit || cp.CandidateCommit == "" {
		t.Fatalf("expected CandidateCommit distinct from baseline %s", cp.BaselineCommit)
	}
	qItems, err := st.ListIntegrationQueue(ctx, awaiting.ID)
	if err != nil || len(qItems) != 3 {
		t.Fatalf("expected 3 queued integration items, got %d err=%v", len(qItems), err)
	}
	for _, it := range qItems {
		if it.State != domain.IntegrationAccepted || it.IntegratedCommit == "" {
			t.Fatalf("expected ACCEPTED integration item with IntegratedCommit, got %+v", it)
		}
	}
}

func prepareQueuedParentTask(
	t *testing.T,
	st *store.SQLiteStore,
	repoDir string,
	proj domain.Project,
	title string,
	complexity domain.ComplexityClass,
	requireApproval bool,
) domain.Task {
	t.Helper()
	ctx := context.Background()
	baseline, err := provider.ResolveBaselineCommit(ctx, repoDir)
	if err != nil {
		t.Fatalf("resolve baseline commit: %v", err)
	}
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           title,
		Complexity:      complexity,
		ProviderID:      "mock",
		MaxRetries:      3,
		RequireApproval: requireApproval,
	}, nil)
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateValidating, "ctrl", "test validate", nil); err != nil {
		t.Fatalf("transition VALIDATING: %v", err)
	}
	queued, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "ctrl", "test queued", func(tk *domain.Task) {
		tk.BaselineCommit = baseline
	})
	if err != nil {
		t.Fatalf("transition QUEUED: %v", err)
	}
	return queued
}

// Scenario 26: Non-dependency sibling file ownership overlap conflict triggers bounded rework and escalates FM-2.5.
func TestP3_26_SiblingOverlapConflictTriggersReworkOrEscalate(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{Name: "overlap", RepoPath: repoDir, VerifyCommand: "go test ./..."})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "Sibling overlap test", domain.ComplexityStandard, false)
	leasedTask, err := st.AcquireTaskLease(ctx, task.ID, "ctrl:overlap", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}

	cm := NewCandidateManager(dataDir)
	compute := provider.NewLocalComputeProvider("node-overlap", dataDir)
	ig := NewIntegrator(st, compute, cm)

	// Materialize two independent siblings C1 and C2 (no dependency edge) that touch same shared.txt.
	children, err := st.MaterializeChildGraph(ctx, leasedTask.ID, 1, []domain.ChildTask{
		{PlanTaskID: "S1", Title: "Sibling 1", AuthorizedScope: []string{"shared.txt"}, BaselineCommit: leasedTask.BaselineCommit, MaxReworkCycles: 1},
		{PlanTaskID: "S2", Title: "Sibling 2", AuthorizedScope: []string{"shared.txt"}, BaselineCommit: leasedTask.BaselineCommit, MaxReworkCycles: 1},
	})
	if err != nil {
		t.Fatal(err)
	}

	runAndEnqueue := func(c domain.ChildTask, content string) domain.ChildTask {
		leasedC, lErr := st.AcquireChildLease(ctx, c.ID, "node:w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, leasedTask.BaselineCommit)
		if lErr != nil {
			t.Fatal(lErr)
		}
		_, wsPath, candBase, _, _, prepErr := cm.PrepareChildWorkspace(ctx, proj.RepoPath, leasedTask.ID, leasedC, leasedC.CurrentAttempt, leasedC.LeaseToken, nil, nil)
		if prepErr != nil {
			t.Fatal(prepErr)
		}
		if wErr := os.WriteFile(filepath.Join(wsPath, "shared.txt"), []byte(content), 0o644); wErr != nil {
			t.Fatal(wErr)
		}
		verC, vErr := st.TransitionChildFenced(ctx, leasedC.ID, leasedC.LeaseToken, domain.ChildVerifying, "w1", func(ch *domain.ChildTask) {
			ch.WorkspacePath = wsPath
		})
		if vErr != nil {
			t.Fatal(vErr)
		}
		ext, code, extErr := cm.ExtractAndValidateWorkerArtifacts(ctx, verC, verC.CurrentAttempt, wsPath, candBase)
		if extErr != nil {
			t.Fatalf("extract failed (code=%s): %v", code, extErr)
		}
		if _, eErr := st.EnqueueIntegrationItemFenced(ctx, verC.LeaseToken, domain.IntegrationItem{
			ParentTaskID:        leasedTask.ID,
			ChildTaskID:         verC.ID,
			AttemptNumber:       verC.CurrentAttempt,
			LeaseToken:          verC.LeaseToken,
			CandidateBaseCommit: candBase,
			ArtifactPath:        ext.ArtifactPath,
			ArtifactHash:        ext.ArtifactHash,
			DiffHash:            ext.DiffHash,
		}); eErr != nil {
			t.Fatal(eErr)
		}
		awaitC, aErr := st.TransitionChildFenced(ctx, verC.ID, verC.LeaseToken, domain.ChildAwaitingIntegration, "w1", nil)
		if aErr != nil {
			t.Fatal(aErr)
		}
		return awaitC
	}

	c1 := runAndEnqueue(children[0], "sibling-1-edit\n")
	c2 := runAndEnqueue(children[1], "sibling-2-edit\n")

	// 1st integration: S1 accepted cleanly; S2 overlaps shared.txt -> structured ConflictReport + REWORK_REQUIRED -> QUEUED (ReworkCount=1).
	_, _, _, err = ig.ProcessQueue(ctx, proj, leasedTask, 1, nil, []domain.ChildTask{c1, c2})
	if err != nil {
		t.Fatal(err)
	}
	c2After1, err := st.GetChildTask(ctx, c2.ID)
	if err != nil || c2After1.ReworkCount != 1 || c2After1.State != domain.ChildQueued || !strings.Contains(c2After1.ConflictReportJSON, "concurrent_file_ownership_overlap") {
		t.Fatalf("expected S2 rework_count=1 QUEUED with overlap conflict report, got %+v err=%v", c2After1, err)
	}

	// 2nd attempt still overlaps shared.txt -> MaxReworkCycles=1 exceeded -> ESCALATED FM-2.5_REPEATED_INTEGRATION_CONFLICT.
	c2Att2 := runAndEnqueue(c2After1, "sibling-2-edit-again\n")
	_, _, _, err = ig.ProcessQueue(ctx, proj, leasedTask, 1, nil, []domain.ChildTask{c1, c2Att2})
	if err != nil {
		t.Fatal(err)
	}
	c2After2, err := st.GetChildTask(ctx, c2.ID)
	if err != nil || c2After2.State != domain.ChildEscalated || c2After2.MASTFailureCode != string(mast.CodeRepeatedIntegrationConflict) {
		t.Fatalf("expected S2 ESCALATED %s, got state=%s mast=%s err=%v", mast.CodeRepeatedIntegrationConflict, c2After2.State, c2After2.MASTFailureCode, err)
	}
}

// Scenario 27: git apply --check merge conflict rolls back cleanly and preserves candidate state.
func TestP3_27_PatchMergeConflictRollbackPreservesCandidate(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{Name: "merge-conflict", RepoPath: repoDir})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "Merge conflict", domain.ComplexityStandard, false)
	leasedTask, err := st.AcquireTaskLease(ctx, task.ID, "ctrl:mc", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}

	cm := NewCandidateManager(dataDir)
	compute := provider.NewLocalComputeProvider("node-mc", dataDir)
	ig := NewIntegrator(st, compute, cm)

	// Child B depends on A (so overlap check skips A), with MaxReworkCycles=1.
	children, err := st.MaterializeChildGraph(ctx, leasedTask.ID, 1, []domain.ChildTask{
		{PlanTaskID: "A", Title: "Modify README", AuthorizedScope: []string{"README.md"}, BaselineCommit: leasedTask.BaselineCommit, MaxReworkCycles: 1},
		{PlanTaskID: "B", Title: "Conflicting README edit", Dependencies: []string{"A"}, AuthorizedScope: []string{"README.md"}, BaselineCommit: leasedTask.BaselineCommit, MaxReworkCycles: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	byPlan := make(map[string]domain.ChildTask, len(children))
	for _, ch := range children {
		byPlan[ch.PlanTaskID] = ch
	}
	childA, okA := byPlan["A"]
	childB, okB := byPlan["B"]
	if !okA || !okB {
		t.Fatalf("missing A/B children in materialized graph: %+v", children)
	}

	// Build stale conflicting patch for B from baseline BEFORE A modifies README.md.
	tmpWS := filepath.Join(dataDir, "manual-conflict-ws")
	if out, wErr := provider.NewHardenedGitCmd(ctx, repoDir, "worktree", "add", "--detach", tmpWS, leasedTask.BaselineCommit).CombinedOutput(); wErr != nil {
		t.Fatalf("worktree add tmpWS failed: %v (%s)", wErr, string(out))
	}
	if wErr := os.WriteFile(filepath.Join(tmpWS, "README.md"), []byte("# conflicting line from B\n"), 0o644); wErr != nil {
		t.Fatal(wErr)
	}
	extB, codeB, extBErr := cm.ExtractAndValidateWorkerArtifacts(ctx, childB, 1, tmpWS, leasedTask.BaselineCommit)
	if extBErr != nil {
		t.Fatalf("extract B failed (%s): %v", codeB, extBErr)
	}
	_ = provider.NewHardenedGitCmd(ctx, repoDir, "worktree", "remove", "--force", tmpWS).Run()

	// Complete A cleanly onto candidate repo modifying same README.md line.
	leasedA, err := st.AcquireChildLease(ctx, childA.ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, leasedTask.BaselineCommit)
	if err != nil {
		t.Fatal(err)
	}
	_, wsA, candA, _, _, prepErr := cm.PrepareChildWorkspace(ctx, proj.RepoPath, leasedTask.ID, leasedA, 1, leasedA.LeaseToken, nil, nil)
	if prepErr != nil {
		t.Fatal(prepErr)
	}
	if wErr := os.WriteFile(filepath.Join(wsA, "README.md"), []byte("# incompatible edit from A\n"), 0o644); wErr != nil {
		t.Fatal(wErr)
	}
	verA, err := st.TransitionChildFenced(ctx, leasedA.ID, leasedA.LeaseToken, domain.ChildVerifying, "w1", func(ch *domain.ChildTask) { ch.WorkspacePath = wsA })
	if err != nil {
		t.Fatal(err)
	}
	extA, codeA, extAErr := cm.ExtractAndValidateWorkerArtifacts(ctx, verA, 1, wsA, candA)
	if extAErr != nil {
		t.Fatalf("extract A failed (%s): %v", codeA, extAErr)
	}
	if _, err := st.EnqueueIntegrationItemFenced(ctx, verA.LeaseToken, domain.IntegrationItem{
		ParentTaskID: leasedTask.ID, ChildTaskID: verA.ID, AttemptNumber: 1, LeaseToken: verA.LeaseToken,
		CandidateBaseCommit: candA, ArtifactPath: extA.ArtifactPath, ArtifactHash: extA.ArtifactHash, DiffHash: extA.DiffHash,
	}); err != nil {
		t.Fatal(err)
	}
	awaitA, err := st.TransitionChildFenced(ctx, verA.ID, verA.LeaseToken, domain.ChildAwaitingIntegration, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ig.ProcessQueue(ctx, proj, leasedTask, 1, nil, []domain.ChildTask{awaitA, childB}); err != nil {
		t.Fatal(err)
	}

	cpAfterA, err := st.GetIntegrationCheckpoint(ctx, leasedTask.ID, 1)
	if err != nil {
		t.Fatal(err)
	}

	// Promote B -> QUEUED now that A completed, acquire B lease, and enqueue B's stale conflicting patch.
	if _, err := st.PromoteReadyChildTasks(ctx, leasedTask.ID, 1); err != nil {
		t.Fatal(err)
	}
	leasedB, err := st.AcquireChildLease(ctx, childB.ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, leasedTask.BaselineCommit)
	if err != nil {
		t.Fatal(err)
	}
	verB, err := st.TransitionChildFenced(ctx, leasedB.ID, leasedB.LeaseToken, domain.ChildVerifying, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	awaitB, err := st.TransitionChildFenced(ctx, verB.ID, verB.LeaseToken, domain.ChildAwaitingIntegration, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueIntegrationItemFenced(ctx, awaitB.LeaseToken, domain.IntegrationItem{
		ParentTaskID: leasedTask.ID, ChildTaskID: awaitB.ID, AttemptNumber: 1, LeaseToken: awaitB.LeaseToken,
		CandidateBaseCommit: leasedTask.BaselineCommit, ArtifactPath: extB.ArtifactPath, ArtifactHash: extB.ArtifactHash, DiffHash: extB.DiffHash,
	}); err != nil {
		t.Fatal(err)
	}

	allC, _ := st.ListChildTasks(ctx, leasedTask.ID, 1)
	if _, _, _, err := ig.ProcessQueue(ctx, proj, leasedTask, 1, nil, allC); err != nil {
		t.Fatal(err)
	}

	cpAfterB, err := st.GetIntegrationCheckpoint(ctx, leasedTask.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if cpAfterB.CandidateCommit != cpAfterA.CandidateCommit {
		t.Fatalf("expected CandidateCommit preserved at %s after merge conflict rollback, got %s", cpAfterA.CandidateCommit, cpAfterB.CandidateCommit)
	}
	bFinal, err := st.GetChildTask(ctx, awaitB.ID)
	if err != nil || bFinal.ReworkCount != 1 || !strings.Contains(bFinal.ConflictReportJSON, "patch_merge_conflict") {
		t.Fatalf("expected B ReworkCount=1 with patch_merge_conflict report, got %+v err=%v", bFinal, err)
	}
}

// Scenario 28: Integration verification failure resets candidate repository cleanly and escalates failing child.
func TestP3_28_IntegrationVerificationFailureRollsBackCandidate(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "GOOD", Title: "Valid file", OwnedFiles: []string{"good.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"good"}},
		{ID: "BAD", Title: "Breaks go build", OwnedFiles: []string{"broken.go"}, DependsOn: []string{"GOOD"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"bad"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, dataDir := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := map[string]any{
		"summary": "Integration verification rollback",
		"p3_child_configs": map[string]any{
			"BAD": map[string]any{"max_rework_cycles": 1},
		},
		"child_specs": map[string]any{
			"GOOD": provider.MockChildSpec{Files: []provider.MockFileEdit{{Path: "good.txt", Content: "good\n"}}},
			"BAD":  provider.MockChildSpec{Files: []provider.MockFileEdit{{Path: "broken.go", Content: "package demo\nfunc Broken( {\n"}}},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Rollback failing candidate patch",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	esc := waitForStates(t, st, task.ID, 40*time.Second, domain.StateEscalated)
	cp, err := st.GetIntegrationCheckpoint(ctx, esc.ID, 1)
	if err != nil || len(cp.IntegratedChildIDs) != 1 {
		t.Fatalf("expected only GOOD retained in checkpoint, got cp=%+v err=%v", cp, err)
	}
	// Candidate repo on disk must not retain broken.go after rollback!
	if _, statErr := os.Stat(filepath.Join(dataDir, "candidates", esc.ID, "repo", "broken.go")); !os.IsNotExist(statErr) {
		t.Fatalf("expected broken.go rolled back out of candidate workspace")
	}
}

// Scenario 29: Candidate change invalidates any pending prior parent approval (ApprovalSuperseded).
func TestP3_29_ApprovalInvalidationOnCandidateChange(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{Name: "app-inv", RepoPath: repoDir, RequireApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "Approval invalidation", domain.ComplexityStandard, true)
	leasedTask, err := st.AcquireTaskLease(ctx, task.ID, "ctrl", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}
	leasedTask, err = st.TransitionTaskFenced(ctx, leasedTask.ID, leasedTask.LeaseToken, domain.StateVerifying, "ctrl", nil)
	if err != nil {
		t.Fatal(err)
	}
	leasedTask, err = st.TransitionTaskFenced(ctx, leasedTask.ID, leasedTask.LeaseToken, domain.StateReviewing, "ctrl", nil)
	if err != nil {
		t.Fatal(err)
	}
	tl, pl, _ := st.GetLedgers(ctx, task.ID)

	// Record a PENDING human approval against old artifact hash before candidate changes.
	_, err = st.AcceptVerificationAndGateFenced(ctx, leasedTask.LeaseToken, leasedTask.ID, true, domain.ApprovalRecord{
		GateType:       "human_signoff",
		Status:         domain.ApprovalPending,
		BaselineCommit: leasedTask.BaselineCommit,
		ArtifactHash:   "old-artifact-hash",
		RequestedBy:    "policy",
		Reason:         "stale approval",
	}, tl, pl)
	if err != nil {
		t.Fatal(err)
	}

	// Move parent back into rework/executing and run Integrator applying a candidate patch -> old approval MUST become SUPERSEDED!
	if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateReworkRequested, "op", "rework", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "op", "requeue", nil); err != nil {
		t.Fatal(err)
	}
	leasedTask2, err := st.AcquireTaskLease(ctx, task.ID, "ctrl2", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}

	cm := NewCandidateManager(dataDir)
	compute := provider.NewLocalComputeProvider("node-inv", dataDir)
	ig := NewIntegrator(st, compute, cm)

	children, err := st.MaterializeChildGraph(ctx, leasedTask2.ID, 2, []domain.ChildTask{
		{PlanTaskID: "U1", Title: "Update file", AuthorizedScope: []string{"u1.txt"}, BaselineCommit: leasedTask2.BaselineCommit},
	})
	if err != nil {
		t.Fatal(err)
	}
	leasedC, err := st.AcquireChildLease(ctx, children[0].ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, leasedTask2.BaselineCommit)
	if err != nil {
		t.Fatal(err)
	}
	_, wsC, candC, _, _, prepErr := cm.PrepareChildWorkspace(ctx, proj.RepoPath, leasedTask2.ID, leasedC, 1, leasedC.LeaseToken, nil, nil)
	if prepErr != nil {
		t.Fatal(prepErr)
	}
	_ = os.WriteFile(filepath.Join(wsC, "u1.txt"), []byte("updated candidate\n"), 0o644)
	verC, err := st.TransitionChildFenced(ctx, leasedC.ID, leasedC.LeaseToken, domain.ChildVerifying, "w1", func(ch *domain.ChildTask) { ch.WorkspacePath = wsC })
	if err != nil {
		t.Fatal(err)
	}
	ext, _, extErr := cm.ExtractAndValidateWorkerArtifacts(ctx, verC, 1, wsC, candC)
	if extErr != nil {
		t.Fatal(extErr)
	}
	if _, err := st.EnqueueIntegrationItemFenced(ctx, verC.LeaseToken, domain.IntegrationItem{
		ParentTaskID: leasedTask2.ID, ChildTaskID: verC.ID, AttemptNumber: 1, LeaseToken: verC.LeaseToken,
		CandidateBaseCommit: candC, ArtifactPath: ext.ArtifactPath, ArtifactHash: ext.ArtifactHash, DiffHash: ext.DiffHash,
	}); err != nil {
		t.Fatal(err)
	}
	awaitC, err := st.TransitionChildFenced(ctx, verC.ID, verC.LeaseToken, domain.ChildAwaitingIntegration, "w1", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = ig.ProcessQueue(ctx, proj, leasedTask2, 2, nil, []domain.ChildTask{awaitC})
	if err != nil {
		t.Fatal(err)
	}

	var status string
	if err := st.DB().QueryRowContext(ctx, `SELECT status FROM approvals WHERE task_id = ? LIMIT 1`, task.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.ApprovalSuperseded) {
		t.Fatalf("expected prior approval invalidated to SUPERSEDED, got %q", status)
	}
}

// Scenario 30: Stale child lease token is rejected on attempt completion, integration enqueue, and integration apply.
func TestP3_30_StaleChildLeaseRejectedAtCompletionEnqueueAndIntegration(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{Name: "stale", RepoPath: repoDir})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "Stale child lease", domain.ComplexityStandard, false)
	leasedTask, err := st.AcquireTaskLease(ctx, task.ID, "ctrl:stale", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}

	children, err := st.MaterializeChildGraph(ctx, leasedTask.ID, 1, []domain.ChildTask{
		{PlanTaskID: "S1", Title: "Stale test", AuthorizedScope: []string{"s1.txt"}, BaselineCommit: leasedTask.BaselineCommit},
	})
	if err != nil {
		t.Fatal(err)
	}
	leased1, err := st.AcquireChildLease(ctx, children[0].ID, "w-old", domain.RoleWorker1, domain.WorkerRoleImplementation, 10*time.Second, leasedTask.BaselineCommit)
	if err != nil {
		t.Fatal(err)
	}
	att1, err := st.CreateChildAttempt(ctx, domain.ChildAttempt{ChildTaskID: leased1.ID, ParentTaskID: leasedTask.ID, AttemptNumber: 1, WorkerID: domain.RoleWorker1, WorkerRole: domain.WorkerRoleImplementation, ProviderID: "mock", NodeID: "n1", LeaseToken: leased1.LeaseToken, WorkspaceID: "ws1", WorkspacePath: t.TempDir(), BaseCommit: leasedTask.BaselineCommit, CandidateBaseCommit: leasedTask.BaselineCommit})
	if err != nil {
		t.Fatal(err)
	}

	// Bumping child lease via recovery / retry invalidates leased1.LeaseToken.
	if _, err := st.TransitionChildUnfenced(ctx, leased1.ID, domain.ChildFailed, "recovery", "fence old lease", nil); err != nil {
		t.Fatal(err)
	}

	att1.Status = "COMPLETED"
	if err := st.CompleteChildAttemptFenced(ctx, leased1.LeaseToken, att1); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease completing attempt with stale token, got %v", err)
	}
	if _, err := st.EnqueueIntegrationItemFenced(ctx, leased1.LeaseToken, domain.IntegrationItem{ParentTaskID: leasedTask.ID, ChildTaskID: leased1.ID, AttemptNumber: 1}); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease enqueueing integration with stale token, got %v", err)
	}
	if _, err := st.TransitionChildFenced(ctx, leased1.ID, leased1.LeaseToken, domain.ChildVerifying, "w-old", nil); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease transitioning child with stale token, got %v", err)
	}
}

// Scenario 31: Duplicate accepted integration item for same child task is rejected with ErrDuplicateResult.
func TestP3_31_DuplicateAcceptedIntegrationRejected(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{Name: "dup", RepoPath: repoDir})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "Dup int", domain.ComplexityStandard, false)
	children, err := st.MaterializeChildGraph(ctx, task.ID, 1, []domain.ChildTask{
		{PlanTaskID: "D1", Title: "Dup child", AuthorizedScope: []string{"d1.txt"}, BaselineCommit: task.BaselineCommit},
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, err := st.AcquireChildLease(ctx, children[0].ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, task.BaselineCommit)
	if err != nil {
		t.Fatal(err)
	}

	it1, err := st.EnqueueIntegrationItemFenced(ctx, leased.LeaseToken, domain.IntegrationItem{
		ParentTaskID: task.ID, ChildTaskID: leased.ID, AttemptNumber: 1, LeaseToken: leased.LeaseToken,
		CandidateBaseCommit: task.BaselineCommit, ArtifactPath: filepath.Join(dataDir, "p1.patch"), ArtifactHash: "h1", DiffHash: "dh1",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimNextIntegrationItem(ctx, task.ID)
	if err != nil || claimed == nil {
		t.Fatalf("expected claimed item, got %v err=%v", claimed, err)
	}
	claimed.State = domain.IntegrationAccepted
	claimed.IntegratedCommit = task.BaselineCommit
	if err := st.UpdateIntegrationItemFenced(ctx, leased.LeaseToken, *claimed); err != nil {
		t.Fatal(err)
	}
	_ = it1

	if _, dupErr := st.EnqueueIntegrationItemFenced(ctx, leased.LeaseToken, domain.IntegrationItem{
		ParentTaskID: task.ID, ChildTaskID: leased.ID, AttemptNumber: 2, LeaseToken: leased.LeaseToken,
	}); !errors.Is(dupErr, store.ErrDuplicateResult) {
		t.Fatalf("expected ErrDuplicateResult when enqueueing after ACCEPTED item, got %v", dupErr)
	}
}

// Scenario 32: Control-plane crash during ChildRunning recovers cleanly and reuses validated SynthesizedPlan.
func TestP3_32_CrashDuringChildRunningRecoversAndReusesPlan(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "haise.db")
	repoDir := setupSampleGoRepo(t)

	planTasks := []debate.ProposedPlanTask{
		{ID: "R1", Title: "Fast root", OwnedFiles: []string{"r1.txt"}, AcceptanceTests: []string{"r1"}},
		{ID: "R2", Title: "Slow dependent", OwnedFiles: []string{"r2.txt"}, DependsOn: []string{"R1"}, AcceptanceTests: []string{"r2"}},
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	st1, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	compute1 := provider.NewLocalComputeProvider("node-crash", dataDir)
	prov1 := newP3PlanMockProvider("mock", planTasks)
	eng1, err := NewEngine(Config{
		DataDir:          dataDir,
		NodeID:           "node-crash",
		RequestedWorkers: 2,
		MaxWorkers:       2,
		SystemResources:  newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288)),
		PollInterval:     20 * time.Millisecond,
	}, st1, compute1, []provider.IntelligenceProvider{prov1})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng1.Start(ctx1); err != nil {
		t.Fatal(err)
	}

	proj, _ := st1.CreateProject(ctx1, domain.Project{Name: "crash-run", RepoPath: repoDir, VerifyCommand: "go test ./...", RequireApproval: true})
	spec := provider.MockSpec{
		Summary: "Crash recovery during child R2 running",
		ChildSpecs: map[string]provider.MockChildSpec{
			"R1": {Files: []provider.MockFileEdit{{Path: "r1.txt", Content: "done1\n"}}},
			"R2": {DelayMs: 5000, RequireFilesPresent: []string{"r1.txt"}},
		},
	}
	task, _, _ := st1.SubmitTask(ctx1, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Crash mid-R2",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		MaxRetries:         3,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	eng1.Wake()

	// Wait until R1 is COMPLETED and R2 enters RUNNING before simulating abrupt engine crash.
	deadline := time.Now().Add(20 * time.Second)
	reachedRunning := false
	for time.Now().Before(deadline) {
		chs, _ := st1.ListChildTasks(ctx1, task.ID, 1)
		if len(chs) == 2 && chs[0].State == domain.ChildCompleted && chs[1].State == domain.ChildRunning {
			reachedRunning = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !reachedRunning {
		cancel1()
		eng1.Stop()
		_ = st1.Close()
		t.Fatalf("expected R1 COMPLETED and R2 RUNNING before simulating crash")
	}
	cancel1()
	eng1.Stop()
	_ = st1.Close()

	// Mutate SpecPayload so fast recovery runs R2 immediately upon restart (simulating resumed daemon without waiting 5s).
	st2, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	ctx2, cancel2 := context.WithCancel(context.Background())

	fastSpec := provider.MockSpec{
		Summary: "Recovered R2 finishes quickly",
		ChildSpecs: map[string]provider.MockChildSpec{
			"R1": {Files: []provider.MockFileEdit{{Path: "r1.txt", Content: "done1\n"}}},
			"R2": {DelayMs: 50, RequireFilesPresent: []string{"r1.txt"}, Files: []provider.MockFileEdit{{Path: "r2.txt", Content: "done2\n"}}},
		},
	}
	_, _ = st2.DB().ExecContext(ctx2, `UPDATE tasks SET spec_payload = ? WHERE id = ?`, mustSpecJSON(t, fastSpec), task.ID)

	compute2 := provider.NewLocalComputeProvider("node-crash", dataDir)
	prov2 := newP3PlanMockProvider("mock", planTasks)
	eng2, _ := NewEngine(Config{
		DataDir:          dataDir,
		NodeID:           "node-crash",
		RequestedWorkers: 2,
		MaxWorkers:       2,
		SystemResources:  newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288)),
		PollInterval:     20 * time.Millisecond,
	}, st2, compute2, []provider.IntelligenceProvider{prov2})
	if err := eng2.Start(ctx2); err != nil {
		cancel2()
		t.Fatal(err)
	}
	defer func() {
		cancel2()
		eng2.Stop()
	}()
	eng2.Wake()

	awaiting := waitForStates(t, st2, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	sub2, work2, _, _ := prov2.stats()
	if sub2 != 0 {
		t.Fatalf("expected validated plan reused after restart (0 Sublead calls on eng2), got sub2=%d", sub2)
	}
	if work2 != 1 {
		t.Fatalf("expected ONLY interrupted child R2 executed on eng2 (work2=1, R1 skipped), got work2=%d", work2)
	}
	if awaiting.RetryCount < 1 {
		t.Fatalf("expected RetryCount >= 1 on recovered parent task")
	}
}

// Scenario 33: Crash during ChildIntegrating recovers queued integration item with synced lease token and skips finished children.
func TestP3_33_CrashDuringChildIntegratingSyncsQueueTokenAndSkipsCompleted(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "haise.db")
	repoDir := setupSampleGoRepo(t)

	ctx := context.Background()
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, domain.Project{Name: "crash-int", RepoPath: repoDir, VerifyCommand: "go test ./...", RequireApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "Crash mid-integration", domain.ComplexityComplex, true)

	// Store validated plan & simulate T1 COMPLETED + T2 INTEGRATING when crash occurred.
	baseline := task.BaselineCommit
	plan := debate.SynthesizedEngineeringPlan{
		Version:              debate.ContractVersion,
		PlanID:               "plan-int-rec",
		TaskID:               task.ID,
		Attempt:              1,
		BaselineCommit:       baseline,
		Objectives:           []string{"recover integrating child"},
		ExplicitRequirements: []string{"test"},
		NonGoals:             []string{"none"},
		ImplementationTasks: []debate.ProposedPlanTask{
			{ID: "T1", Title: "Part 1", OwnedFiles: []string{"p1.txt"}, AcceptanceTests: []string{"1"}},
			{ID: "T2", Title: "Part 2", OwnedFiles: []string{"p2.txt"}, AcceptanceTests: []string{"2"}},
		},
		RegressionRequirements: []string{"ok"},
		RiskClassification:     "low",
	}
	planBytes, planSHA, _ := debate.CanonicalMarshal(plan)
	plan.PlanSHA256 = planSHA
	planBytes, _, _ = debate.CanonicalMarshal(plan)
	decBytes, _, _ := debate.CanonicalMarshal(debate.ResolutionDecision{Version: debate.ContractVersion, TaskID: task.ID, Attempt: 1, Outcome: "ACCEPTED", Accepted: true, SynthesizedPlan: &plan})
	leasedTask, err := st.AcquireTaskLease(ctx, task.ID, "node-rec:task", 30*time.Second, domain.StateAnalyzing)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSynthesizedPlanFenced(ctx, leasedTask.LeaseToken, task.ID, 1, plan.PlanID, baseline, planSHA, string(planBytes), string(decBytes), true); err != nil {
		t.Fatal(err)
	}
	leasedTask, err = st.TransitionTaskFenced(ctx, leasedTask.ID, leasedTask.LeaseToken, domain.StatePlanning, "ctrl", nil)
	if err != nil {
		t.Fatal(err)
	}
	leasedTask, err = st.TransitionTaskFenced(ctx, leasedTask.ID, leasedTask.LeaseToken, domain.StateExecuting, "ctrl", func(tk *domain.Task) {
		tk.SynthesizedPlanHash = planSHA
	})
	if err != nil {
		t.Fatal(err)
	}

	cm := NewCandidateManager(dataDir)
	compute := provider.NewLocalComputeProvider("node-rec", dataDir)
	ig := NewIntegrator(st, compute, cm)

	children, _ := st.MaterializeChildGraph(ctx, task.ID, 1, buildChildTasksFromPlan(leasedTask, &plan, 1))
	// Execute & integrate T1 completely via Integrator.
	lt1, _ := st.AcquireChildLease(ctx, children[0].ID, "node-rec:w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, baseline)
	_, ws1, cb1, _, _, _ := cm.PrepareChildWorkspace(ctx, repoDir, task.ID, lt1, 1, lt1.LeaseToken, nil, nil)
	_ = os.WriteFile(filepath.Join(ws1, "p1.txt"), []byte("p1-ok\n"), 0o644)
	vt1, _ := st.TransitionChildFenced(ctx, lt1.ID, lt1.LeaseToken, domain.ChildVerifying, "w1", func(ch *domain.ChildTask) { ch.WorkspacePath = ws1 })
	ext1, _, _ := cm.ExtractAndValidateWorkerArtifacts(ctx, vt1, 1, ws1, cb1)
	_, _ = st.EnqueueIntegrationItemFenced(ctx, vt1.LeaseToken, domain.IntegrationItem{
		ParentTaskID: task.ID, ChildTaskID: vt1.ID, AttemptNumber: 1, LeaseToken: vt1.LeaseToken,
		CandidateBaseCommit: cb1, ArtifactPath: ext1.ArtifactPath, ArtifactHash: ext1.ArtifactHash, DiffHash: ext1.DiffHash,
	})
	at1, _ := st.TransitionChildFenced(ctx, vt1.ID, vt1.LeaseToken, domain.ChildAwaitingIntegration, "w1", nil)
	_, _, _, _ = ig.ProcessQueue(ctx, proj, leasedTask, 1, &plan, []domain.ChildTask{at1, children[1]})

	// Prepare T2 up to INTEGRATING + IntegrationIntegrating (simulating mid-apply crash).
	lt2, _ := st.AcquireChildLease(ctx, children[1].ID, "node-rec:w2", domain.RoleWorker2, domain.WorkerRoleImplementation, 30*time.Second, baseline)
	_, ws2, cb2, _, _, _ := cm.PrepareChildWorkspace(ctx, repoDir, task.ID, lt2, 1, lt2.LeaseToken, nil, nil)
	_ = os.WriteFile(filepath.Join(ws2, "p2.txt"), []byte("p2-ok\n"), 0o644)
	vt2, _ := st.TransitionChildFenced(ctx, lt2.ID, lt2.LeaseToken, domain.ChildVerifying, "w2", func(ch *domain.ChildTask) { ch.WorkspacePath = ws2 })
	ext2, _, _ := cm.ExtractAndValidateWorkerArtifacts(ctx, vt2, 1, ws2, cb2)
	it2, _ := st.EnqueueIntegrationItemFenced(ctx, vt2.LeaseToken, domain.IntegrationItem{
		ParentTaskID: task.ID, ChildTaskID: vt2.ID, AttemptNumber: 1, LeaseToken: vt2.LeaseToken,
		CandidateBaseCommit: cb2, ArtifactPath: ext2.ArtifactPath, ArtifactHash: ext2.ArtifactHash, DiffHash: ext2.DiffHash,
	})
	_, _ = st.TransitionChildFenced(ctx, vt2.ID, vt2.LeaseToken, domain.ChildAwaitingIntegration, "w2", nil)
	_, _ = st.TransitionChildFenced(ctx, vt2.ID, vt2.LeaseToken, domain.ChildIntegrating, "integrator", nil)
	_, _ = st.DB().ExecContext(ctx, `UPDATE integration_queue SET state = 'INTEGRATING' WHERE id = ?`, it2.ID)
	_ = st.Close()

	// Restart fresh Engine on same DB -> must recover T2's queue token & integrate T2 cleanly without calling workers at all!
	st2, _ := store.OpenSQLite(dbPath)
	defer func() { _ = st2.Close() }()
	prov2 := newP3PlanMockProvider("mock", plan.ImplementationTasks)
	compute2 := provider.NewLocalComputeProvider("node-rec", dataDir)
	eng2, _ := NewEngine(Config{
		DataDir:          dataDir,
		NodeID:           "node-rec",
		RequestedWorkers: 2,
		MaxWorkers:       2,
		SystemResources:  newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288)),
		PollInterval:     20 * time.Millisecond,
	}, st2, compute2, []provider.IntelligenceProvider{prov2})
	ctx2, cancel2 := context.WithCancel(context.Background())
	if err := eng2.Start(ctx2); err != nil {
		cancel2()
		t.Fatal(err)
	}
	defer func() {
		cancel2()
		eng2.Stop()
	}()
	eng2.Wake()

	awaiting := waitForStates(t, st2, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	sub2, work2, _, _ := prov2.stats()
	if sub2 != 0 || work2 != 0 {
		t.Fatalf("expected 0 Sublead and 0 worker calls after recovery from ChildIntegrating, got sub2=%d work2=%d", sub2, work2)
	}
	diffText, _ := eng2.GetTaskDiff(ctx2, awaiting.ID)
	if !strings.Contains(diffText, "p1.txt") || !strings.Contains(diffText, "p2.txt") {
		t.Fatalf("expected combined p1.txt and p2.txt in final candidate diff, got %q", diffText)
	}
}

// Scenario 34: MAST FM-1.3 loop detection, FM-1.4 deadlock detection, and FM-3.5 rework budget exhaustion.
func TestP3_34_P3MASTLoopDeadlockAndReworkExhaustion(t *testing.T) {
	// 1. FM-1.4 Deadlock detection.
	dl := mast.DetectDependencyDeadlock([]domain.ChildTask{
		{ID: "c1", State: domain.ChildFailed},
		{ID: "c2", State: domain.ChildPending, Dependencies: []string{"c1"}},
	})
	if !dl.Halted || dl.Code != mast.CodeDependencyDeadlock {
		t.Fatalf("expected %s, got %+v", mast.CodeDependencyDeadlock, dl)
	}

	// 2. FM-1.3 Repeated identical integration failure & FM-3.5 Distinct failures exhausting MaxReworkCycles.
	dataDir := t.TempDir()
	st, _ := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{Name: "mast-rework", RepoPath: repoDir})
	if err != nil {
		t.Fatal(err)
	}
	task := prepareQueuedParentTask(t, st, repoDir, proj, "MAST test", domain.ComplexityStandard, false)
	cm := NewCandidateManager(dataDir)
	compute := provider.NewLocalComputeProvider("node-mast", dataDir)
	ig := NewIntegrator(st, compute, cm)

	children, _ := st.MaterializeChildGraph(ctx, task.ID, 1, []domain.ChildTask{
		{PlanTaskID: "LOOP", Title: "Same err loop", AuthorizedScope: []string{"a.txt"}, BaselineCommit: task.BaselineCommit, MaxReworkCycles: 5},
		{PlanTaskID: "EXH", Title: "Rework exhaust", AuthorizedScope: []string{"b.txt"}, BaselineCommit: task.BaselineCommit, MaxReworkCycles: 1},
	})
	byPlan := make(map[string]domain.ChildTask, len(children))
	for _, ch := range children {
		byPlan[ch.PlanTaskID] = ch
	}
	loopCh, ok := byPlan["LOOP"]
	if !ok {
		t.Fatalf("missing LOOP child in materialized graph")
	}
	exhCh, ok := byPlan["EXH"]
	if !ok {
		t.Fatalf("missing EXH child in materialized graph")
	}

	// Test FM-1.3 identical reason escalation:
	l1, _ := st.AcquireChildLease(ctx, loopCh.ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, task.BaselineCommit)
	ig.handleVerificationReworkOrFail(ctx, l1, "identical test failure output")
	cAfter1, _ := st.GetChildTask(ctx, l1.ID)
	if cAfter1.State != domain.ChildQueued || cAfter1.ReworkCount != 1 {
		t.Fatalf("expected first failure queued for rework, got %+v", cAfter1)
	}
	l2, _ := st.AcquireChildLease(ctx, cAfter1.ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, task.BaselineCommit)
	ig.handleVerificationReworkOrFail(ctx, l2, "identical test failure output")
	cLoopEsc, _ := st.GetChildTask(ctx, l2.ID)
	if cLoopEsc.State != domain.ChildEscalated || cLoopEsc.MASTFailureCode != string(mast.CodeStepRepetition) {
		t.Fatalf("expected FM-1.3 escalation on repeated identical failure, got %+v", cLoopEsc)
	}

	// Test FM-3.5 rework exhaustion across distinct failure reasons:
	e1, _ := st.AcquireChildLease(ctx, exhCh.ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, task.BaselineCommit)
	ig.handleVerificationReworkOrFail(ctx, e1, fmt.Sprintf("error variant 1 %s", sha256HexString("1")))
	eAfter1, _ := st.GetChildTask(ctx, e1.ID)
	e2, _ := st.AcquireChildLease(ctx, eAfter1.ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, 30*time.Second, task.BaselineCommit)
	ig.handleVerificationReworkOrFail(ctx, e2, fmt.Sprintf("error variant 2 %s", sha256HexString("2")))
	eExh, _ := st.GetChildTask(ctx, e2.ID)
	if eExh.State != domain.ChildEscalated || eExh.MASTFailureCode != string(mast.CodeUnproductiveRework) {
		t.Fatalf("expected FM-3.5 rework exhaustion escalation, got %+v", eExh)
	}
	_ = json.Marshal
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}
