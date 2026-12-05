package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/Sskadii1/haise/internal/store"
)

var p4TestSeq atomic.Int64

func nextP4Token(prefix string) string {
	return fmt.Sprintf("%s-%04d-tok", prefix, p4TestSeq.Add(1))
}

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func healthyTel(name string, agg bool) *domain.NodeCapabilityReport {
	note := "per-process linux-ns limits only (no delegated cgroup v2)"
	if agg {
		note = "delegated cgroup v2 aggregate limits enforced"
	}
	return &domain.NodeCapabilityReport{
		OS:                      "linux",
		Arch:                    "amd64",
		Hostname:                name,
		CPUCores:                4,
		EffectiveCPUCap:         4,
		EffectiveIOCap:          4,
		TotalRAMMB:              16384,
		AvailRAMMB:              12288,
		DiskAvailMB:             40960,
		ReadyProviders:          []string{"mock"},
		SupportedWorkloads:      []string{"cpu", "io"},
		PrimarySandbox:          "linux-ns",
		SandboxBackends:         []string{"linux-ns"},
		AggregateLimitsEnforced: agg,
		LimitScopeNote:          note,
		ReportedAt:              time.Now().UTC(),
	}
}

func enrollSimNode(t *testing.T, st *store.SQLiteStore, name string, pol *domain.NodeOperatorPolicy, tel *domain.NodeCapabilityReport) domain.NodeInfo {
	t.Helper()
	ctx := context.Background()
	enrTok := nextP4Token("enr-" + name)
	nodeTok := nextP4Token("nd-" + name)
	if pol == nil {
		pol = &domain.NodeOperatorPolicy{
			Enabled:          true,
			MaxWorkers:       2,
			AllowedProviders: []string{"mock"},
		}
	}
	if _, err := st.CreateEnrollmentToken(ctx, name, domain.NodeRoleWorker, enrTok, pol, "p4-test", 10*time.Minute); err != nil {
		t.Fatalf("CreateEnrollmentToken(%s): %v", name, err)
	}
	if tel == nil {
		tel = healthyTel(name, false)
	}
	node, err := st.ConsumeEnrollmentTokenAndRegisterNode(
		ctx,
		enrTok,
		name,
		domain.NodeRoleWorker,
		nodeproto.ProtocolVersion,
		map[string]string{"os": tel.OS},
		tel,
		nodeTok,
		24*time.Hour,
	)
	if err != nil {
		t.Fatalf("ConsumeEnrollmentTokenAndRegisterNode(%s): %v", name, err)
	}
	return node
}

func setupRemoteOnlyP4Engine(t *testing.T, planTasks []debate.ProposedPlanTask, cfgFn func(*Config)) (*store.SQLiteStore, *Engine, domain.Project, func(time.Duration)) {
	t.Helper()
	var clockMu sync.Mutex
	curNow := time.Now().UTC().Truncate(time.Millisecond)

	mockProv := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(cfg *Config) {
		cfg.DisableLocalWorkers = true
		cfg.MaxWorkers = 4
		cfg.HeartbeatTimeout = 10 * time.Second
		cfg.LeaseTTL = 12 * time.Second
		cfg.PollInterval = 25 * time.Millisecond
		if cfgFn != nil {
			cfgFn(cfg)
		}
	}, mockProv)

	st.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	})
	advance := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}
	return st, eng, proj, advance
}

func submitRemoteParentTask(t *testing.T, st *store.SQLiteStore, eng *Engine, proj domain.Project, spec map[string]any, requireApproval bool) domain.Task {
	t.Helper()
	ctx := context.Background()
	specJSON := mustSpecJSON(t, spec)
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "P4 Distributed Parent",
		Description:     "Run P4 distributed workflow",
		Complexity:      domain.ComplexityComplex,
		ProviderID:      "mock",
		VerifyCommand:   "go test -v ./...",
		RequireApproval: requireApproval,
		SpecPayload:     specJSON,
		MaxRetries:      2,
		MaxReworkCycles: 2,
		BudgetSeconds:   60,
	}, nil)
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	eng.Wake()
	return task
}

