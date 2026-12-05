package controlplane

import (
	"context"
	"encoding/json"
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
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/policy"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

type staticSysResources struct {
	mu   sync.Mutex
	snap SystemSnapshot
}

func newStaticSysResources(snap SystemSnapshot) *staticSysResources {
	return &staticSysResources{snap: snap}
}

func (s *staticSysResources) Sample() SystemSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.snap
	out.CapturedAt = time.Now().UTC()
	return out
}

func (s *staticSysResources) Update(fn func(*SystemSnapshot)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.snap)
}

func defaultHealthySysSnapshot(cpus int, totalRAMMB, availRAMMB uint64) SystemSnapshot {
	return SystemSnapshot{
		CPUCores:      cpus,
		TotalRAMBytes: totalRAMMB * 1024 * 1024,
		AvailRAMBytes: availRAMMB * 1024 * 1024,
		SampleNote:    "deterministic test snapshot",
	}
}

// p3PlanMockProvider wraps MockIntelligenceProvider to inject a caller-supplied DAG of
// ProposedPlanTask items during P2 Sublead phases while recording exact child worker execution concurrency/order.
type p3PlanMockProvider struct {
	id         string
	inner      *provider.MockIntelligenceProvider
	planTasks  []debate.ProposedPlanTask
	mu         sync.Mutex
	curActive  int
	peakActive int
	startOrder []string
	subCalls   int
	workCalls  int
	workHook   func(ctx context.Context, input provider.TurnInput) (*provider.TurnOutput, error)
}

func newP3PlanMockProvider(id string, planTasks []debate.ProposedPlanTask) *p3PlanMockProvider {
	return &p3PlanMockProvider{
		id:        id,
		inner:     provider.NewNamedMockProvider(id),
		planTasks: planTasks,
	}
}

func (p *p3PlanMockProvider) ID() string { return p.id }

func (p *p3PlanMockProvider) Probe(ctx context.Context) provider.CapabilityStatus {
	return p.inner.Probe(ctx)
}

func (p *p3PlanMockProvider) ExecuteTurn(ctx context.Context, input provider.TurnInput) (*provider.TurnOutput, error) {
	if input.Phase == "sublead_analysis" || input.Phase == "sublead_debate" {
		p.mu.Lock()
		p.subCalls++
		p.mu.Unlock()
		out, err := p.inner.ExecuteTurn(ctx, input)
		if err != nil || len(p.planTasks) == 0 {
			return out, err
		}
		var hyp debate.EngineeringHypothesis
		if uErr := json.Unmarshal([]byte(out.StructuredJSON), &hyp); uErr == nil && hyp.ProposedPlan != nil {
			hyp.ProposedPlan.Tasks = append([]debate.ProposedPlanTask{}, p.planTasks...)
			if len(hyp.ProposedPlan.Tasks) > 0 && len(hyp.ProposedPlan.Tasks[0].AcceptanceTests) > 0 {
				hyp.ProposedPlan.RegressionRequirements = []string{hyp.ProposedPlan.Tasks[0].AcceptanceTests[0]}
			}
			b, _ := json.Marshal(hyp)
			out.StructuredJSON = string(b)
		}
		return out, nil
	}

	p.mu.Lock()
	p.workCalls++
	p.curActive++
	if p.curActive > p.peakActive {
		p.peakActive = p.curActive
	}
	if input.PlanTaskID != "" {
		p.startOrder = append(p.startOrder, input.PlanTaskID)
	}
	hook := p.workHook
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.curActive--
		p.mu.Unlock()
	}()

	if hook != nil {
		return hook(ctx, input)
	}
	return p.inner.ExecuteTurn(ctx, input)
}

func (p *p3PlanMockProvider) stats() (subCalls, workCalls, peakActive int, startOrder []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subCalls, p.workCalls, p.peakActive, append([]string{}, p.startOrder...)
}

