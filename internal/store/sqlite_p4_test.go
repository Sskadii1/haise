package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/nodeproto"
)

func openTestP4Store(t *testing.T) (*SQLiteStore, *time.Time) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "haise_p4_test.db")
	st, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	st.SetNowFunc(func() time.Time { return now })
	return st, &now
}

func seedTestParentAndChild(t *testing.T, st *SQLiteStore) (domain.Project, domain.Task, domain.ChildTask) {
	t.Helper()
	ctx := context.Background()
	proj, err := st.CreateProject(ctx, domain.Project{
		Name:          "p4-test-proj",
		RepoPath:      t.TempDir(),
		DefaultBranch: "main",
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:           proj.ID,
		Title:               "P4 Parent",
		Description:         "distributed DAG parent",
		ProviderID:          "mock",
		BaselineCommit:      strings.Repeat("a", 40),
		SynthesizedPlanHash: strings.Repeat("b", 64),
	}, nil)
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	children, err := st.MaterializeChildGraph(ctx, task.ID, 1, []domain.ChildTask{
		{
			PlanTaskID:       "T1",
			Title:            "Task 1",
			ApprovedPlanHash: strings.Repeat("b", 64),
			BaselineCommit:   strings.Repeat("a", 40),
			AuthorizedScope:  []string{"pkg/a"},
			ProviderID:       "mock",
			MaxRetries:       2,
		},
	})
	if err != nil {
		t.Fatalf("MaterializeChildGraph: %v", err)
	}
	return proj, task, children[0]
}

func TestSchemaV5AndEnrollmentTokenLifecycle(t *testing.T) {
	st, clock := openTestP4Store(t)
	ctx := context.Background()

	var ver string
	if err := st.db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&ver); err != nil {
		t.Fatalf("query schema_version: %v", err)
	}
	if ver != "5" {
		t.Fatalf("expected schema_version 5, got %q", ver)
	}

	pol := &domain.NodeOperatorPolicy{
		Enabled:          true,
		MaxWorkers:       2,
		MaxMemoryMB:      4096,
		AllowedProviders: []string{"mock"},
	}
	tok, err := st.CreateEnrollmentToken(ctx, "runner-alpha", domain.NodeRoleWorker, "enr-secret-token-1234", pol, "operator", 5*time.Minute)
	if err != nil {
		t.Fatalf("CreateEnrollmentToken: %v", err)
	}
	if tok.AuthorizedPolicy.MaxWorkers != 2 {
		t.Fatalf("expected normalized policy max_workers=2, got %+v", tok.AuthorizedPolicy)
	}

	// Wrong node_name fails.
	if _, err := st.ConsumeEnrollmentTokenAndRegisterNode(ctx, "enr-secret-token-1234", "runner-beta", domain.NodeRoleWorker, nodeproto.ProtocolVersion, nil, nil, "node-tok-alpha-9999", time.Hour); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("expected ErrInvalidAuth for wrong node_name, got %v", err)
	}

	// Valid consumption succeeds once.
	tel := &domain.NodeCapabilityReport{
		OS:         "linux",
		Arch:       "amd64",
		CPUCores:   4,
		TotalRAMMB: 8192,
		AvailRAMMB: 6000,
	}
	node, err := st.ConsumeEnrollmentTokenAndRegisterNode(ctx, "enr-secret-token-1234", "runner-alpha", domain.NodeRoleWorker, nodeproto.ProtocolVersion, map[string]string{"os": "linux"}, tel, "node-tok-alpha-9999", time.Hour)
	if err != nil {
		t.Fatalf("ConsumeEnrollmentTokenAndRegisterNode: %v", err)
	}
	if node.Status != string(domain.NodeStatusOnline) || node.AuthorizedPolicy == nil || node.AuthorizedPolicy.MaxWorkers != 2 {
		t.Fatalf("unexpected enrolled node: %+v", node)
	}

	// Single-use token replay MUST fail.
	if _, err := st.ConsumeEnrollmentTokenAndRegisterNode(ctx, "enr-secret-token-1234", "runner-alpha", domain.NodeRoleWorker, nodeproto.ProtocolVersion, nil, nil, "node-tok-alpha-replay", time.Hour); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("expected ErrInvalidAuth on enrollment token replay, got %v", err)
	}

	// Expired enrollment token MUST fail.
	if _, err := st.CreateEnrollmentToken(ctx, "runner-exp", domain.NodeRoleWorker, "enr-exp-token-1234", nil, "operator", 1*time.Minute); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(2 * time.Minute)
	if _, err := st.ConsumeEnrollmentTokenAndRegisterNode(ctx, "enr-exp-token-1234", "runner-exp", domain.NodeRoleWorker, nodeproto.ProtocolVersion, nil, nil, "node-tok-exp-1111", time.Hour); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expected ErrTokenExpired on expired enrollment token, got %v", err)
	}

	// Auth succeeds with issued node token and fails after rotation + revocation.
	authNode, err := st.AuthenticateNode(ctx, node.ID, "node-tok-alpha-9999")
	if err != nil || authNode.ID != node.ID {
		t.Fatalf("AuthenticateNode failed: %v", err)
	}
	if _, err := st.AuthenticateNode(ctx, node.ID, "wrong-token"); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("expected ErrInvalidAuth on wrong node token, got %v", err)
	}

	if _, err := st.RotateNodeToken(ctx, node.ID, "node-tok-alpha-rotated-1", time.Hour, "operator"); err != nil {
		t.Fatalf("RotateNodeToken: %v", err)
	}
	if _, err := st.AuthenticateNode(ctx, node.ID, "node-tok-alpha-9999"); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("expected old token invalid after rotation, got %v", err)
	}
	if _, err := st.AuthenticateNode(ctx, node.ID, "node-tok-alpha-rotated-1"); err != nil {
		t.Fatalf("expected new rotated token valid, got %v", err)
	}

	if _, err := st.RevokeNode(ctx, node.ID, "compromised host", "operator"); err != nil {
		t.Fatalf("RevokeNode: %v", err)
	}
	if _, err := st.AuthenticateNode(ctx, node.ID, "node-tok-alpha-rotated-1"); !errors.Is(err, ErrNodeRevoked) {
		t.Fatalf("expected ErrNodeRevoked after revocation, got %v", err)
	}
}