func waitForReadyRemoteChildren(t *testing.T, st *store.SQLiteStore, parentTaskID string, minReady int) []domain.ChildTask {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		task, err := st.GetTask(ctx, parentTaskID)
		if err == nil && (task.State == domain.StateFailed || task.State == domain.StateEscalated) {
			t.Fatalf("parent task %s failed unexpectedly: state=%s err=%s", parentTaskID, task.State, task.ErrorMessage)
		}
		if err == nil && task.State == domain.StateExecuting {
			ready, rErr := st.ListReadyChildTasks(ctx, parentTaskID, 1)
			if rErr == nil && len(ready) >= minReady {
				return ready
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	ready, _ := st.ListReadyChildTasks(ctx, parentTaskID, 1)
	task, _ := st.GetTask(ctx, parentTaskID)
	t.Fatalf("timed out waiting for >=%d ready children on parent %s (state=%s ready=%d)", minReady, parentTaskID, task.State, len(ready))
	return nil
}

func makeNewFilePatch(filePath, content string) []byte {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\n", filePath, filePath)
	b.WriteString("new file mode 100644\n")
	b.WriteString("--- /dev/null\n")
	fmt.Fprintf(&b, "+++ b/%s\n", filePath)
	fmt.Fprintf(&b, "@@ -0,0 +1,%d @@\n", len(lines))
	for _, ln := range lines {
		b.WriteByte('+')
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func buildValidResultReq(nodeID string, work *nodeproto.WorkAssignment, patchBytes []byte, files []string) nodeproto.AssignmentResultRequest {
	sumHex := sha256HexBytes(patchBytes)
	return nodeproto.AssignmentResultRequest{
		ProtocolVersion:         nodeproto.ProtocolVersion,
		NodeID:                  nodeID,
		LeaseToken:              work.LeaseToken,
		AttemptNumber:           work.AttemptNumber,
		PlanHash:                work.PlanHash,
		BaselineCommit:          work.BaselineCommit,
		DependencyCandidateHash: work.DependencyCandidateHash,
		Status:                  "SUCCEEDED",
		ExecutionBackend:        "linux-ns",
		AggregateLimitsEnforced: false,
		ResultJSON:              `{"summary":"remote child ok"}`,
		ChangedFiles:            files,
		ArtifactHash:            sumHex,
		DiffHash:                sumHex,
		ArtifactBytes:           int64(len(patchBytes)),
		ObservedMemBytes:        16 * 1024 * 1024,
		DurationMs:              25,
		Manifest: &domain.ArtifactManifest{
			Version:                 nodeproto.ArtifactManifestVersion,
			ProducingNodeID:         nodeID,
			ParentTaskID:            work.ParentTaskID,
			ChildTaskID:             work.ChildTaskID,
			AssignmentID:            work.AssignmentID,
			AttemptNumber:           work.AttemptNumber,
			LeaseToken:              work.LeaseToken,
			PlanHash:                work.PlanHash,
			BaselineCommit:          work.BaselineCommit,
			DependencyCandidateHash: work.DependencyCandidateHash,
			DependencyLineage:       work.DependencyLineage,
			ExecutionBackend:        "linux-ns",
			ArtifactFormat:          "patch",
			ArtifactHash:            sumHex,
			DiffHash:                sumHex,
			ArtifactBytes:           int64(len(patchBytes)),
			ChangedFiles:            files,
		},
	}
}

func uploadAndSubmitRemoteWork(t *testing.T, cs *ClusterScheduler, nodeID string, work *nodeproto.WorkAssignment, patchBytes []byte, files []string) {
	t.Helper()
	ctx := context.Background()
	sumHex := sha256HexBytes(patchBytes)
	upResp, err := cs.ReceiveArtifactChunk(ctx, work.AssignmentID, nodeID, work.LeaseToken, 0, true, sumHex, "patch", bytes.NewReader(patchBytes))
	if err != nil || !upResp.Finalized {
		t.Fatalf("ReceiveArtifactChunk failed: resp=%+v err=%v", upResp, err)
	}
	resReq := buildValidResultReq(nodeID, work, patchBytes, files)
	resResp, err := cs.AcceptRemoteResult(ctx, work.AssignmentID, nodeID, resReq)
	if err != nil || !resResp.Accepted {
		t.Fatalf("AcceptRemoteResult failed: resp=%+v err=%v", resResp, err)
	}
}

func TestP4_15_OperatorPolicyCeilingOverridesUntrustedNodeTelemetry(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Normal Mem", OwnedFiles: []string{"pkg/t1.go"}, AcceptanceTests: []string{"1"}},
		{ID: "T2", Title: "Normal Mem 2", OwnedFiles: []string{"pkg/t2.go"}, AcceptanceTests: []string{"2"}},
		{ID: "Big", Title: "Big Mem", OwnedFiles: []string{"pkg/big.go"}, AcceptanceTests: []string{"3"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	// Node reports huge 16 cores / 64 GB RAM, but operator policy strictly caps MaxWorkers=1 and MaxMemoryMB=1024.
	tel := healthyTel("node-untrusted-tel", false)
	tel.CPUCores = 16
	tel.TotalRAMMB = 65536
	tel.AvailRAMMB = 60000
	node := enrollSimNode(t, st, "node-capped", &domain.NodeOperatorPolicy{
		Enabled:          true,
		MaxWorkers:       1,
		MaxMemoryMB:      1024,
		AllowedProviders: []string{"mock"},
	}, tel)

	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "policy ceiling check",
		"p3_child_configs": map[string]any{
			"T1":  map[string]any{"memory_mb": 512},
			"T2":  map[string]any{"memory_mb": 512},
			"Big": map[string]any{"memory_mb": 2048},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 3)

	// Confirm Big (2048 MB > policy 1024 MB) fails ValidateNodeCompatibility even with 0 active slots.
	children, _ := st.ListChildTasks(ctx, task.ID, 1)
	for _, ch := range children {
		if ch.PlanTaskID == "Big" {
			ok, reason := eng.Cluster().ValidateNodeCompatibility(node, ch, 0, 0, 4)
			if ok || !strings.Contains(reason, "memory cap") {
				t.Fatalf("expected policy max_memory_mb=1024 to reject 2048MB child; ok=%v reason=%q", ok, reason)
			}
		}
	}

	// Poll 1: node self-reports FreeSlots=4, gets exactly 1 work assignment (T1 or T2).
	p1, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          node.ID,
		RequestID:       "p15-1",
		FreeSlots:       4,
		Telemetry:       tel,
	})
	if err != nil || !p1.WorkAvailable || p1.Assignment == nil {
		t.Fatalf("expected 1st assignment within policy cap, got %+v err=%v", p1, err)
	}
	if p1.Assignment.PlanTaskID == "Big" {
		t.Fatalf("2048MB task Big bypassed policy ceiling!")
	}

	// Poll 2: node still claims FreeSlots=3, but operator MaxWorkers=1 blocks a 2nd concurrent assignment.
	p2, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          node.ID,
		RequestID:       "p15-2",
		FreeSlots:       3,
		Telemetry:       tel,
	})
	if err != nil || p2.WorkAvailable {
		t.Fatalf("expected 2nd poll blocked by operator MaxWorkers=1 ceiling, got %+v err=%v", p2, err)
	}
}

func TestP4_16_GlobalActiveWorkersCapFourAcrossMultipleNodes(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "G1", Title: "G1", OwnedFiles: []string{"pkg/g1.go"}, AcceptanceTests: []string{"1"}},
		{ID: "G2", Title: "G2", OwnedFiles: []string{"pkg/g2.go"}, AcceptanceTests: []string{"2"}},
		{ID: "G3", Title: "G3", OwnedFiles: []string{"pkg/g3.go"}, AcceptanceTests: []string{"3"}},
		{ID: "G4", Title: "G4", OwnedFiles: []string{"pkg/g4.go"}, AcceptanceTests: []string{"4"}},
		{ID: "G5", Title: "G5", OwnedFiles: []string{"pkg/g5.go"}, AcceptanceTests: []string{"5"}},
		{ID: "G6", Title: "G6", OwnedFiles: []string{"pkg/g6.go"}, AcceptanceTests: []string{"6"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	var nodes [3]domain.NodeInfo
	for i := 0; i < 3; i++ {
		nodes[i] = enrollSimNode(t, st, fmt.Sprintf("gnode-%d", i), &domain.NodeOperatorPolicy{
			Enabled:          true,
			MaxWorkers:       2,
			AllowedProviders: []string{"mock"},
		}, nil)
	}

	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "global cap 4"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 6)

	var leased []*nodeproto.WorkAssignment
	for i := 0; i < 6; i++ {
		nd := nodes[i%3]
		resp, err := eng.Cluster().PollWorkForNode(ctx, nd.ID, nodeproto.PollWorkRequest{
			ProtocolVersion: nodeproto.ProtocolVersion,
			NodeID:          nd.ID,
			RequestID:       fmt.Sprintf("p16-poll-%d", i),
			FreeSlots:       2,
		})
		if err != nil {
			t.Fatalf("poll %d err=%v", i, err)
		}
		if i < 4 {
			if !resp.WorkAvailable || resp.Assignment == nil {
				t.Fatalf("expected work %d within global cap 4, got %+v", i, resp)
			}
			leased = append(leased, resp.Assignment)
		} else {
			if resp.WorkAvailable || !strings.Contains(resp.Reason, "GLOBAL_WORKER_CAP_REACHED") {
				t.Fatalf("expected GLOBAL_WORKER_CAP_REACHED on poll %d, got %+v", i, resp)
			}
		}
	}

	// Complete 1 active assignment -> frees 1 global slot -> 5th child can now be leased.
	first := leased[0]
	nodeIdx := 0 // leased[0] ran on nodes[0]
	filePath := "pkg/" + strings.ToLower(first.PlanTaskID) + ".go"
	uploadAndSubmitRemoteWork(t, eng.Cluster(), nodes[nodeIdx].ID, first, makeNewFilePatch(filePath, "package pkg\n"), []string{filePath})

	pFree, err := eng.Cluster().PollWorkForNode(ctx, nodes[0].ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          nodes[0].ID,
		RequestID:       "p16-after-free",
		FreeSlots:       2,
	})
	if err != nil || !pFree.WorkAvailable || pFree.Assignment == nil {
		t.Fatalf("expected work after freeing global slot, got %+v err=%v", pFree, err)
	}
}

func TestP4_17_TargetNodePinningRoutesExclusivelyToTargetNode(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "P1", Title: "Pinned Task", OwnedFiles: []string{"pkg/pinned.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	nodeA := enrollSimNode(t, st, "pin-node-a", nil, nil)
	nodeB := enrollSimNode(t, st, "pin-node-b", nil, nil)

	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "pinning test",
		"p3_child_configs": map[string]any{
			"P1": map[string]any{"target_node_id": nodeB.ID},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	rA, err := eng.Cluster().PollWorkForNode(ctx, nodeA.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeA.ID, RequestID: "pin-a", FreeSlots: 2,
	})
	if err != nil || rA.WorkAvailable {
		t.Fatalf("nodeA unexpectedly polled pinned child: %+v err=%v", rA, err)
	}

	rB, err := eng.Cluster().PollWorkForNode(ctx, nodeB.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeB.ID, RequestID: "pin-b", FreeSlots: 2,
	})
	if err != nil || !rB.WorkAvailable || rB.Assignment == nil || rB.Assignment.PlanTaskID != "P1" {
		t.Fatalf("nodeB expected pinned P1, got %+v err=%v", rB, err)
	}
}

func TestP4_18_IncompatibleProviderAndWorkloadClassRejected(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "C1", Title: "CPU Mock Task", OwnedFiles: []string{"pkg/c1.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	wrongProv := enrollSimNode(t, st, "wrong-prov", &domain.NodeOperatorPolicy{
		Enabled: true, MaxWorkers: 2, AllowedProviders: []string{"codex"}, AllowedWorkloadClasses: []string{"cpu"},
	}, nil)
	wrongWL := enrollSimNode(t, st, "wrong-wl", &domain.NodeOperatorPolicy{
		Enabled: true, MaxWorkers: 2, AllowedProviders: []string{"mock"}, AllowedWorkloadClasses: []string{"io"},
	}, nil)
	matchNode := enrollSimNode(t, st, "match-node", &domain.NodeOperatorPolicy{
		Enabled: true, MaxWorkers: 2, AllowedProviders: []string{"mock"}, AllowedWorkloadClasses: []string{"cpu"},
	}, nil)

	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "provider/workload incompatibility",
		"p3_child_configs": map[string]any{
			"C1": map[string]any{"provider_id": "mock", "workload_class": "cpu"},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	if r1, err := eng.Cluster().PollWorkForNode(ctx, wrongProv.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: wrongProv.ID, RequestID: "incomp-1", FreeSlots: 2,
	}); err != nil || r1.WorkAvailable {
		t.Fatalf("wrongProv node should be rejected: %+v err=%v", r1, err)
	}
	if r2, err := eng.Cluster().PollWorkForNode(ctx, wrongWL.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: wrongWL.ID, RequestID: "incomp-2", FreeSlots: 2,
	}); err != nil || r2.WorkAvailable {
		t.Fatalf("wrongWL node should be rejected: %+v err=%v", r2, err)
	}
	r3, err := eng.Cluster().PollWorkForNode(ctx, matchNode.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: matchNode.ID, RequestID: "comp-3", FreeSlots: 2,
	})
	if err != nil || !r3.WorkAvailable || r3.Assignment == nil {
		t.Fatalf("compatible node should receive assignment, got %+v err=%v", r3, err)
	}
}