func setupP3Engine(t *testing.T, cfgFn func(*Config), provs ...provider.IntelligenceProvider) (*store.SQLiteStore, *Engine, domain.Project, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	compute := provider.NewLocalComputeProvider("node-p3-test", dataDir)
	if len(provs) == 0 {
		provs = []provider.IntelligenceProvider{provider.NewMockIntelligenceProvider()}
	}
	cfg := Config{
		DataDir:          dataDir,
		NodeID:           "node-p3-test",
		NodeRole:         domain.NodeRoleControlPlane,
		MaxWorkers:       4,
		RequestedWorkers: 4,
		LeaseTTL:         10 * time.Second,
		PollInterval:     20 * time.Millisecond,
	}
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	eng, err := NewEngine(cfg, st, compute, provs)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := eng.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		eng.Stop()
	})

	repoDir := setupSampleGoRepo(t)
	proj, err := st.CreateProject(ctx, domain.Project{
		Name:            "p3-proj-" + filepath.Base(dataDir),
		RepoPath:        repoDir,
		DefaultBranch:   "main",
		VerifyCommand:   "go test ./...",
		RequireApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, eng, proj, dataDir
}

func mustSpecJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func waitForStates(t *testing.T, st *store.SQLiteStore, taskID string, timeout time.Duration, targets ...domain.TaskState) domain.Task {
	t.Helper()
	want := make(map[domain.TaskState]bool, len(targets))
	for _, s := range targets {
		want[s] = true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		tk, err := st.GetTask(context.Background(), taskID)
		if err == nil {
			if want[tk.State] {
				return tk
			}
			if domain.IsTerminal(tk.State) && !want[tk.State] {
				t.Fatalf("task %s entered terminal state %s unexpectedly (want %v, mast=%s err=%s)", taskID, tk.State, targets, tk.MASTFailureCode, tk.ErrorMessage)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	tk, _ := st.GetTask(context.Background(), taskID)
	t.Fatalf("timed out waiting for task %s to reach %v (current=%s, err=%s)", taskID, targets, tk.State, tk.ErrorMessage)
	return domain.Task{}
}

// Scenario 1: P3 DAG materialization from validated SynthesizedEngineeringPlan & idempotency.
func TestP3_01_ChildGraphMaterializationAndIdempotency(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Setup base file", OwnedFiles: []string{"base.txt"}, AcceptanceTests: []string{"base exists"}},
		{ID: "T2", Title: "Implement alpha", OwnedFiles: []string{"alpha.txt"}, DependsOn: []string{"T1"}, AcceptanceTests: []string{"alpha exists"}},
		{ID: "T3", Title: "Implement beta", OwnedFiles: []string{"beta.txt"}, DependsOn: []string{"T1"}, AcceptanceTests: []string{"beta exists"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Materialize 3-child DAG",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, provider.MockSpec{Summary: "3 child DAG"}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	children, err := st.ListChildTasks(ctx, task.ID, 1)
	if err != nil || len(children) != 3 {
		t.Fatalf("expected 3 materialized children, got len=%d err=%v", len(children), err)
	}
	for _, c := range children {
		if c.ApprovedPlanHash != awaiting.SynthesizedPlanHash || c.ApprovedPlanHash == "" {
			t.Fatalf("child %s missing approved plan hash binding: got %q want %q", c.PlanTaskID, c.ApprovedPlanHash, awaiting.SynthesizedPlanHash)
		}
		if c.State != domain.ChildCompleted {
			t.Fatalf("expected child %s COMPLETED, got %s", c.PlanTaskID, c.State)
		}
	}

	// Re-materializing same (parentTaskID, parentAttempt) from plan specs must be idempotent without duplicates.
	rematSpecs := []domain.ChildTask{
		{PlanTaskID: "T1", Title: "Setup base file", ApprovedPlanHash: awaiting.SynthesizedPlanHash, BaselineCommit: awaiting.BaselineCommit, AuthorizedScope: []string{"base.txt"}},
		{PlanTaskID: "T2", Title: "Implement alpha", ApprovedPlanHash: awaiting.SynthesizedPlanHash, BaselineCommit: awaiting.BaselineCommit, Dependencies: []string{"T1"}, AuthorizedScope: []string{"alpha.txt"}},
		{PlanTaskID: "T3", Title: "Implement beta", ApprovedPlanHash: awaiting.SynthesizedPlanHash, BaselineCommit: awaiting.BaselineCommit, Dependencies: []string{"T1"}, AuthorizedScope: []string{"beta.txt"}},
	}
	again, err := st.MaterializeChildGraph(ctx, task.ID, 1, rematSpecs)
	if err != nil || len(again) != 3 {
		t.Fatalf("expected idempotent re-materialization returning 3 rows, got len=%d err=%v", len(again), err)
	}
	if again[0].ID != children[0].ID || again[1].ID != children[1].ID || again[2].ID != children[2].ID {
		t.Fatalf("expected existing child IDs preserved across idempotent call")
	}
}

// Scenario 2: Parallel execution of independent children bounded within RequestedConcurrency <= 4.
func TestP3_02_ParallelExecutionWithinCap(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Parallel 1", OwnedFiles: []string{"p1.txt"}, AcceptanceTests: []string{"p1 exists"}},
		{ID: "T2", Title: "Parallel 2", OwnedFiles: []string{"p2.txt"}, AcceptanceTests: []string{"p2 exists"}},
		{ID: "T3", Title: "Parallel 3", OwnedFiles: []string{"p3.txt"}, AcceptanceTests: []string{"p3 exists"}},
		{ID: "T4", Title: "Parallel 4", OwnedFiles: []string{"p4.txt"}, AcceptanceTests: []string{"p4 exists"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 4
		c.MaxWorkers = 4
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := map[string]any{
		"summary": "4 parallel IO children",
		"p3_default_resources": map[string]any{
			"workload_class": "io",
			"memory_mb":      256,
		},
		"child_specs": map[string]any{
			"T1": provider.MockChildSpec{DelayMs: 250},
			"T2": provider.MockChildSpec{DelayMs: 250},
			"T3": provider.MockChildSpec{DelayMs: 250},
			"T4": provider.MockChildSpec{DelayMs: 250},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "4 parallel children",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	_, workCalls, peakActive, _ := prov.stats()
	if workCalls != 4 {
		t.Fatalf("expected 4 worker executions, got %d", workCalls)
	}
	if peakActive < 2 || peakActive > 4 {
		t.Fatalf("expected parallel execution within [2..4], got peakActive=%d", peakActive)
	}
	tel, err := st.GetLatestP3Telemetry(ctx, task.ID)
	if err != nil || tel.PeakConcurrentWorkers < 2 || tel.PeakConcurrentWorkers > 4 {
		t.Fatalf("expected recorded telemetry PeakConcurrentWorkers in [2..4], got %+v err=%v", tel, err)
	}
}

// Scenario 3: Sequential dependency ordering (A -> B -> C).
func TestP3_03_SequentialDependencyOrdering(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "A", Title: "Step A", OwnedFiles: []string{"step_a.txt"}, AcceptanceTests: []string{"a ready"}},
		{ID: "B", Title: "Step B", OwnedFiles: []string{"step_b.txt"}, DependsOn: []string{"A"}, AcceptanceTests: []string{"b ready"}},
		{ID: "C", Title: "Step C", OwnedFiles: []string{"step_c.txt"}, DependsOn: []string{"B"}, AcceptanceTests: []string{"c ready"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := provider.MockSpec{
		Summary: "A -> B -> C chain",
		ChildSpecs: map[string]provider.MockChildSpec{
			"A": {Files: []provider.MockFileEdit{{Path: "step_a.txt", Content: "from-A\n"}}},
			"B": {
				RequireFilesPresent:    []string{"step_a.txt"},
				RequireContentContains: map[string]string{"step_a.txt": "from-A"},
				Files:                  []provider.MockFileEdit{{Path: "step_b.txt", Content: "from-B\n"}},
			},
			"C": {
				RequireFilesPresent:    []string{"step_a.txt", "step_b.txt"},
				RequireContentContains: map[string]string{"step_b.txt": "from-B"},
				Files:                  []provider.MockFileEdit{{Path: "step_c.txt", Content: "from-C\n"}},
			},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Sequential chain",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	_, _, peak, order := prov.stats()
	if peak != 1 {
		t.Fatalf("expected strict serial peakActive=1 on chain, got %d", peak)
	}
	if strings.Join(order, ",") != "A,B,C" {
		t.Fatalf("expected exact execution order A,B,C, got %v", order)
	}
}

// Scenario 4: Diamond DAG (A -> B, C -> D) merges transitive dependency artifacts into D's base.
func TestP3_04_DiamondDAGMergeAndDependencyLineage(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "A", Title: "Root A", OwnedFiles: []string{"mod_a.txt"}, AcceptanceTests: []string{"A done"}},
		{ID: "B", Title: "Branch B", OwnedFiles: []string{"mod_b.txt"}, DependsOn: []string{"A"}, AcceptanceTests: []string{"B done"}},
		{ID: "C", Title: "Branch C", OwnedFiles: []string{"mod_c.txt"}, DependsOn: []string{"A"}, AcceptanceTests: []string{"C done"}},
		{ID: "D", Title: "Merge D", OwnedFiles: []string{"mod_d.txt"}, DependsOn: []string{"B", "C"}, AcceptanceTests: []string{"D done"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 4
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := provider.MockSpec{
		Summary: "Diamond DAG A -> B,C -> D",
		ChildSpecs: map[string]provider.MockChildSpec{
			"A": {Files: []provider.MockFileEdit{{Path: "mod_a.txt", Content: "val=A\n"}}},
			"B": {DelayMs: 180, RequireFilesPresent: []string{"mod_a.txt"}, Files: []provider.MockFileEdit{{Path: "mod_b.txt", Content: "val=B\n"}}},
			"C": {DelayMs: 180, RequireFilesPresent: []string{"mod_a.txt"}, Files: []provider.MockFileEdit{{Path: "mod_c.txt", Content: "val=C\n"}}},
			"D": {
				RequireFilesPresent: []string{"mod_a.txt", "mod_b.txt", "mod_c.txt"},
				RequireContentContains: map[string]string{
					"mod_a.txt": "val=A",
					"mod_b.txt": "val=B",
					"mod_c.txt": "val=C",
				},
				Files: []provider.MockFileEdit{{Path: "mod_d.txt", Content: "val=D\n"}},
			},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Diamond DAG execution",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForStates(t, st, task.ID, 40*time.Second, domain.StateAwaitingApproval)
	_, _, _, order := prov.stats()
	if len(order) != 4 || order[0] != "A" || order[3] != "D" {
		t.Fatalf("expected A first and D last in diamond DAG, got order %v", order)
	}
	children, _ := st.ListChildTasks(ctx, task.ID, 1)
	var childD domain.ChildTask
	for _, ch := range children {
		if ch.PlanTaskID == "D" {
			childD = ch
		}
	}
	if childD.DependencyCandidateBase == "" || childD.DependencyCandidateBase == awaiting.BaselineCommit {
		t.Fatalf("expected D to run on dependency candidate base distinct from baseline commit %s, got %s", awaiting.BaselineCommit, childD.DependencyCandidateBase)
	}
	var resContract domain.WorkerResultContract
	if err := json.Unmarshal([]byte(childD.ResultJSON), &resContract); err != nil {
		t.Fatalf("unmarshal child D ResultJSON: %v (%q)", err, childD.ResultJSON)
	}
	if len(resContract.DependencyLineage) < 3 {
		t.Fatalf("expected transitive dependency artifacts recorded in D ResultJSON (A,B,C), got %d (%+v)", len(resContract.DependencyLineage), resContract.DependencyLineage)
	}
	if resContract.DependencyCandidateBase != childD.DependencyCandidateBase {
		t.Fatalf("expected ResultJSON DependencyCandidateBase %s == childD %s", resContract.DependencyCandidateBase, childD.DependencyCandidateBase)
	}
}

// Scenario 5: Dependency failure propagation blocks downstream nodes as BLOCKED_DEPENDENCY while independent branch finishes.
func TestP3_05_DependencyFailurePropagation(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "A", Title: "Failing root", OwnedFiles: []string{"a.txt"}, AcceptanceTests: []string{"a"}},
		{ID: "B", Title: "Dependent 1", OwnedFiles: []string{"b.txt"}, DependsOn: []string{"A"}, AcceptanceTests: []string{"b"}},
		{ID: "C", Title: "Dependent 2", OwnedFiles: []string{"c.txt"}, DependsOn: []string{"B"}, AcceptanceTests: []string{"c"}},
		{ID: "IND", Title: "Independent sibling", OwnedFiles: []string{"ind.txt"}, AcceptanceTests: []string{"ind"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := map[string]any{
		"summary": "Fail A, block B & C, complete IND",
		"p3_child_configs": map[string]any{
			"A": map[string]any{"max_retries": 0},
		},
		"child_specs": map[string]any{
			"A":   provider.MockChildSpec{ForceError: "simulated permanent root failure"},
			"IND": provider.MockChildSpec{DelayMs: 120},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Failure propagation",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		MaxRetries:         2,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateFailed)
	children, _ := st.ListChildTasks(ctx, task.ID, 1)
	byPlan := make(map[string]domain.ChildTask, len(children))
	for _, c := range children {
		byPlan[c.PlanTaskID] = c
	}
	if byPlan["A"].State != domain.ChildFailed {
		t.Fatalf("expected A FAILED, got %s", byPlan["A"].State)
	}
	if byPlan["B"].State != domain.ChildBlockedDependency || byPlan["C"].State != domain.ChildBlockedDependency {
		t.Fatalf("expected B and C BLOCKED_DEPENDENCY, got B=%s C=%s", byPlan["B"].State, byPlan["C"].State)
	}
	if byPlan["IND"].State != domain.ChildCompleted {
		t.Fatalf("expected independent IND COMPLETED, got %s", byPlan["IND"].State)
	}
}

// Scenario 6: Dynamic logical WorkerRole assignment without hardcoding fixed slot roles.
func TestP3_06_DynamicWorkerRoleAssignment(t *testing.T) {
	roles := map[string]domain.WorkerRole{
		"explore":   DetermineWorkerRole(domain.ChildTask{Title: "Read repo", ExecutionPermissions: domain.ExecutionPermissions{ReadOnly: true}}),
		"test":      DetermineWorkerRole(domain.ChildTask{Title: "Unit coverage", AuthorizedScope: []string{"calc_test.go"}}),
		"impl":      DetermineWorkerRole(domain.ChildTask{Title: "Add feature", AuthorizedScope: []string{"calc.go"}}),
		"debug":     DetermineWorkerRole(domain.ChildTask{Title: "Fix flaky check", RetryCount: 1}),
		"integrate": DetermineWorkerRole(domain.ChildTask{Title: "Integration glue"}),
		"review":    DetermineWorkerRole(domain.ChildTask{Title: "Security audit check"}),
	}
	if roles["explore"] != domain.WorkerRoleExploration ||
		roles["test"] != domain.WorkerRoleTestEngineering ||
		roles["impl"] != domain.WorkerRoleImplementation ||
		roles["debug"] != domain.WorkerRoleDebugging ||
		roles["integrate"] != domain.WorkerRoleIntegrationSupport ||
		roles["review"] != domain.WorkerRoleIndependentReview {
		t.Fatalf("unexpected dynamic role mapping: %+v", roles)
	}

	pool := NewWorkerPool("node-role-test")
	w1, r1, ok := pool.AcquireSlot(domain.ChildTask{ID: "c1"}, domain.WorkerRoleExploration, "", "")
	if !ok || w1 != domain.RoleWorker1 || r1 != domain.WorkerRoleExploration {
		t.Fatalf("unexpected slot1 acquire: w=%s r=%s ok=%t", w1, r1, ok)
	}
	pool.ReleaseSlot(w1)
	w1Again, r2, ok := pool.AcquireSlot(domain.ChildTask{ID: "c2"}, domain.WorkerRoleDebugging, "", "")
	if !ok || w1Again != domain.RoleWorker1 || r2 != domain.WorkerRoleDebugging {
		t.Fatalf("expected worker_1 to dynamically switch roles after release, got w=%s r=%s", w1Again, r2)
	}
}

// Scenario 7: Atomic governor reservations guarantee zero RAM/concurrency oversubscription under concurrent contention.
func TestP3_07_AtomicGovernorZeroOversubscription(t *testing.T) {
	// Total 4096 MiB, Avail 3584 MiB -> Headroom 1536 MiB -> Allocatable = 2048 MiB.
	sys := newStaticSysResources(defaultHealthySysSnapshot(4, 4096, 3584))
	gov := NewResourceGovernor(GovernorConfig{
		RequestedConcurrency: 4,
		Sys:                  sys,
	})

	var mu sync.Mutex
	var maxActive int
	var maxReservedMB int64
	var active int
	var curReserved int64

	var wg sync.WaitGroup
	ctx := context.Background()
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			child := domain.ChildTask{
				ID:           fmt.Sprintf("ch-%d", idx),
				ParentTaskID: "parent-atomic",
				ProviderID:   "mock",
				ResourceRequest: domain.ResourceRequest{
					MemoryMB:      700, // max 2 fit in 2048 MiB even though RequestedConcurrency=4!
					WorkloadClass: "io",
				},
			}
			res, dec := gov.TryAdmit(ctx, AdmissionRequest{Child: child, WorkerID: domain.RoleWorker1})
			if !dec.Admitted {
				return
			}
			mu.Lock()
			active++
			curReserved += res.MemoryMB
			if active > maxActive {
				maxActive = active
			}
			if curReserved > maxReservedMB {
				maxReservedMB = curReserved
			}
			mu.Unlock()

			time.Sleep(25 * time.Millisecond)

			mu.Lock()
			active--
			curReserved -= res.MemoryMB
			mu.Unlock()
			gov.Release(res.ID, "p", 0)
		}(i)
	}
	wg.Wait()

	if maxActive > 2 || maxReservedMB > 2048 {
		t.Fatalf("oversubscription detected: maxActive=%d (want <=2) maxReservedMB=%d (want <=2048)", maxActive, maxReservedMB)
	}
	var ps domain.PoolSnapshot
	gov.PopulateSnapshot(&ps)
	if ps.ActiveWorkers != 0 || ps.ReservedMemoryMB != 0 {
		t.Fatalf("expected zero leaked reservations after releases, got active=%d reserved=%d", ps.ActiveWorkers, ps.ReservedMemoryMB)
	}
}

// Scenario 8: Low-RAM backpressure defers concurrency via ADMISSION_DEFERRED_MEMORY while allowing progress.
func TestP3_08_LowRAMBackpressureDefersAdmission(t *testing.T) {
	// Total 2500 MiB, Avail 2100 MiB -> Headroom 1536 -> Allocatable = 564 MiB -> max 1 child requesting 512 MiB.
	sys := newStaticSysResources(defaultHealthySysSnapshot(4, 2500, 2100))
	planTasks := []debate.ProposedPlanTask{
		{ID: "M1", Title: "Mem 1", OwnedFiles: []string{"m1.txt"}, AcceptanceTests: []string{"m1"}},
		{ID: "M2", Title: "Mem 2", OwnedFiles: []string{"m2.txt"}, AcceptanceTests: []string{"m2"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 4
		c.SystemResources = sys
	}, prov)

	spec := map[string]any{
		"summary": "Low RAM backpressure test",
		"p3_default_resources": map[string]any{
			"workload_class": "io",
			"memory_mb":      512,
		},
		"child_specs": map[string]any{
			"M1": provider.MockChildSpec{DelayMs: 180},
			"M2": provider.MockChildSpec{DelayMs: 180},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Low RAM backpressure",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	_, _, peak, _ := prov.stats()
	if peak != 1 {
		t.Fatalf("expected low-RAM backpressure to cap concurrency to 1, got peak=%d", peak)
	}
	ps := eng.PoolSnapshot()
	sawMemDefer := false
	for _, d := range ps.RecentDecisions {
		if d.ReasonCode == "ADMISSION_DEFERRED_MEMORY" {
			sawMemDefer = true
		}
	}
	if !sawMemDefer {
		t.Fatalf("expected ADMISSION_DEFERRED_MEMORY recorded in PoolSnapshot.RecentDecisions, got %+v", ps.RecentDecisions)
	}
}

// Scenario 9: Cgroup v2 memory/CPU/PID caps restrict EffectiveMaxConcurrency and TryAdmit.
func TestP3_09_CgroupMemoryCPUPIDCapsRespected(t *testing.T) {
	// Host claims 8 CPUs / 32 GiB, but cgroup v2 restricts to 1 CPU (100000/100000) and tight PIDs max=30.
	sys := newStaticSysResources(SystemSnapshot{
		CPUCores:      8,
		TotalRAMBytes: 32 * 1024 * 1024 * 1024,
		AvailRAMBytes: 24 * 1024 * 1024 * 1024,
		Cgroup: &domain.CgroupLimits{
			Path:               "/sys/fs/cgroup/haise.slice",
			HasMemoryMax:       true,
			MemoryMaxBytes:     4096 * 1024 * 1024,
			MemoryCurrentBytes: 512 * 1024 * 1024,
			CPUQuotaUS:         100000,
			CPUPeriodUS:        100000,
			HasPIDsMax:         true,
			PIDsMax:            30,
			PIDsCurrent:        2,
		},
	})
	gov := NewResourceGovernor(GovernorConfig{RequestedConcurrency: 4, Sys: sys})
	if eff := gov.EffectiveMaxConcurrency(sys.Sample(), "cpu"); eff != 1 {
		t.Fatalf("expected CPU cgroup quota to clamp cpu cap to 1 (host had 8 CPUs), got %d", eff)
	}

	// Tighten cgroup PIDs headroom below 24 -> TryAdmit must defer cleanly with ADMISSION_DEFERRED_CGROUP_PIDS.
	sys.Update(func(s *SystemSnapshot) {
		s.Cgroup.PIDsCurrent = 12 // 30 - 12 = 18 free PIDs < 24 threshold
	})
	_, dec := gov.TryAdmit(context.Background(), AdmissionRequest{
		Child:    domain.ChildTask{ID: "ch-cg", ParentTaskID: "p-cg", ProviderID: "mock", ResourceRequest: domain.ResourceRequest{MemoryMB: 256, WorkloadClass: "cpu"}},
		WorkerID: domain.RoleWorker1,
	})
	if dec.Admitted || dec.ReasonCode != "ADMISSION_DEFERRED_CGROUP_PIDS" {
		t.Fatalf("expected ADMISSION_DEFERRED_CGROUP_PIDS, got %+v", dec)
	}
}

// Scenario 10: Unknown hardware metrics fail safe with zero admitted workers.
func TestP3_10_UnknownHardwareFailsSafeZeroAdmission(t *testing.T) {
	sys := newStaticSysResources(SystemSnapshot{HostSpecUnknown: true})
	gov := NewResourceGovernor(GovernorConfig{RequestedConcurrency: 4, Sys: sys})
	if eff := gov.EffectiveMaxConcurrency(sys.Sample(), "io"); eff != 0 {
		t.Fatalf("expected EffectiveMaxConcurrency=0 on HostSpecUnknown, got %d", eff)
	}
	_, dec := gov.TryAdmit(context.Background(), AdmissionRequest{
		Child:    domain.ChildTask{ID: "ch-u", ParentTaskID: "p-u", ProviderID: "mock"},
		WorkerID: domain.RoleWorker1,
	})
	if dec.Admitted || dec.ReasonCode != "ADMISSION_DENIED_UNKNOWN_HARDWARE" {
		t.Fatalf("expected ADMISSION_DENIED_UNKNOWN_HARDWARE, got %+v", dec)
	}
}

// Scenario 11: Providers with UNKNOWN quota/rate limits default conservatively to max 1 concurrent call.
func TestP3_11_UnknownProviderQuotaConservativeCap(t *testing.T) {
	sys := newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	gov := NewResourceGovernor(GovernorConfig{
		RequestedConcurrency:  4,
		Sys:                   sys,
		UnknownQuotaProviders: map[string]bool{"cli-codex": true},
	})
	ctx := context.Background()
	res1, dec1 := gov.TryAdmit(ctx, AdmissionRequest{
		Child:    domain.ChildTask{ID: "c1", ParentTaskID: "p1", ProviderID: "cli-codex", ResourceRequest: domain.ResourceRequest{WorkloadClass: "io", MemoryMB: 256}},
		WorkerID: domain.RoleWorker1,
	})
	if !dec1.Admitted {
		t.Fatalf("expected first admission to succeed, got %+v", dec1)
	}
	defer gov.Release(res1.ID, "", 0)

	_, dec2 := gov.TryAdmit(ctx, AdmissionRequest{
		Child:    domain.ChildTask{ID: "c2", ParentTaskID: "p1", ProviderID: "cli-codex", ResourceRequest: domain.ResourceRequest{WorkloadClass: "io", MemoryMB: 256}},
		WorkerID: domain.RoleWorker2,
	})
	if dec2.Admitted || dec2.ReasonCode != "ADMISSION_DEFERRED_UNKNOWN_QUOTA_CAP" {
		t.Fatalf("expected ADMISSION_DEFERRED_UNKNOWN_QUOTA_CAP on second concurrent call, got %+v", dec2)
	}
}

// Scenario 12: Starvation prevention promotes long-waiting lower-priority ready child ahead of newer tasks.
func TestP3_12_StarvationPreventionPromotesAgingTask(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "ROOT", Title: "Init gate", OwnedFiles: []string{"root.txt"}, AcceptanceTests: []string{"root"}},
		{ID: "LOW", Title: "Older low prio", OwnedFiles: []string{"low.txt"}, DependsOn: []string{"ROOT"}, AcceptanceTests: []string{"low"}},
		{ID: "HIGH", Title: "High prio sibling", OwnedFiles: []string{"high.txt"}, DependsOn: []string{"ROOT"}, AcceptanceTests: []string{"high"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	sys := newStaticSysResources(defaultHealthySysSnapshot(1, 8192, 6144)) // 1 worker forces serialized choice
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 1
		c.MaxWorkers = 1
		c.SystemResources = sys
	}, prov)

	// Explicitly exercise ResourceGovernor fairness check AND aging queue promotion end-to-end:
	// First verify governor fairness mechanism directly:
	resStarved, decDefer := eng.governor.TryAdmit(context.Background(), AdmissionRequest{
		Child:            domain.ChildTask{ID: "c-high", ParentTaskID: "p", ProviderID: "mock", Priority: 100, ResourceRequest: domain.ResourceRequest{MemoryMB: 256, WorkloadClass: "cpu"}},
		WorkerID:         domain.RoleWorker1,
		HighestStarvedID: "c-low",
	})
	if decDefer.Admitted || decDefer.ReasonCode != "ADMISSION_DEFERRED_FAIRNESS" || resStarved.ID != "" {
		t.Fatalf("expected ADMISSION_DEFERRED_FAIRNESS when starved child is waiting, got %+v", decDefer)
	}

	// Now verify engine starvation age promotion runs LOW and completes all children cleanly.
	spec := map[string]any{
		"summary":              "Fairness DAG",
		"p3_starvation_age_ms": 120,
		"p3_child_configs": map[string]any{
			"LOW":  map[string]any{"priority": 1},
			"HIGH": map[string]any{"priority": 100},
		},
		"child_specs": map[string]any{
			"ROOT": provider.MockChildSpec{DelayMs: 50},
			"LOW":  provider.MockChildSpec{DelayMs: 20},
			"HIGH": provider.MockChildSpec{DelayMs: 20},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Fairness check",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	children, _ := st.ListChildTasks(ctx, task.ID, 1)
	for _, c := range children {
		if c.State != domain.ChildCompleted {
			t.Fatalf("expected all children completed cleanly without starvation, %s in %s", c.PlanTaskID, c.State)
		}
	}
}

// Scenario 13: Concurrent multi-parent tasks share global pool & ResourceGovernor cap without oversubscription.
func TestP3_13_MultiParentConcurrentContentionRespectsGlobalCap(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Work 1", OwnedFiles: []string{"f1.txt"}, AcceptanceTests: []string{"1"}},
		{ID: "T2", Title: "Work 2", OwnedFiles: []string{"f2.txt"}, AcceptanceTests: []string{"2"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 2
		c.MaxWorkers = 2
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(2, 8192, 6144))
	}, prov)

	spec := map[string]any{
		"summary":              "Multi-parent contention",
		"p3_default_resources": map[string]any{"workload_class": "io", "memory_mb": 256},
		"child_specs": map[string]any{
			"T1": provider.MockChildSpec{DelayMs: 180},
			"T2": provider.MockChildSpec{DelayMs: 180},
		},
	}

	ctx := context.Background()
	repo2 := setupSampleGoRepo(t)
	proj2, err := st.CreateProject(ctx, domain.Project{
		Name:            "p3-proj2",
		RepoPath:        repo2,
		DefaultBranch:   "main",
		VerifyCommand:   "go test ./...",
		RequireApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	t1, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Parent 1",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t2, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj2.ID,
		Title:              "Parent 2",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, t1.ID, 40*time.Second, domain.StateAwaitingApproval)
	_ = waitForStates(t, st, t2.ID, 40*time.Second, domain.StateAwaitingApproval)

	peakGov, _, _ := eng.governor.PeakMetrics()
	if peakGov > 2 {
		t.Fatalf("global governor cap=2 exceeded across concurrent parents: peakGov=%d", peakGov)
	}
}

// Scenario 21: Child task retries transient attempt failure cleanly and succeeds on retry.
func TestP3_21_ChildRetryRecoversOnTransientFailure(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "FLAKY", Title: "Fail once then pass", OwnedFiles: []string{"flaky.txt"}, AcceptanceTests: []string{"ok"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := provider.MockSpec{
		Summary: "Fail attempt 1 succeed attempt 2",
		ChildSpecs: map[string]provider.MockChildSpec{
			"FLAKY": {FailOnAttempt: 1},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Child retry test",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		MaxRetries:         2,
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	children, _ := st.ListChildTasks(ctx, task.ID, 1)
	if len(children) != 1 || children[0].RetryCount != 1 || children[0].State != domain.ChildCompleted {
		t.Fatalf("expected child RetryCount=1 & COMPLETED, got %+v", children)
	}
	atts, err := st.ListChildAttempts(ctx, children[0].ID)
	if err != nil || len(atts) != 2 || atts[0].Status != "FAILED" || atts[1].Status != "COMPLETED" {
		t.Fatalf("expected [FAILED, COMPLETED] attempt history, got %+v err=%v", atts, err)
	}
}

// Scenario 22: Child execution timeout cancels turn cleanly and cleans up child workspace.
func TestP3_22_ChildBudgetTimeoutEnforced(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "SLOW", Title: "Slow timeout child", OwnedFiles: []string{"slow.txt"}, AcceptanceTests: []string{"slow"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, dataDir := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := map[string]any{
		"summary": "Child timeout test",
		"p3_child_configs": map[string]any{
			"SLOW": map[string]any{
				"budget_seconds": 1,
				"max_retries":    0,
			},
		},
		"child_specs": map[string]any{
			"SLOW": provider.MockChildSpec{DelayMs: 4000},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Child budget timeout",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		BudgetSeconds:      30,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	failed := waitForStates(t, st, task.ID, 30*time.Second, domain.StateFailed)
	children, _ := st.ListChildTasks(ctx, failed.ID, 1)
	if len(children) != 1 || children[0].State != domain.ChildFailed {
		t.Fatalf("expected child FAILED on timeout, got %+v", children)
	}
	wsEntries, _ := os.ReadDir(filepath.Join(dataDir, "workspaces", failed.ID))
	if len(wsEntries) != 0 {
		t.Fatalf("expected child worktrees cleaned up after timeout failure, found %d entries", len(wsEntries))
	}
}

// Scenario 23: Parent pause and resume mid-DAG preserves progress and completes cleanly without corrupting leases.
func TestP3_23_ParentPauseResumeMidDAG(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Stage 1", OwnedFiles: []string{"s1.txt"}, AcceptanceTests: []string{"s1"}},
		{ID: "T2", Title: "Stage 2", OwnedFiles: []string{"s2.txt"}, DependsOn: []string{"T1"}, AcceptanceTests: []string{"s2"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := provider.MockSpec{
		Summary: "Pause mid-DAG",
		ChildSpecs: map[string]provider.MockChildSpec{
			"T1": {DelayMs: 600},
			"T2": {RequireFilesPresent: []string{"s1.txt"}},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Pause resume P3 DAG",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	// Wait until T1 is RUNNING before pausing parent.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		chs, _ := st.ListChildTasks(ctx, task.ID, 1)
		if len(chs) == 2 && chs[0].State == domain.ChildRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	paused, err := eng.PauseTask(ctx, task.ID, "operator", "pause mid-child execution")
	if err != nil || paused.State != domain.StatePaused {
		t.Fatalf("expected PAUSED, got %+v err=%v", paused, err)
	}
	subBeforeResume, _, _, _ := prov.stats()

	if _, err := eng.ResumeTask(ctx, task.ID, "operator"); err != nil {
		t.Fatalf("ResumeTask failed: %v", err)
	}

	_ = waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)
	subAfterResume, _, _, _ := prov.stats()
	if subAfterResume != subBeforeResume {
		t.Fatalf("expected validated plan reuse after resume (subCalls before=%d after=%d)", subBeforeResume, subAfterResume)
	}
}

// Scenario 24: Parent cancellation kills active children and cleans child worktrees & candidate repository.
func TestP3_24_ParentCancelKillsChildrenAndCleansWorkspaces(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "C1", Title: "Slow child 1", OwnedFiles: []string{"c1.txt"}, AcceptanceTests: []string{"c1"}},
		{ID: "C2", Title: "Slow child 2", OwnedFiles: []string{"c2.txt"}, AcceptanceTests: []string{"c2"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, dataDir := setupP3Engine(t, func(c *Config) {
		c.RequestedWorkers = 2
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := map[string]any{
		"summary":              "Cancel active children",
		"p3_default_resources": map[string]any{"workload_class": "io", "memory_mb": 256},
		"child_specs": map[string]any{
			"C1": provider.MockChildSpec{DelayMs: 8000},
			"C2": provider.MockChildSpec{DelayMs: 8000},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Cancel active DAG",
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

	// Wait until children start running.
	deadline := time.Now().Add(15 * time.Second)
	started := false
	for time.Now().Before(deadline) {
		chs, _ := st.ListChildTasks(ctx, task.ID, 1)
		for _, c := range chs {
			if c.State == domain.ChildRunning {
				started = true
				break
			}
		}
		if started {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !started {
		t.Fatalf("children never started before cancel timeout")
	}

	cancelled, err := eng.CancelTask(ctx, task.ID, "operator", "abort P3 DAG")
	if err != nil || cancelled.State != domain.StateCancelled {
		t.Fatalf("expected CANCELLED, got %+v err=%v", cancelled, err)
	}

	// Verify children become CANCELLED and ephemeral workspace + candidate directories are removed.
	chs, _ := st.ListChildTasks(ctx, task.ID, 1)
	for _, c := range chs {
		if c.State != domain.ChildCancelled {
			t.Fatalf("expected child %s CANCELLED after parent CancelTask, got %s", c.PlanTaskID, c.State)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "workspaces", task.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected %s cleaned after CancelTask", filepath.Join(dataDir, "workspaces", task.ID))
	}
	if _, err := os.Stat(filepath.Join(dataDir, "candidates", task.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected candidate dir cleaned after CancelTask")
	}
}

// Scenario 35: Provider and per-account concurrency caps are enforced deterministically.
func TestP3_35_ProviderAndAccountConcurrencyCaps(t *testing.T) {
	sys := newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	gov := NewResourceGovernor(GovernorConfig{
		RequestedConcurrency:    4,
		Sys:                     sys,
		ProviderConcurrencyCaps: map[string]int{"prov-a": 2},
		AccountConcurrencyCap:   1,
	})
	ctx := context.Background()

	// First reservation for prov-a account acct-1 succeeds.
	r1, d1 := gov.TryAdmit(ctx, AdmissionRequest{
		Child:    domain.ChildTask{ID: "c1", ParentTaskID: "p", ProviderID: "prov-a", AccountID: "acct-1", ResourceRequest: domain.ResourceRequest{WorkloadClass: "io", MemoryMB: 256}},
		WorkerID: domain.RoleWorker1,
	})
	if !d1.Admitted {
		t.Fatalf("expected d1 admitted, got %+v", d1)
	}
	defer gov.Release(r1.ID, "", 0)

	// Second concurrent call on same account acct-1 defers under ADMISSION_DEFERRED_ACCOUNT_CAP.
	_, d2 := gov.TryAdmit(ctx, AdmissionRequest{
		Child:    domain.ChildTask{ID: "c2", ParentTaskID: "p", ProviderID: "prov-a", AccountID: "acct-1", ResourceRequest: domain.ResourceRequest{WorkloadClass: "io", MemoryMB: 256}},
		WorkerID: domain.RoleWorker2,
	})
	if d2.Admitted || d2.ReasonCode != "ADMISSION_DEFERRED_ACCOUNT_CAP" {
		t.Fatalf("expected ADMISSION_DEFERRED_ACCOUNT_CAP, got %+v", d2)
	}

	// Second call on distinct account acct-2 succeeds (provider cap=2 not yet hit).
	r3, d3 := gov.TryAdmit(ctx, AdmissionRequest{
		Child:    domain.ChildTask{ID: "c3", ParentTaskID: "p", ProviderID: "prov-a", AccountID: "acct-2", ResourceRequest: domain.ResourceRequest{WorkloadClass: "io", MemoryMB: 256}},
		WorkerID: domain.RoleWorker2,
	})
	if !d3.Admitted {
		t.Fatalf("expected d3 admitted on distinct acct-2, got %+v", d3)
	}
	defer gov.Release(r3.ID, "", 0)

	// Third call on prov-a (distinct acct-3) defers under ADMISSION_DEFERRED_PROVIDER_CAP.
	_, d4 := gov.TryAdmit(ctx, AdmissionRequest{
		Child:    domain.ChildTask{ID: "c4", ParentTaskID: "p", ProviderID: "prov-a", AccountID: "acct-3", ResourceRequest: domain.ResourceRequest{WorkloadClass: "io", MemoryMB: 256}},
		WorkerID: domain.RoleWorker3,
	})
	if d4.Admitted || d4.ReasonCode != "ADMISSION_DEFERRED_PROVIDER_CAP" {
		t.Fatalf("expected ADMISSION_DEFERRED_PROVIDER_CAP, got %+v", d4)
	}

	var unused atomic.Int32
	unused.Store(1)
	_ = policy.EvaluateCompletionGate
	_ = execsec.BackendLinuxNS
	_ = mast.CodeNone
	_ = exec.Command
}