func TestDistributedAssignmentFencingIdempotencyExpiryAndRestartRecovery(t *testing.T) {
	st, clock := openTestP4Store(t)
	ctx := context.Background()
	_, _, child := seedTestParentAndChild(t, st)

	_, err := st.CreateEnrollmentToken(ctx, "worker-1", domain.NodeRoleWorker, "enr-w1-token-1234", nil, "operator", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	w1, err := st.ConsumeEnrollmentTokenAndRegisterNode(ctx, "enr-w1-token-1234", "worker-1", domain.NodeRoleWorker, nodeproto.ProtocolVersion, nil, nil, "tok-w1-secret-1234", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	_, err = st.CreateEnrollmentToken(ctx, "worker-2", domain.NodeRoleWorker, "enr-w2-token-1234", nil, "operator", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := st.ConsumeEnrollmentTokenAndRegisterNode(ctx, "enr-w2-token-1234", "worker-2", domain.NodeRoleWorker, nodeproto.ProtocolVersion, nil, nil, "tok-w2-secret-1234", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	bundleHash := strings.Repeat("c", 64)
	asg1, c1, err := st.CreateNodeAssignmentFenced(ctx, child.ID, w1.ID, "poll-req-1", 10*time.Second, child.BaselineCommit, "", bundleHash, 2048)
	if err != nil {
		t.Fatalf("CreateNodeAssignmentFenced: %v", err)
	}
	if asg1.LeaseToken <= 0 || c1.State != domain.ChildRunning {
		t.Fatalf("unexpected assignment/child state: asg=%+v child=%+v", asg1, c1)
	}

	// Idempotent poll retry returns identical assignment.
	asg1Dup, _, err := st.CreateNodeAssignmentFenced(ctx, child.ID, w1.ID, "poll-req-1", 10*time.Second, child.BaselineCommit, "", bundleHash, 2048)
	if err != nil || asg1Dup.ID != asg1.ID || asg1Dup.LeaseToken != asg1.LeaseToken {
		t.Fatalf("expected idempotent poll assignment %s, got %+v err=%v", asg1.ID, asg1Dup, err)
	}

	// Lease renewal succeeds before expiry and bumps child expiry too.
	*clock = clock.Add(5 * time.Second)
	renewed, err := st.RenewNodeAssignmentLeaseFenced(ctx, asg1.ID, w1.ID, asg1.LeaseToken, 10*time.Second)
	if err != nil || renewed.State != domain.AssignmentRunning {
		t.Fatalf("RenewNodeAssignmentLeaseFenced failed: %v asg=%+v", err, renewed)
	}

	// Control plane restart while w1's lease is STILL unexpired preserves the remote lease!
	if _, err := st.RecoverInFlightTasks(ctx, "node-local:"); err != nil {
		t.Fatalf("RecoverInFlightTasks: %v", err)
	}
	preserved, err := st.GetNodeAssignment(ctx, asg1.ID)
	if err != nil || preserved.State != domain.AssignmentRunning {
		t.Fatalf("expected unexpired remote assignment to survive CP restart, got %+v err=%v", preserved, err)
	}

	// Wrong node cannot submit artifact or result on asg1.
	if _, err := st.UpdateNodeAssignmentTransferFenced(ctx, asg1.ID, w2.ID, asg1.LeaseToken, "/tmp/art.patch", strings.Repeat("d", 64), 100, true); !errors.Is(err, ErrInvalidAuth) {
		t.Fatalf("expected ErrInvalidAuth for wrong node artifact upload, got %v", err)
	}

	// Advance clock past lease expiry & heartbeat timeout -> ExpireStaleNodeAssignments requeues child cleanly.
	*clock = clock.Add(25 * time.Second)
	expList, offlineNodes, err := st.ExpireStaleNodeAssignments(ctx, 20*time.Second)
	if err != nil {
		t.Fatalf("ExpireStaleNodeAssignments: %v", err)
	}
	if len(expList) != 1 || expList[0].ID != asg1.ID || len(offlineNodes) < 1 {
		t.Fatalf("expected assignment expiry + offline sweep, got exp=%v offline=%v", expList, offlineNodes)
	}

	// Late result submission with stale lease token from w1 MUST be rejected.
	lateReq := nodeproto.AssignmentResultRequest{
		ProtocolVersion:         nodeproto.ProtocolVersion,
		NodeID:                  w1.ID,
		LeaseToken:              asg1.LeaseToken,
		AttemptNumber:           asg1.AttemptNumber,
		PlanHash:                asg1.PlanHash,
		BaselineCommit:          asg1.BaselineCommit,
		DependencyCandidateHash: asg1.DependencyCandidateHash,
		Status:                  "SUCCEEDED",
		ArtifactHash:            strings.Repeat("e", 64),
		DiffHash:                strings.Repeat("f", 64),
		ArtifactBytes:           50,
		Manifest:                &domain.ArtifactManifest{Version: nodeproto.ArtifactManifestVersion},
	}
	if _, _, err := st.AcceptRemoteAssignmentResultFenced(ctx, lateReq, asg1.ID, "/tmp/a.patch", lateReq.DiffHash, []string{"pkg/a/x.go"}); !errors.Is(err, ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease on stale late result, got %v", err)
	}

	// w2 comes online via heartbeat and executes fresh fenced attempt.
	_, _, err = st.UpdateNodeHeartbeat(ctx, w2.ID, "online", nil, nil, 64)
	if err != nil {
		t.Fatalf("UpdateNodeHeartbeat w2: %v", err)
	}
	asg2, _, err := st.CreateNodeAssignmentFenced(ctx, child.ID, w2.ID, "poll-req-2", 20*time.Second, child.BaselineCommit, "", bundleHash, 2048)
	if err != nil {
		t.Fatalf("CreateNodeAssignmentFenced w2: %v", err)
	}
	if asg2.LeaseToken <= asg1.LeaseToken || asg2.AttemptNumber != 2 {
		t.Fatalf("expected monotonic fence token & attempt 2, got %+v", asg2)
	}

	artPath := filepath.Join(t.TempDir(), "patch.diff")
	artHash := strings.Repeat("1", 64)
	diffHash := strings.Repeat("2", 64)
	if _, err := st.UpdateNodeAssignmentTransferFenced(ctx, asg2.ID, w2.ID, asg2.LeaseToken, artPath, artHash, 128, true); err != nil {
		t.Fatalf("UpdateNodeAssignmentTransferFenced: %v", err)
	}

	okReq := nodeproto.AssignmentResultRequest{
		ProtocolVersion:         nodeproto.ProtocolVersion,
		NodeID:                  w2.ID,
		LeaseToken:              asg2.LeaseToken,
		AttemptNumber:           asg2.AttemptNumber,
		PlanHash:                asg2.PlanHash,
		BaselineCommit:          asg2.BaselineCommit,
		DependencyCandidateHash: asg2.DependencyCandidateHash,
		Status:                  "SUCCEEDED",
		ExecutionBackend:        "linux-ns",
		ResultJSON:              `{"ok":true}`,
		ArtifactHash:            artHash,
		DiffHash:                diffHash,
		ArtifactBytes:           128,
		Manifest:                &domain.ArtifactManifest{Version: nodeproto.ArtifactManifestVersion, ArtifactHash: artHash, DiffHash: diffHash},
	}
	doneAsg, intItem, err := st.AcceptRemoteAssignmentResultFenced(ctx, okReq, asg2.ID, artPath, diffHash, []string{"pkg/a/x.go"})
	if err != nil {
		t.Fatalf("AcceptRemoteAssignmentResultFenced: %v", err)
	}
	if doneAsg.State != domain.AssignmentCompleted || intItem == nil || intItem.State != domain.IntegrationQueued {
		t.Fatalf("expected completed assignment & queued integration item, got asg=%+v int=%+v", doneAsg, intItem)
	}

	// Duplicate submission on completed assignment MUST be rejected as stale/duplicate.
	if _, _, err := st.AcceptRemoteAssignmentResultFenced(ctx, okReq, asg2.ID, artPath, diffHash, []string{"pkg/a/x.go"}); err == nil {
		t.Fatalf("expected duplicate/stale rejection after completion")
	}
}