func TestP4_19_RequireAggregateLimitsSkipsUndelegatedNode(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "AGG1", Title: "Strict Aggregate Limits Task", OwnedFiles: []string{"pkg/agg.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, func(cfg *Config) {
		cfg.RequireAggregateLimits = true
	})
	ctx := context.Background()

	nodeNoAgg := enrollSimNode(t, st, "no-agg", nil, healthyTel("no-agg", false))
	nodeWithAgg := enrollSimNode(t, st, "with-agg", nil, healthyTel("with-agg", true))

	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "require aggregate limits fail-closed check",
		"p3_child_configs": map[string]any{
			"AGG1": map[string]any{"require_aggregate_limits": true},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	rNo, err := eng.Cluster().PollWorkForNode(ctx, nodeNoAgg.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeNoAgg.ID, RequestID: "agg-no", FreeSlots: 2,
	})
	if err != nil || rNo.WorkAvailable || !strings.Contains(rNo.Reason, "AGGREGATE_LIMITS_REQUIRED") {
		t.Fatalf("expected undelegated node skipped with AGGREGATE_LIMITS_REQUIRED, got %+v err=%v", rNo, err)
	}

	rYes, err := eng.Cluster().PollWorkForNode(ctx, nodeWithAgg.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeWithAgg.ID, RequestID: "agg-yes", FreeSlots: 2,
	})
	if err != nil || !rYes.WorkAvailable || rYes.Assignment == nil {
		t.Fatalf("expected delegated node to accept strict aggregate-limit child, got %+v err=%v", rYes, err)
	}
}

func TestP4_20_AllowNetworkTrueChildRejectedByClusterExecutionPolicy(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "NET1", Title: "Network Task", OwnedFiles: []string{"pkg/net.go"}, AcceptanceTests: []string{"1"}},
		{ID: "SAFE1", Title: "Offline Task", OwnedFiles: []string{"pkg/safe.go"}, AcceptanceTests: []string{"2"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "net-policy-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "network policy deny test",
		"p3_child_configs": map[string]any{
			"NET1":  map[string]any{"allow_network": true},
			"SAFE1": map[string]any{"allow_network": false},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	// Confirm NET1 is strictly rejected by ValidateNodeCompatibility execution policy.
	netChild := domain.ChildTask{
		ID:         "synthetic-net-check",
		PlanTaskID: "NET1",
		ProviderID: "mock",
		ExecutionPermissions: domain.ExecutionPermissions{
			AllowNetwork: true,
		},
	}
	if ok, reason := eng.Cluster().ValidateNodeCompatibility(node, netChild, 0, 0, 2); ok || !strings.Contains(reason, "network") {
		t.Fatalf("expected network-enabled child rejected by policy; ok=%v reason=%q", ok, reason)
	}

	// Only SAFE1 can be polled; subsequent poll gets no work (NET1 never dispatches).
	p1, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "net-p1", FreeSlots: 2,
	})
	if err != nil || !p1.WorkAvailable || p1.Assignment == nil || p1.Assignment.PlanTaskID != "SAFE1" || p1.Assignment.ExecutionPermissions.AllowNetwork {
		t.Fatalf("expected only SAFE1 with AllowNetwork=false, got %+v err=%v", p1, err)
	}
	p2, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "net-p2", FreeSlots: 1,
	})
	if err != nil || p2.WorkAvailable {
		t.Fatalf("expected NET1 blocked from dispatch, got %+v err=%v", p2, err)
	}
}

