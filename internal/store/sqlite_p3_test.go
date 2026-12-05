package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

func TestSchemaV4ChildGraphMaterializationAndValidation(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	var schemaVer string
	if err := st.DB().QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&schemaVer); err != nil {
		t.Fatal(err)
	}
	if schemaVer != "4" && schemaVer != "5" {
		t.Fatalf("expected schema_version 4 or 5, got %q", schemaVer)
	}

	proj := seedProject(t, st)
	parent, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:  proj.ID,
		Title:      "Parent P3 task",
		Complexity: domain.ComplexityComplex,
		State:      domain.StateExecuting,
		MaxRetries: 2,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Reject cycle.
	_, err = st.MaterializeChildGraph(ctx, parent.ID, 1, []domain.ChildTask{
		{PlanTaskID: "a", Title: "A", AuthorizedScope: []string{"a.go"}, Dependencies: []string{"b"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock"},
		{PlanTaskID: "b", Title: "B", AuthorizedScope: []string{"b.go"}, Dependencies: []string{"a"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock"},
	})
	if !errors.Is(err, ErrDependencyCycle) {
		t.Fatalf("expected ErrDependencyCycle, got %v", err)
	}

	// Reject missing dep.
	_, err = st.MaterializeChildGraph(ctx, parent.ID, 1, []domain.ChildTask{
		{PlanTaskID: "a", Title: "A", AuthorizedScope: []string{"a.go"}, Dependencies: []string{"nope"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock"},
	})
	if !errors.Is(err, ErrMissingDependency) {
		t.Fatalf("expected ErrMissingDependency, got %v", err)
	}

	// Reject traversal scope.
	_, err = st.MaterializeChildGraph(ctx, parent.ID, 1, []domain.ChildTask{
		{PlanTaskID: "a", Title: "A", AuthorizedScope: []string{"../etc/passwd"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock"},
	})
	if !errors.Is(err, ErrUnauthorizedScope) {
		t.Fatalf("expected ErrUnauthorizedScope, got %v", err)
	}

	// Valid fan-out/fan-in: base -> {left, right} -> join
	inputChildren := []domain.ChildTask{
		{PlanTaskID: "base", Title: "Base", AuthorizedScope: []string{"base.go"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock", Priority: 10},
		{PlanTaskID: "left", Title: "Left", AuthorizedScope: []string{"left.go"}, Dependencies: []string{"base"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock", Priority: 5},
		{PlanTaskID: "right", Title: "Right", AuthorizedScope: []string{"right.go"}, Dependencies: []string{"base"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock", Priority: 4},
		{PlanTaskID: "join", Title: "Join", AuthorizedScope: []string{"join_test.go"}, Dependencies: []string{"left", "right"}, ApprovedPlanHash: "h1", BaselineCommit: "abc", ProviderID: "mock", Priority: 1},
	}
	children, err := st.MaterializeChildGraph(ctx, parent.ID, 1, inputChildren)
	if err != nil {
		t.Fatalf("MaterializeChildGraph failed: %v", err)
	}
	if len(children) != 4 {
		t.Fatalf("expected 4 children, got %d", len(children))
	}

	// Idempotent call returns exact same children.
	children2, err := st.MaterializeChildGraph(ctx, parent.ID, 1, inputChildren)
	if err != nil || len(children2) != 4 || children2[0].ID != children[0].ID {
		t.Fatalf("expected idempotent materialize, got len=%d err=%v", len(children2), err)
	}

	ready, err := st.ListReadyChildTasks(ctx, parent.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 || ready[0].PlanTaskID != "base" {
		t.Fatalf("expected only base ready initially, got %+v", ready)
	}

	// Acquire + fail base -> transitive propagation blocks left, right, and join!
	leasedBase, err := st.AcquireChildLease(ctx, ready[0].ID, "w1", domain.RoleWorker1, domain.WorkerRoleImplementation, time.Minute, "abc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionChildFenced(ctx, leasedBase.ID, leasedBase.LeaseToken, domain.ChildFailed, "w1", nil); err != nil {
		t.Fatal(err)
	}
	blocked, err := st.PropagateDependencyFailure(ctx, parent.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(blocked) != 3 {
		t.Fatalf("expected 3 downstream children blocked by dependency failure propagation, got %d", len(blocked))
	}
}

func TestSchemaV4DuplicateResultApprovalInvalidationAndP3CrashRecovery(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	proj := seedProject(t, st)

	parent, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:           proj.ID,
		Title:               "P3 integration & recovery",
		Complexity:          domain.ComplexityComplex,
		ProviderID:          "mock",
		BaselineCommit:      "base123",
		SynthesizedPlanHash: "plan123",
		State:               domain.StateQueued,
		MaxRetries:          2,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	leasedP, err := st.AcquireTaskLease(ctx, parent.ID, "node-a:ctrl", time.Minute, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}

	children, err := st.MaterializeChildGraph(ctx, leasedP.ID, 1, []domain.ChildTask{
		{PlanTaskID: "c1", Title: "Child 1", AuthorizedScope: []string{"c1.go"}, ApprovedPlanHash: "plan123", BaselineCommit: "base123", ProviderID: "mock"},
		{PlanTaskID: "c2", Title: "Child 2", AuthorizedScope: []string{"c2.go"}, ApprovedPlanHash: "plan123", BaselineCommit: "base123", ProviderID: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}

	c1, err := st.AcquireChildLease(ctx, children[0].ID, "node-a:w1", domain.RoleWorker1, domain.WorkerRoleImplementation, time.Minute, "base123")
	if err != nil {
		t.Fatal(err)
	}
	att1, err := st.CreateChildAttempt(ctx, domain.ChildAttempt{
		ChildTaskID: c1.ID, ParentTaskID: parent.ID, AttemptNumber: 1, WorkerID: domain.RoleWorker1, WorkerRole: domain.WorkerRoleImplementation,
		ProviderID: "mock", NodeID: "node-a", LeaseToken: c1.LeaseToken, BaseCommit: "base123", CandidateBaseCommit: "base123",
	})
	if err != nil {
		t.Fatal(err)
	}

	c1, err = st.TransitionChildFenced(ctx, c1.ID, c1.LeaseToken, domain.ChildAwaitingIntegration, "worker_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.EnqueueIntegrationItemFenced(ctx, c1.LeaseToken, domain.IntegrationItem{
		ParentTaskID: parent.ID, ChildTaskID: c1.ID, AttemptID: att1.ID, AttemptNumber: 1, ApprovedPlanHash: "plan123",
		CandidateBaseCommit: "base123", ArtifactPath: "/tmp/a.patch", ArtifactHash: "ahash", DiffHash: "dhash",
	})
	if err != nil {
		t.Fatal(err)
	}

	claimed, err := st.ClaimNextIntegrationItem(ctx, parent.ID)
	if err != nil || claimed == nil || claimed.ID != item.ID {
		t.Fatalf("ClaimNextIntegrationItem failed: %+v err=%v", claimed, err)
	}
	claimed.State = domain.IntegrationAccepted
	claimed.IntegratedCommit = "cand123"
	if err := st.UpdateIntegrationItemFenced(ctx, c1.LeaseToken, *claimed); err != nil {
		t.Fatal(err)
	}
	c1, err = st.TransitionChildFenced(ctx, c1.ID, c1.LeaseToken, domain.ChildCompleted, "integrator", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Duplicate enqueue for completed child must reject.
	if _, err := st.EnqueueIntegrationItemFenced(ctx, c1.LeaseToken, domain.IntegrationItem{
		ParentTaskID: parent.ID, ChildTaskID: c1.ID, AttemptID: att1.ID, AttemptNumber: 2, ApprovedPlanHash: "plan123",
		ArtifactPath: "/tmp/a2.patch", ArtifactHash: "ahash2", DiffHash: "dhash2",
	}); !errors.Is(err, ErrStaleLease) {
		// Re-test with fresh attempt on DB unique index directly via ErrDuplicateResult check on active child:
		t.Fatalf("expected ErrStaleLease after terminal c1, got %v", err)
	}

	// Verify ErrDuplicateResult partial unique index when a second ACCEPTED row is attempted.
	c2, err := st.AcquireChildLease(ctx, children[1].ID, "node-a:w2", domain.RoleWorker2, domain.WorkerRoleImplementation, time.Minute, "base123")
	if err != nil {
		t.Fatal(err)
	}
	c2, err = st.TransitionChildFenced(ctx, c2.ID, c2.LeaseToken, domain.ChildAwaitingIntegration, "worker_2", nil)
	if err != nil {
		t.Fatal(err)
	}
	item2, err := st.EnqueueIntegrationItemFenced(ctx, c2.LeaseToken, domain.IntegrationItem{
		ParentTaskID: parent.ID, ChildTaskID: c2.ID, AttemptID: "att-2", AttemptNumber: 1, ApprovedPlanHash: "plan123",
		ArtifactPath: "/tmp/b.patch", ArtifactHash: "bhash", DiffHash: "bdhash",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed2, _ := st.ClaimNextIntegrationItem(ctx, parent.ID)
	claimed2.State = domain.IntegrationAccepted
	if err := st.UpdateIntegrationItemFenced(ctx, c2.LeaseToken, *claimed2); err != nil {
		t.Fatal(err)
	}
	// Try to enqueue another item on still-non-terminal c2 -> ErrDuplicateResult!
	if _, err := st.EnqueueIntegrationItemFenced(ctx, c2.LeaseToken, domain.IntegrationItem{
		ParentTaskID: parent.ID, ChildTaskID: c2.ID, AttemptID: "att-2b", AttemptNumber: 2, ApprovedPlanHash: "plan123",
		ArtifactPath: "/tmp/b2.patch", ArtifactHash: "bhash2", DiffHash: "bdhash2",
	}); !errors.Is(err, ErrDuplicateResult) {
		t.Fatalf("expected ErrDuplicateResult when ACCEPTED item already exists, got %v", err)
	}
	_ = item2

	// Verify InvalidatePendingApprovals supersedes pending approvals.
	if _, err := st.CreateApproval(ctx, domain.ApprovalRecord{
		TaskID: parent.ID, GateType: "human_signoff", Status: domain.ApprovalPending,
		BaselineCommit: "base123", ArtifactHash: "oldhash", PlanHash: "plan123", RequestedBy: "policy",
	}); err != nil {
		t.Fatal(err)
	}
	sup, err := st.InvalidatePendingApprovals(ctx, parent.ID, "new child integration invalidated candidate")
	if err != nil || sup != 1 {
		t.Fatalf("expected 1 invalidated approval, got %d err=%v", sup, err)
	}
	apprs, _ := st.ListApprovals(ctx, parent.ID)
	if len(apprs) != 1 || apprs[0].Status != domain.ApprovalSuperseded {
		t.Fatalf("expected ApprovalSuperseded, got %+v", apprs)
	}

	// Verify RecoverInFlightTasks resets INTEGRATING queue item & INTEGRATING/RUNNING child cleanly.
	_, err = st.TransitionChildFenced(ctx, c2.ID, c2.LeaseToken, domain.ChildIntegrating, "integrator", nil)
	if err != nil {
		t.Fatal(err)
	}
	oldTok := c2.LeaseToken
	if _, err := st.RecoverInFlightTasks(ctx, "node-a"); err != nil {
		t.Fatal(err)
	}
	recC2, err := st.GetChildTask(ctx, c2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if recC2.State != domain.ChildAwaitingIntegration || recC2.LeaseToken <= oldTok {
		t.Fatalf("expected c2 recovered to AWAITING_INTEGRATION with bumped lease token, got state=%s tok=%d old=%d", recC2.State, recC2.LeaseToken, oldTok)
	}
}