func TestP4_21_IdempotentPollRequestIDReplaysExistingAssignment(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "IDEM1", Title: "Idempotent Poll", OwnedFiles: []string{"pkg/idem.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "idem-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "idempotent poll"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	req := nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          node.ID,
		RequestID:       "same-poll-req-001",
		FreeSlots:       2,
	}
	r1, err := eng.Cluster().PollWorkForNode(ctx, node.ID, req)
	if err != nil || !r1.WorkAvailable || r1.Assignment == nil {
		t.Fatalf("first poll failed: %+v err=%v", r1, err)
	}
	r2, err := eng.Cluster().PollWorkForNode(ctx, node.ID, req)
	if err != nil || !r2.WorkAvailable || r2.Assignment == nil {
		t.Fatalf("idempotent retry poll failed: %+v err=%v", r2, err)
	}
	if r2.Assignment.AssignmentID != r1.Assignment.AssignmentID || r2.Assignment.LeaseToken != r1.Assignment.LeaseToken {
		t.Fatalf("expected identical assignment & lease token on idempotent retry; r1=%+v r2=%+v", r1.Assignment, r2.Assignment)
	}
	asgs, _ := st.ListNodeAssignments(ctx, node.ID, true, 10)
	if len(asgs) != 1 {
		t.Fatalf("expected exactly 1 assignment row in store, got %d", len(asgs))
	}
}

func TestP4_22_LeaseRenewalExtendsExpiryAndRejectsWrongNodeOrStaleToken(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "REN1", Title: "Renew Lease", OwnedFiles: []string{"pkg/ren.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, advance := setupRemoteOnlyP4Engine(t, plan, func(cfg *Config) {
		cfg.LeaseTTL = 10 * time.Second
		cfg.HeartbeatTimeout = 10 * time.Second
	})
	ctx := context.Background()

	nodeA := enrollSimNode(t, st, "ren-node-a", nil, nil)
	nodeB := enrollSimNode(t, st, "ren-node-b", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "lease renew"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r, err := eng.Cluster().PollWorkForNode(ctx, nodeA.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeA.ID, RequestID: "ren-poll", FreeSlots: 1,
	})
	if err != nil || !r.WorkAvailable {
		t.Fatalf("poll failed: %+v err=%v", r, err)
	}
	origExp := r.Assignment.LeaseExpiresAt

	advance(4 * time.Second)
	renewed, err := st.RenewNodeAssignmentLeaseFenced(ctx, r.Assignment.AssignmentID, nodeA.ID, r.Assignment.LeaseToken, 10*time.Second)
	if err != nil || !renewed.LeaseExpiresAt.After(origExp) {
		t.Fatalf("expected extended LeaseExpiresAt > %v, got %v err=%v", origExp, renewed.LeaseExpiresAt, err)
	}
	if _, err := st.RenewNodeAssignmentLeaseFenced(ctx, r.Assignment.AssignmentID, nodeB.ID, r.Assignment.LeaseToken, 10*time.Second); err == nil {
		t.Fatalf("expected renewal by wrong node to fail")
	}
	if _, err := st.RenewNodeAssignmentLeaseFenced(ctx, r.Assignment.AssignmentID, nodeA.ID, r.Assignment.LeaseToken+99, 10*time.Second); err == nil {
		t.Fatalf("expected renewal with wrong lease token to fail")
	}
}

func TestP4_23_HeartbeatTimeoutAndLeaseExpiryRequeuesChildForFailover(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "EXP1", Title: "Expiry Failover", OwnedFiles: []string{"pkg/exp.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, advance := setupRemoteOnlyP4Engine(t, plan, func(cfg *Config) {
		cfg.HeartbeatTimeout = 10 * time.Second
		cfg.LeaseTTL = 12 * time.Second
	})
	ctx := context.Background()

	nodeA := enrollSimNode(t, st, "exp-a", nil, nil)
	nodeB := enrollSimNode(t, st, "exp-b", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "expiry failover"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r1, err := eng.Cluster().PollWorkForNode(ctx, nodeA.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeA.ID, RequestID: "exp-poll-1", FreeSlots: 1,
	})
	if err != nil || !r1.WorkAvailable || r1.Assignment.AttemptNumber != 1 {
		t.Fatalf("expected attempt 1 on nodeA, got %+v err=%v", r1, err)
	}

	// Keep nodeB fresh via heartbeat while nodeA goes silent and expires past LeaseTTL (12s) and HeartbeatTimeout (10s).
	advance(15 * time.Second)
	if _, _, err := st.UpdateNodeHeartbeat(ctx, nodeB.ID, "online", nil, healthyTel("exp-b", false), 0); err != nil {
		t.Fatal(err)
	}
	if err := eng.Cluster().SweepLiveness(ctx); err != nil {
		t.Fatalf("SweepLiveness: %v", err)
	}

	deadA, _ := st.GetNode(ctx, nodeA.ID)
	asg1, _ := st.GetNodeAssignment(ctx, r1.Assignment.AssignmentID)
	if deadA.Status != string(domain.NodeStatusOffline) || asg1.State != domain.AssignmentExpired {
		t.Fatalf("expected nodeA offline and attempt 1 expired, got status=%s state=%s", deadA.Status, asg1.State)
	}

	// nodeB polls requeued child -> gets AttemptNumber=2 with strictly higher LeaseToken.
	r2, err := eng.Cluster().PollWorkForNode(ctx, nodeB.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeB.ID, RequestID: "exp-poll-2", FreeSlots: 1,
	})
	if err != nil || !r2.WorkAvailable || r2.Assignment == nil {
		t.Fatalf("expected attempt 2 dispatched to nodeB, got %+v err=%v", r2, err)
	}
	if r2.Assignment.AttemptNumber != 2 || r2.Assignment.LeaseToken <= r1.Assignment.LeaseToken {
		t.Fatalf("expected attempt=2 & strictly higher fence token; a1=%+v a2=%+v", r1.Assignment, r2.Assignment)
	}
}

func TestP4_24_StaleResultFromExpiredLeaseRejectedAfterFailover(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "STL1", Title: "Stale Fence Test", OwnedFiles: []string{"pkg/stl.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, advance := setupRemoteOnlyP4Engine(t, plan, func(cfg *Config) {
		cfg.HeartbeatTimeout = 10 * time.Second
		cfg.LeaseTTL = 10 * time.Second
	})
	ctx := context.Background()

	nodeA := enrollSimNode(t, st, "stl-a", nil, nil)
	nodeB := enrollSimNode(t, st, "stl-b", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "stale fence test"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r1, err := eng.Cluster().PollWorkForNode(ctx, nodeA.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeA.ID, RequestID: "stl-1", FreeSlots: 1,
	})
	if err != nil || !r1.WorkAvailable {
		t.Fatal(err)
	}

	advance(12 * time.Second)
	_, _, _ = st.UpdateNodeHeartbeat(ctx, nodeB.ID, "online", nil, healthyTel("stl-b", false), 0)
	_ = eng.Cluster().SweepLiveness(ctx)

	r2, err := eng.Cluster().PollWorkForNode(ctx, nodeB.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeB.ID, RequestID: "stl-2", FreeSlots: 1,
	})
	if err != nil || !r2.WorkAvailable {
		t.Fatalf("failover poll failed: %+v err=%v", r2, err)
	}

	// Late nodeA submission MUST fail with ErrStaleLease.
	stalePatch := makeNewFilePatch("pkg/stl.go", "package pkg\nfunc Stale() int { return -1 }\n")
	if _, err := eng.Cluster().AcceptRemoteResult(ctx, r1.Assignment.AssignmentID, nodeA.ID, buildValidResultReq(nodeA.ID, r1.Assignment, stalePatch, []string{"pkg/stl.go"})); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease for late attempt 1 result, got %v", err)
	}

	// Fresh nodeB submission completes cleanly.
	freshPatch := makeNewFilePatch("pkg/stl.go", "package pkg\nfunc Stale() int { return 100 }\n")
	uploadAndSubmitRemoteWork(t, eng.Cluster(), nodeB.ID, r2.Assignment, freshPatch, []string{"pkg/stl.go"})
	waitForStates(t, st, task.ID, 20*time.Second, domain.StateAwaitingApproval, domain.StateCompleted)
}

func TestP4_25_DuplicateResultSubmissionOnCompletedAssignmentRejected(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "DUP1", Title: "Duplicate Result Guard", OwnedFiles: []string{"pkg/dup.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "dup-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "duplicate guard"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r1, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "dup-poll", FreeSlots: 1,
	})
	if err != nil || !r1.WorkAvailable {
		t.Fatal(err)
	}

	patch := makeNewFilePatch("pkg/dup.go", "package pkg\nfunc Dup() int { return 1 }\n")
	sumHex := sha256HexBytes(patch)
	_, err = eng.Cluster().ReceiveArtifactChunk(ctx, r1.Assignment.AssignmentID, node.ID, r1.Assignment.LeaseToken, 0, true, sumHex, "patch", bytes.NewReader(patch))
	if err != nil {
		t.Fatal(err)
	}
	req := buildValidResultReq(node.ID, r1.Assignment, patch, []string{"pkg/dup.go"})
	if _, err := eng.Cluster().AcceptRemoteResult(ctx, r1.Assignment.AssignmentID, node.ID, req); err != nil {
		t.Fatalf("first result failed: %v", err)
	}
	if _, err := eng.Cluster().AcceptRemoteResult(ctx, r1.Assignment.AssignmentID, node.ID, req); err == nil {
		t.Fatalf("expected duplicate result submission after completion to fail")
	}
	q, _ := st.ListIntegrationQueue(ctx, task.ID)
	if len(q) != 1 {
		t.Fatalf("expected exactly 1 integration queue item (no duplicate), got %d", len(q))
	}
}

func TestP4_26_ControlPlaneRestartPreservesUnexpiredRemoteAssignment(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "REC1", Title: "CP Restart Preservation", OwnedFiles: []string{"pkg/rec.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, func(cfg *Config) {
		cfg.HeartbeatTimeout = 20 * time.Second
		cfg.LeaseTTL = 20 * time.Second
	})
	ctx := context.Background()

	node := enrollSimNode(t, st, "rec-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "cp restart survival"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r1, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "rec-poll", FreeSlots: 1,
	})
	if err != nil || !r1.WorkAvailable {
		t.Fatal(err)
	}

	// Simulate CP crash/restart recovery call directly on SQLiteStore.
	if _, err := st.RecoverInFlightTasks(ctx, "node-local:"); err != nil {
		t.Fatalf("RecoverInFlightTasks: %v", err)
	}
	asgAfter, err := st.GetNodeAssignment(ctx, r1.Assignment.AssignmentID)
	if err != nil || !domain.IsAssignmentActive(asgAfter.State) {
		t.Fatalf("expected unexpired remote assignment preserved active across CP restart, got %+v err=%v", asgAfter, err)
	}

	patch := makeNewFilePatch("pkg/rec.go", "package pkg\nfunc Recovered() int { return 9 }\n")
	uploadAndSubmitRemoteWork(t, eng.Cluster(), node.ID, r1.Assignment, patch, []string{"pkg/rec.go"})
	waitForStates(t, st, task.ID, 20*time.Second, domain.StateAwaitingApproval, domain.StateCompleted)
}

func TestP4_27_NodeDrainStopsNewWorkWhileAllowingInFlightCompletionAndResume(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "D1", Title: "In-flight Before Drain", OwnedFiles: []string{"pkg/d1.go"}, AcceptanceTests: []string{"1"}},
		{ID: "D2", Title: "Queued During Drain", OwnedFiles: []string{"pkg/d2.go"}, AcceptanceTests: []string{"2"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "drain-node", &domain.NodeOperatorPolicy{
		Enabled: true, MaxWorkers: 2, AllowedProviders: []string{"mock"},
	}, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "drain and resume"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 2)

	r1, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "dr-1", FreeSlots: 2,
	})
	if err != nil || !r1.WorkAvailable {
		t.Fatal(err)
	}

	// Drain node: no new assignments allowed, but r1 can still complete.
	if _, err := st.SetNodeStatus(ctx, node.ID, domain.NodeStatusDraining, "maintenance", "op"); err != nil {
		t.Fatal(err)
	}
	rBlocked, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "dr-2", FreeSlots: 1,
	})
	if err != nil || rBlocked.WorkAvailable {
		t.Fatalf("expected draining node rejected for new work, got %+v err=%v", rBlocked, err)
	}

	f1 := "pkg/" + strings.ToLower(r1.Assignment.PlanTaskID) + ".go"
	uploadAndSubmitRemoteWork(t, eng.Cluster(), node.ID, r1.Assignment, makeNewFilePatch(f1, "package pkg\n"), []string{f1})

	// Resume node: remaining child D1/D2 now dispatches cleanly.
	if _, err := st.SetNodeStatus(ctx, node.ID, domain.NodeStatusOnline, "", "op"); err != nil {
		t.Fatal(err)
	}
	rResumed, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "dr-3", FreeSlots: 2,
	})
	if err != nil || !rResumed.WorkAvailable || rResumed.Assignment == nil {
		t.Fatalf("expected resumed node to poll remaining child, got %+v err=%v", rResumed, err)
	}
	f2 := "pkg/" + strings.ToLower(rResumed.Assignment.PlanTaskID) + ".go"
	uploadAndSubmitRemoteWork(t, eng.Cluster(), node.ID, rResumed.Assignment, makeNewFilePatch(f2, "package pkg\n"), []string{f2})
	waitForStates(t, st, task.ID, 20*time.Second, domain.StateAwaitingApproval, domain.StateCompleted)
}

func TestP4_28_QuarantineAndRevokeBlockSchedulingAndMarkCancelRequested(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "Q1", Title: "Quarantine Target", OwnedFiles: []string{"pkg/q1.go"}, AcceptanceTests: []string{"1"}},
		{ID: "Q2", Title: "Revoke Target", OwnedFiles: []string{"pkg/q2.go"}, AcceptanceTests: []string{"2"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	nQ := enrollSimNode(t, st, "q-node", nil, nil)
	nR := enrollSimNode(t, st, "r-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "quarantine and revoke",
		"p3_child_configs": map[string]any{
			"Q1": map[string]any{"target_node_id": nQ.ID},
			"Q2": map[string]any{"target_node_id": nR.ID},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 2)

	rQ, err := eng.Cluster().PollWorkForNode(ctx, nQ.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nQ.ID, RequestID: "qr-1", FreeSlots: 1,
	})
	if err != nil || !rQ.WorkAvailable {
		t.Fatal(err)
	}
	rR, err := eng.Cluster().PollWorkForNode(ctx, nR.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nR.ID, RequestID: "qr-2", FreeSlots: 1,
	})
	if err != nil || !rR.WorkAvailable {
		t.Fatal(err)
	}

	if _, err := st.SetNodeStatus(ctx, nQ.ID, domain.NodeStatusQuarantined, "suspect", "secop"); err != nil {
		t.Fatal(err)
	}
	_ = st.MarkAssignmentCancelRequested(ctx, rQ.Assignment.AssignmentID, "quarantined")
	asgQ, _ := st.GetNodeAssignment(ctx, rQ.Assignment.AssignmentID)
	if !asgQ.CancelRequested {
		t.Fatalf("expected CancelRequested=true after quarantine mark")
	}
	if pQ, err := eng.Cluster().PollWorkForNode(ctx, nQ.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nQ.ID, RequestID: "qr-3", FreeSlots: 1,
	}); err != nil || pQ.WorkAvailable {
		t.Fatalf("expected quarantined node blocked from polling, got %+v err=%v", pQ, err)
	}

	if _, err := st.RevokeNode(ctx, nR.ID, "compromised", "secop"); err != nil {
		t.Fatal(err)
	}
	asgR, _ := st.GetNodeAssignment(ctx, rR.Assignment.AssignmentID)
	if asgR.State != domain.AssignmentCancelled && !asgR.CancelRequested {
		t.Fatalf("expected revoked node active assignment cancelled or cancel-requested, got %+v", asgR)
	}
	if _, err := st.AuthenticateNode(ctx, nR.ID, "anything"); err == nil {
		t.Fatalf("expected revoked node authentication failure")
	}
}

func TestP4_29_TamperedArtifactHashOrManifestMismatchRejectedAtControlPlane(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "TAMP1", Title: "Tamper Guard", OwnedFiles: []string{"pkg/tamp.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "tamper-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "tamper guard"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "tamp-poll", FreeSlots: 1,
	})
	if err != nil || !r.WorkAvailable {
		t.Fatal(err)
	}

	patch := makeNewFilePatch("pkg/tamp.go", "package pkg\nfunc Tamp() int { return 1 }\n")
	sumHex := sha256HexBytes(patch)
	_, err = eng.Cluster().ReceiveArtifactChunk(ctx, r.Assignment.AssignmentID, node.ID, r.Assignment.LeaseToken, 0, true, sumHex, "patch", bytes.NewReader(patch))
	if err != nil {
		t.Fatal(err)
	}

	// (a) Wrong ArtifactHash relative to uploaded file.
	badArt := buildValidResultReq(node.ID, r.Assignment, patch, []string{"pkg/tamp.go"})
	badArt.ArtifactHash = strings.Repeat("a", 64)
	badArt.Manifest.ArtifactHash = strings.Repeat("a", 64)
	if _, err := eng.Cluster().AcceptRemoteResult(ctx, r.Assignment.AssignmentID, node.ID, badArt); !errors.Is(err, store.ErrInvalidArtifact) {
		t.Fatalf("expected ErrInvalidArtifact for mismatched artifact_hash, got %v", err)
	}

	// (b) Manifest DiffHash mismatch relative to request DiffHash.
	badMan := buildValidResultReq(node.ID, r.Assignment, patch, []string{"pkg/tamp.go"})
	badMan.Manifest.DiffHash = strings.Repeat("b", 64)
	if _, err := eng.Cluster().AcceptRemoteResult(ctx, r.Assignment.AssignmentID, node.ID, badMan); !errors.Is(err, store.ErrInvalidArtifact) {
		t.Fatalf("expected ErrInvalidArtifact for manifest diff_hash mismatch, got %v", err)
	}
}

func TestP4_30_PatchOutOfScopeAndReadOnlyChildMutationRejectedAtControlPlane(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "SC1", Title: "Scoped Child", OwnedFiles: []string{"pkg/allowed.go"}, AcceptanceTests: []string{"1"}},
		{ID: "RO1", Title: "ReadOnly Child", OwnedFiles: []string{"pkg/ro.go"}, AcceptanceTests: []string{"2"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "scope-node", &domain.NodeOperatorPolicy{
		Enabled: true, MaxWorkers: 2, AllowedProviders: []string{"mock"},
	}, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "scope & read-only enforcement",
		"p3_child_configs": map[string]any{
			"RO1": map[string]any{"read_only": true},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 2)

	for i := 0; i < 2; i++ {
		r, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
			ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: fmt.Sprintf("sc-%d", i), FreeSlots: 2,
		})
		if err != nil || !r.WorkAvailable {
			t.Fatalf("poll %d failed: %+v err=%v", i, r, err)
		}
		var badPatch []byte
		var files []string
		if r.Assignment.PlanTaskID == "SC1" {
			badPatch = makeNewFilePatch("pkg/forbidden_outside.go", "package pkg\nfunc Bad() {}\n")
			files = []string{"pkg/forbidden_outside.go"}
		} else {
			badPatch = makeNewFilePatch("pkg/ro.go", "package pkg\nfunc Mutated() {}\n")
			files = []string{"pkg/ro.go"}
		}
		sumHex := sha256HexBytes(badPatch)
		if _, err := eng.Cluster().ReceiveArtifactChunk(ctx, r.Assignment.AssignmentID, node.ID, r.Assignment.LeaseToken, 0, true, sumHex, "patch", bytes.NewReader(badPatch)); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Cluster().AcceptRemoteResult(ctx, r.Assignment.AssignmentID, node.ID, buildValidResultReq(node.ID, r.Assignment, badPatch, files)); !errors.Is(err, store.ErrUnauthorizedScope) {
			t.Fatalf("expected ErrUnauthorizedScope for %s, got %v", r.Assignment.PlanTaskID, err)
		}
	}
}

func TestP4_31_ResumableChunkedArtifactUploadAndOffsetValidation(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "UP1", Title: "Chunked Upload", OwnedFiles: []string{"pkg/up.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "chunk-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "chunk upload"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "chunk-poll", FreeSlots: 1,
	})
	if err != nil || !r.WorkAvailable {
		t.Fatal(err)
	}

	fullPatch := makeNewFilePatch("pkg/up.go", "package pkg\n\nfunc UploadedChunked() int { return 42 }\n")
	sumHex := sha256HexBytes(fullPatch)
	split := len(fullPatch) / 2

	u1, err := eng.Cluster().ReceiveArtifactChunk(ctx, r.Assignment.AssignmentID, node.ID, r.Assignment.LeaseToken, 0, false, "", "patch", bytes.NewReader(fullPatch[:split]))
	if err != nil || u1.ReceivedBytes != int64(split) || u1.Finalized {
		t.Fatalf("chunk 1 failed: %+v err=%v", u1, err)
	}

	// Wrong offset MUST fail cleanly without losing chunk 1 progress.
	if _, err := eng.Cluster().ReceiveArtifactChunk(ctx, r.Assignment.AssignmentID, node.ID, r.Assignment.LeaseToken, 999, true, sumHex, "patch", bytes.NewReader(fullPatch[split:])); err == nil {
		t.Fatalf("expected offset mismatch error on wrong resume offset")
	}

	u2, err := eng.Cluster().ReceiveArtifactChunk(ctx, r.Assignment.AssignmentID, node.ID, r.Assignment.LeaseToken, int64(split), true, sumHex, "patch", bytes.NewReader(fullPatch[split:]))
	if err != nil || !u2.Finalized || u2.ArtifactHash != sumHex || u2.ReceivedBytes != int64(len(fullPatch)) {
		t.Fatalf("chunk 2 resume finalize failed: %+v err=%v", u2, err)
	}

	if _, err := eng.Cluster().AcceptRemoteResult(ctx, r.Assignment.AssignmentID, node.ID, buildValidResultReq(node.ID, r.Assignment, fullPatch, []string{"pkg/up.go"})); err != nil {
		t.Fatalf("AcceptRemoteResult after chunked upload failed: %v", err)
	}
	waitForStates(t, st, task.ID, 20*time.Second, domain.StateAwaitingApproval, domain.StateCompleted)
}

func TestP4_32_PrivateCandidateBundleNeverModifiesUserRepo(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "BND1", Title: "Bundle Check", OwnedFiles: []string{"pkg/bnd.go"}, AcceptanceTests: []string{"1"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	node := enrollSimNode(t, st, "bnd-node", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{"summary": "private bundle"}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	r, err := eng.Cluster().PollWorkForNode(ctx, node.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: node.ID, RequestID: "bnd-poll", FreeSlots: 1,
	})
	if err != nil || !r.WorkAvailable {
		t.Fatal(err)
	}

	bundlePath, _, err := eng.Cluster().OpenSourceBundleForNode(ctx, r.Assignment.AssignmentID, node.ID, r.Assignment.LeaseToken)
	if err != nil {
		t.Fatalf("OpenSourceBundleForNode: %v", err)
	}
	if _, err := os.Stat(bundlePath); err != nil {
		t.Fatalf("expected bundle file at %s: %v", bundlePath, err)
	}
	if out, err := exec.Command("git", "bundle", "verify", bundlePath).CombinedOutput(); err != nil {
		// Standalone bundle verify without repo prints heads/requires; clone test validates full readability.
		cloneDir := filepath.Join(t.TempDir(), "clone")
		if cOut, cErr := exec.Command("git", "clone", bundlePath, cloneDir).CombinedOutput(); cErr != nil {
			t.Fatalf("git clone bundle failed (%v / %v): verify=%s clone=%s", err, cErr, string(out), string(cOut))
		}
	}

	stOut, stErr := exec.Command("git", "-C", proj.RepoPath, "status", "--porcelain").CombinedOutput()
	if stErr != nil || strings.TrimSpace(string(stOut)) != "" {
		t.Fatalf("expected user repo clean during bundle creation, got err=%v out=%q", stErr, string(stOut))
	}
}

func TestP4_33_CrossNodeDependencyLineageIntegratesParentBeforeDownstreamBundle(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Upstream Package", OwnedFiles: []string{"pkg/up.go"}, AcceptanceTests: []string{"1"}},
		{ID: "T2", Title: "Downstream Consumer", OwnedFiles: []string{"pkg/down.go", "pkg/down_test.go"}, DependsOn: []string{"T1"}, AcceptanceTests: []string{"TestDown"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	nodeA := enrollSimNode(t, st, "lin-a", nil, nil)
	nodeB := enrollSimNode(t, st, "lin-b", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "cross-node dependency lineage",
		"p3_child_configs": map[string]any{
			"T1": map[string]any{"target_node_id": nodeA.ID},
			"T2": map[string]any{"target_node_id": nodeB.ID},
		},
	}, false)
	waitForReadyRemoteChildren(t, st, task.ID, 1)

	// nodeB cannot poll T2 before T1 completes & integrates.
	rEarly, err := eng.Cluster().PollWorkForNode(ctx, nodeB.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeB.ID, RequestID: "lin-early", FreeSlots: 1,
	})
	if err != nil || rEarly.WorkAvailable {
		t.Fatalf("downstream T2 dispatched before upstream T1 completion: %+v err=%v", rEarly, err)
	}

	// nodeA polls and completes T1.
	r1, err := eng.Cluster().PollWorkForNode(ctx, nodeA.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeA.ID, RequestID: "lin-t1", FreeSlots: 1,
	})
	if err != nil || !r1.WorkAvailable || r1.Assignment.PlanTaskID != "T1" {
		t.Fatalf("expected T1 on nodeA, got %+v err=%v", r1, err)
	}
	p1 := makeNewFilePatch("pkg/up.go", "package pkg\n\nfunc UpstreamVal() int { return 21 }\n")
	uploadAndSubmitRemoteWork(t, eng.Cluster(), nodeA.ID, r1.Assignment, p1, []string{"pkg/up.go"})

	// Wait for Integrator to integrate T1 and promote T2 to READY.
	ready2 := waitForReadyRemoteChildren(t, st, task.ID, 1)
	var foundT2 bool
	for _, ch := range ready2 {
		if ch.PlanTaskID == "T2" {
			foundT2 = true
		}
	}
	if !foundT2 {
		t.Fatalf("expected T2 promoted after T1 integration, got %+v", ready2)
	}

	// nodeB polls T2 -> receives non-empty DependencyCandidateHash & source bundle containing pkg/up.go!
	r2, err := eng.Cluster().PollWorkForNode(ctx, nodeB.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeB.ID, RequestID: "lin-t2", FreeSlots: 1,
	})
	if err != nil || !r2.WorkAvailable || r2.Assignment.PlanTaskID != "T2" {
		t.Fatalf("expected T2 on nodeB, got %+v err=%v", r2, err)
	}
	if r2.Assignment.DependencyCandidateHash == "" || len(r2.Assignment.DependencyLineage) == 0 {
		t.Fatalf("expected non-empty DependencyCandidateHash & DependencyLineage on T2, got %+v", r2.Assignment)
	}

	bundlePath, _, err := eng.Cluster().OpenSourceBundleForNode(ctx, r2.Assignment.AssignmentID, nodeB.ID, r2.Assignment.LeaseToken)
	if err != nil {
		t.Fatal(err)
	}
	cloneDir := filepath.Join(t.TempDir(), "t2-src")
	for _, args := range [][]string{
		{"git", "init", cloneDir},
		{"git", "-C", cloneDir, "fetch", bundlePath, "+refs/*:refs/bundle/*"},
		{"git", "-C", cloneDir, "checkout", "-f", r2.Assignment.DependencyCandidateHash},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("unpack T2 bundle %v failed: %v (%s)", args, err, string(out))
		}
	}
	if _, err := os.Stat(filepath.Join(cloneDir, "pkg", "up.go")); err != nil {
		t.Fatalf("expected T1 file pkg/up.go inside T2 source bundle clone: %v", err)
	}

	p2 := append(
		makeNewFilePatch("pkg/down.go", "package pkg\n\nfunc DownstreamVal() int { return UpstreamVal() * 2 }\n"),
		makeNewFilePatch("pkg/down_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestDown(t *testing.T) {\n\tif DownstreamVal() != 42 { t.Fatal(\"fail\") }\n}\n")...,
	)
	uploadAndSubmitRemoteWork(t, eng.Cluster(), nodeB.ID, r2.Assignment, p2, []string{"pkg/down.go", "pkg/down_test.go"})
	waitForStates(t, st, task.ID, 20*time.Second, domain.StateAwaitingApproval, domain.StateCompleted)
}

func TestP4_34_EndToEndRemoteExecutionWithBoundApprovalAndCleanUserRepo(t *testing.T) {
	plan := []debate.ProposedPlanTask{
		{ID: "R1", Title: "Root Remote", OwnedFiles: []string{"pkg/r1.go"}, AcceptanceTests: []string{"1"}},
		{ID: "R2", Title: "Leaf Remote", OwnedFiles: []string{"pkg/r2.go", "pkg/r2_test.go"}, DependsOn: []string{"R1"}, AcceptanceTests: []string{"TestRemoteE2E"}},
	}
	st, eng, proj, _ := setupRemoteOnlyP4Engine(t, plan, nil)
	ctx := context.Background()

	nodeA := enrollSimNode(t, st, "e2e-a", nil, nil)
	nodeB := enrollSimNode(t, st, "e2e-b", nil, nil)
	task := submitRemoteParentTask(t, st, eng, proj, map[string]any{
		"summary": "end-to-end bound approval check",
		"p3_child_configs": map[string]any{
			"R1": map[string]any{"target_node_id": nodeA.ID},
			"R2": map[string]any{"target_node_id": nodeB.ID},
		},
	}, true)

	// R1 executes on nodeA.
	waitForReadyRemoteChildren(t, st, task.ID, 1)
	r1, err := eng.Cluster().PollWorkForNode(ctx, nodeA.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeA.ID, RequestID: "e2e-1", FreeSlots: 1,
	})
	if err != nil || !r1.WorkAvailable {
		t.Fatal(err)
	}
	uploadAndSubmitRemoteWork(t, eng.Cluster(), nodeA.ID, r1.Assignment, makeNewFilePatch("pkg/r1.go", "package pkg\n\nfunc R1() int { return 5 }\n"), []string{"pkg/r1.go"})

	// R2 executes on nodeB after R1 integrates.
	waitForReadyRemoteChildren(t, st, task.ID, 1)
	r2, err := eng.Cluster().PollWorkForNode(ctx, nodeB.ID, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion, NodeID: nodeB.ID, RequestID: "e2e-2", FreeSlots: 1,
	})
	if err != nil || !r2.WorkAvailable {
		t.Fatal(err)
	}
	p2 := append(
		makeNewFilePatch("pkg/r2.go", "package pkg\n\nfunc R2() int { return R1() + 7 }\n"),
		makeNewFilePatch("pkg/r2_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestRemoteE2E(t *testing.T) {\n\tif R2() != 12 { t.Fatal(\"fail\") }\n}\n")...,
	)
	uploadAndSubmitRemoteWork(t, eng.Cluster(), nodeB.ID, r2.Assignment, p2, []string{"pkg/r2.go", "pkg/r2_test.go"})

	awaiting := waitForStates(t, st, task.ID, 25*time.Second, domain.StateAwaitingApproval)

	// User repo remains clean prior to approval.
	gitSt, gitErr := exec.Command("git", "-C", proj.RepoPath, "status", "--porcelain").CombinedOutput()
	if gitErr != nil || strings.TrimSpace(string(gitSt)) != "" {
		t.Fatalf("expected clean user repo while awaiting approval, got err=%v out=%q", gitErr, string(gitSt))
	}

	evList, err := st.ListEvidence(ctx, task.ID)
	if err != nil || len(evList) == 0 {
		t.Fatalf("expected verification evidence, got %+v err=%v", evList, err)
	}
	var artHash string
	for _, ev := range evList {
		if ev.Step == "verify" && ev.ArtifactHash != "" {
			artHash = ev.ArtifactHash
		}
	}
	if artHash == "" {
		t.Fatalf("missing verify artifact hash in %+v", evList)
	}

	if _, err := eng.ApproveTaskBound(ctx, awaiting.ID, strings.Repeat("0", 40), artHash, "op", "bad commit"); !errors.Is(err, store.ErrApprovalMismatch) {
		t.Fatalf("expected ErrApprovalMismatch for wrong baseline commit, got %v", err)
	}
	if _, err := eng.ApproveTaskBound(ctx, awaiting.ID, awaiting.BaselineCommit, strings.Repeat("1", 64), "op", "bad art"); !errors.Is(err, store.ErrApprovalMismatch) {
		t.Fatalf("expected ErrApprovalMismatch for wrong artifact hash, got %v", err)
	}
	done, err := eng.ApproveTaskBound(ctx, awaiting.ID, awaiting.BaselineCommit, artHash, "op", "exact P4 bound approval")
	if err != nil || done.State != domain.StateCompleted {
		t.Fatalf("expected COMPLETED after exact bound approval, got %+v err=%v", done, err)
	}
}
