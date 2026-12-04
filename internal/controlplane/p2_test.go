package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

// countingProvider wraps a real provider to track phase calls and optionally inject transient errors.
type countingProvider struct {
	id           string
	inner        provider.IntelligenceProvider
	mu           sync.Mutex
	subleadCalls int
	workerCalls  int
	failFirstSub bool
	failedOnce   bool
}

func (c *countingProvider) ID() string { return c.id }

func (c *countingProvider) Probe(ctx context.Context) provider.CapabilityStatus {
	return c.inner.Probe(ctx)
}

func (c *countingProvider) ExecuteTurn(ctx context.Context, input provider.TurnInput) (*provider.TurnOutput, error) {
	c.mu.Lock()
	isSublead := input.Phase == "sublead_analysis" || input.Phase == "sublead_debate"
	if isSublead {
		c.subleadCalls++
		if c.failFirstSub && !c.failedOnce {
			c.failedOnce = true
			c.mu.Unlock()
			return nil, errors.New("simulated transient sublead timeout")
		}
	} else {
		c.workerCalls++
	}
	c.mu.Unlock()
	out, err := c.inner.ExecuteTurn(ctx, input)
	if out != nil {
		out.ProviderID = c.id
	}
	return out, err
}

func (c *countingProvider) stats() (sublead int, worker int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.subleadCalls, c.workerCalls
}

func setupEngineWithProviders(t *testing.T, provs ...provider.IntelligenceProvider) (*store.SQLiteStore, *Engine, domain.Project) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	compute := provider.NewLocalComputeProvider("node-p2-test", dataDir)
	eng, err := NewEngine(Config{
		DataDir:      dataDir,
		NodeID:       "node-p2-test",
		NodeRole:     domain.NodeRoleControlPlane,
		MaxWorkers:   2,
		LeaseTTL:     10 * time.Second,
		PollInterval: 25 * time.Millisecond,
	}, st, compute, provs)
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
		Name:          "p2-ctrl-proj",
		RepoPath:      repoDir,
		DefaultBranch: "main",
		VerifyCommand: "go test -v ./...",
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, eng, proj
}

func TestP2_12_ProviderTimeoutSafeRecovery(t *testing.T) {
	flaky := &countingProvider{
		id:           "mock-flaky",
		inner:        provider.NewNamedMockProvider("mock-flaky"),
		failFirstSub: true,
	}
	st, eng, proj := setupEngineWithProviders(t, flaky, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	spec, _ := json.Marshal(provider.MockSpec{Summary: "Transient sublead recovery"})
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Retry after sublead failure",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock-flaky",
		SubleadBProviderID: "mock",
		MaxRetries:         2,
		SpecPayload:        string(spec),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	done := waitForState(t, st, task.ID, domain.StateCompleted, 15*time.Second)
	if done.RetryCount != 1 {
		t.Fatalf("expected RetryCount=1 after transient sublead recovery, got %d", done.RetryCount)
	}
}

func TestP2_14_RestartDuringDebateRestoresConsistentState(t *testing.T) {
	// Subtest A: Direct Coordinator.Run skips already-committed Round 0 and replays idempotently.
	t.Run("coordinator_round0_replay", func(t *testing.T) {
		dataDir := t.TempDir()
		st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()

		repoDir := setupSampleGoRepo(t)
		baseSHA, err := provider.ResolveBaselineCommit(context.Background(), repoDir)
		if err != nil {
			t.Fatal(err)
		}
		compute := provider.NewLocalComputeProvider("node-replay", dataDir)
		proj, err := st.CreateProject(context.Background(), domain.Project{
			Name:          "replay-proj",
			RepoPath:      repoDir,
			DefaultBranch: "main",
			VerifyCommand: "go test ./...",
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		task, _, err := st.SubmitTask(ctx, domain.Task{
			ProjectID:          proj.ID,
			Title:              "Replay round 0",
			Complexity:         domain.ComplexityComplex,
			ProviderID:         "mock",
			SubleadAProviderID: "mock",
			SubleadBProviderID: "mock",
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateValidating, "test", "val", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "test", "q", func(tk *domain.Task) {
			tk.BaselineCommit = baseSHA
		}); err != nil {
			t.Fatal(err)
		}
		leased, err := st.AcquireTaskLease(ctx, task.ID, "worker-replay", time.Minute, domain.StateAnalyzing)
		if err != nil {
			t.Fatal(err)
		}

		// Pre-commit and reveal Round 0 for Attempt 1 as if completed right before restart.
		for _, role := range []domain.AgentRole{domain.RoleSubleadA, domain.RoleSubleadB} {
			h := debate.EngineeringHypothesis{
				Version:        debate.ContractVersion,
				TaskID:         leased.ID,
				Attempt:        1,
				Round:          0,
				AgentRole:      role,
				ProviderID:     "mock",
				BaselineCommit: baseSHA,
				Summary:        "Pre-committed round 0",
				Claims: []debate.TechnicalClaim{{
					ClaimID:    "pre-" + string(role),
					AuthorRole: role,
					Category:   "architecture",
					Target:     "calc.go",
					Statement:  "Add function present",
					Material:   true,
					References: []debate.EvidenceReference{{CommitSHA: baseSHA, FilePath: "calc.go", Symbol: "Add"}},
				}},
				AgreeWithPeer: true,
				ProposedPlan: &debate.ProposedEditPlan{
					PlanID:               "plan-pre",
					Objectives:           []string{"Replay safely"},
					ExplicitRequirements: []string{"go test ./..."},
					Tasks:                []debate.ProposedPlanTask{{ID: "t1", Title: "Edit", OwnedFiles: []string{"calc.go"}, AcceptanceTests: []string{"TestAdd"}}},
				},
			}
			canon, hash, _ := debate.CanonicalMarshal(h)
			if _, err := st.CommitSubmissionFenced(ctx, leased.LeaseToken, store.SubleadSubmissionRow{
				TaskID:          leased.ID,
				Attempt:         1,
				Round:           0,
				AgentRole:       role,
				ProviderID:      "mock",
				BaselineCommit:  baseSHA,
				CanonicalSHA256: hash,
				PayloadJSON:     string(canon),
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.RevealRoundFenced(ctx, leased.ID, 1, 0, leased.LeaseToken); err != nil {
			t.Fatal(err)
		}

		cnt := &countingProvider{id: "mock", inner: provider.NewMockIntelligenceProvider()}
		coord := debate.NewCoordinator(st, compute, map[string]provider.IntelligenceProvider{"mock": cnt}, "node-replay", nil)
		res, err := coord.Run(ctx, proj, leased, 1)
		if err != nil {
			t.Fatalf("Coordinator.Run replay failed: %v", err)
		}
		if !res.Decision.Accepted {
			t.Fatalf("expected replayed round 0 to converge and accept, got %+v", res.Decision)
		}
		subCalls, _ := cnt.stats()
		if subCalls != 0 {
			t.Fatalf("expected 0 extra Sublead calls since Round 0 already agreed and revealed, got %d", subCalls)
		}
	})

	// Subtest B: Full daemon crash recovery during DEBATING restores queue and completes cleanly.
	t.Run("daemon_restart_during_debating", func(t *testing.T) {
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "haise.db")
		st1, err := store.OpenSQLite(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		repoDir := setupSampleGoRepo(t)
		baseSHA, _ := provider.ResolveBaselineCommit(context.Background(), repoDir)
		ctx := context.Background()
		proj, _ := st1.CreateProject(ctx, domain.Project{
			Name:          "crash-proj",
			RepoPath:      repoDir,
			DefaultBranch: "main",
			VerifyCommand: "go test ./...",
		})
		task, _, _ := st1.SubmitTask(ctx, domain.Task{
			ProjectID:          proj.ID,
			Title:              "Interrupted during DEBATING",
			Complexity:         domain.ComplexityComplex,
			ProviderID:         "mock",
			SubleadAProviderID: "mock",
			SubleadBProviderID: "mock",
			MaxRetries:         2,
		}, nil)
		if _, err := st1.TransitionTaskUnfenced(ctx, task.ID, domain.StateValidating, "test", "val", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := st1.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "test", "q", func(tk *domain.Task) {
			tk.BaselineCommit = baseSHA
		}); err != nil {
			t.Fatal(err)
		}
		leased, err := st1.AcquireTaskLease(ctx, task.ID, "node-restarted-worker-1", time.Minute, domain.StateAnalyzing)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st1.TransitionTaskFenced(ctx, leased.ID, leased.LeaseToken, domain.StateDebating, "test", nil); err != nil {
			t.Fatal(err)
		}
		_ = st1.Close()

		// Re-open DB on restarted daemon -> engine.Start triggers RecoverInFlightTasks -> task completes.
		st2, err := store.OpenSQLite(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st2.Close() }()
		compute := provider.NewLocalComputeProvider("node-restarted", dataDir)
		eng, err := NewEngine(Config{
			DataDir:      dataDir,
			NodeID:       "node-restarted",
			MaxWorkers:   2,
			LeaseTTL:     10 * time.Second,
			PollInterval: 25 * time.Millisecond,
		}, st2, compute, []provider.IntelligenceProvider{provider.NewMockIntelligenceProvider()})
		if err != nil {
			t.Fatal(err)
		}
		ctx2, cancel := context.WithCancel(context.Background())
		defer func() {
			cancel()
			eng.Stop()
		}()
		if err := eng.Start(ctx2); err != nil {
			t.Fatal(err)
		}
		eng.Wake()

		done := waitForState(t, st2, task.ID, domain.StateCompleted, 15*time.Second)
		if done.RetryCount != 1 {
			t.Fatalf("expected RetryCount=1 after crash recovery from DEBATING, got %d", done.RetryCount)
		}
	})
}

func TestP2_15_StaleLeaseCannotAdvanceWorkflow(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	repoDir := setupSampleGoRepo(t)
	baseSHA, _ := provider.ResolveBaselineCommit(context.Background(), repoDir)
	ctx := context.Background()
	proj, _ := st.CreateProject(ctx, domain.Project{
		Name:          "stale-lease-proj",
		RepoPath:      repoDir,
		DefaultBranch: "main",
	})
	task, _, _ := st.SubmitTask(ctx, domain.Task{
		ProjectID:  proj.ID,
		Title:      "Lease fence check",
		Complexity: domain.ComplexityComplex,
		ProviderID: "mock",
	}, nil)
	if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateValidating, "test", "val", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "test", "q", func(tk *domain.Task) {
		tk.BaselineCommit = baseSHA
	}); err != nil {
		t.Fatal(err)
	}

	oldLease, err := st.AcquireTaskLease(ctx, task.ID, "worker-old", 20*time.Millisecond, domain.StateAnalyzing)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(45 * time.Millisecond)

	// New worker steals expired lease -> bumps LeaseToken.
	newLease, err := st.AcquireTaskLease(ctx, task.ID, "worker-new", time.Minute, "")
	if err != nil || newLease.LeaseToken <= oldLease.LeaseToken {
		t.Fatalf("expected new lease > old lease, new=%+v old=%+v err=%v", newLease, oldLease, err)
	}

	// All fenced P2 operations under oldLease.LeaseToken must fail with ErrStaleLease.
	if _, err := st.CommitSubmissionFenced(ctx, oldLease.LeaseToken, store.SubleadSubmissionRow{
		TaskID:         task.ID,
		Attempt:        1,
		Round:          0,
		AgentRole:      domain.RoleSubleadA,
		ProviderID:     "mock",
		BaselineCommit: baseSHA,
		PayloadJSON:    `{"summary":"stale"}`,
	}); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease on CommitSubmissionFenced, got %v", err)
	}
	if err := st.SaveDebateRoundFenced(ctx, oldLease.LeaseToken, task.ID, 1, 0, `{}`); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease on SaveDebateRoundFenced, got %v", err)
	}
	if err := st.SaveSynthesizedPlanFenced(ctx, oldLease.LeaseToken, task.ID, 1, "p1", baseSHA, "hash", `{}`, `{}`, true); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease on SaveSynthesizedPlanFenced, got %v", err)
	}
	if _, err := st.AcceptVerificationAndGateFenced(ctx, oldLease.LeaseToken, task.ID, false, domain.ApprovalRecord{}, domain.TaskLedger{TaskID: task.ID}, domain.ProgressLedger{TaskID: task.ID}); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("expected ErrStaleLease on AcceptVerificationAndGateFenced, got %v", err)
	}
}

func TestP2_17_HumanApprovalCannotBeBypassed(t *testing.T) {
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Mandatory approval check",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForState(t, st, task.ID, domain.StateAwaitingApproval, 15*time.Second)

	// Unfenced bypass attempt to COMPLETED directly must fail or be rejected by state/binding checks:
	// Verify pending ApprovalRecord exists and direct wrong-hash bound approval fails.
	if _, err := eng.ApproveTaskBound(ctx, awaiting.ID, "wrong-commit", "", "human", "bad"); !errors.Is(err, store.ErrApprovalMismatch) {
		t.Fatalf("expected ErrApprovalMismatch, got %v", err)
	}
	still, _ := st.GetTask(ctx, task.ID)
	if still.State != domain.StateAwaitingApproval {
		t.Fatalf("expected task to remain AWAITING_APPROVAL, got %s", still.State)
	}
}

func TestP2_18_TrivialTaskSkipsDualSublead(t *testing.T) {
	cnt := &countingProvider{id: "mock", inner: provider.NewMockIntelligenceProvider()}
	st, eng, proj := setupEngineWithProviders(t, cnt)
	ctx := context.Background()

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Trivial fast-path check",
		Complexity:      domain.ComplexityTrivial,
		ProviderID:      "mock",
		RequireApproval: false,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	waitForState(t, st, task.ID, domain.StateCompleted, 15*time.Second)

	subCalls, workerCalls := cnt.stats()
	if subCalls != 0 || workerCalls != 1 {
		t.Fatalf("expected subleadCalls=0 workerCalls=1 for trivial task, got sub=%d worker=%d", subCalls, workerCalls)
	}
	telRaw, err := st.GetLatestDebateTelemetry(ctx, task.ID)
	if err != nil {
		t.Fatalf("expected SKIPPED_TRIVIAL telemetry, got err=%v", err)
	}
	var tel debate.DebateTelemetry
	if err := json.Unmarshal([]byte(telRaw), &tel); err != nil {
		t.Fatal(err)
	}
	if tel.PlanAcceptanceOutcome != "SKIPPED_TRIVIAL" || tel.ProviderCalls != 0 || tel.ObservableTokenUsage != "UNKNOWN" {
		t.Fatalf("unexpected trivial telemetry: %+v", tel)
	}
}

func TestP2_19_MaterialUnresolvedDisagreementEscalates(t *testing.T) {
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	scripts := map[string]json.RawMessage{
		"sublead_a:0": mustControlRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Claim A",
			"claims": []map[string]any{
				{
					"claim_id":   "cA_base",
					"category":   "edit_scope",
					"target":     "calc.go",
					"statement":  "Add function exists in calc.go",
					"material":   false,
					"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}},
				},
				{
					"claim_id":   "cA_risk",
					"category":   "security",
					"target":     "calc.go",
					"statement":  "Approach A is safe",
					"material":   true,
					"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}},
				},
			},
			"agree_with_peer": false,
		}),
		"sublead_b:0": mustControlRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Blocking disagreement B",
			"claims": []map[string]any{{
				"claim_id":   "cB_risk",
				"category":   "security",
				"target":     "calc.go",
				"statement":  "Approach B contradicts A",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}},
			}},
			"challenges": []map[string]any{{
				"challenge_id":    "ch-block",
				"challenger_role": "sublead_b",
				"target_claim_id": "cA_risk",
				"severity":        "blocking",
				"rationale":       "Material unresolved contradiction",
				"resolved":        false,
			}},
			"agree_with_peer": false,
		}),
		"sublead_a:1": mustControlRawJSON(t, map[string]any{
			"version":         "haise.p2.v1",
			"summary":         "A maintains position",
			"claims":          []map[string]any{{"claim_id": "cA2", "category": "regression", "target": "calc.go", "statement": "New point A2", "material": true, "references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}}}},
			"agree_with_peer": false,
		}),
		"sublead_b:1": mustControlRawJSON(t, map[string]any{
			"version":         "haise.p2.v1",
			"summary":         "B still blocks",
			"claims":          []map[string]any{{"claim_id": "cB2", "category": "regression", "target": "calc.go", "statement": "Different point B2", "material": true, "references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}}}},
			"challenges":      []map[string]any{{"challenge_id": "ch-block", "challenger_role": "sublead_b", "target_claim_id": "cA_risk", "severity": "blocking", "rationale": "Still unresolved", "resolved": false}},
			"agree_with_peer": false,
		}),
	}
	specBytes, _ := json.Marshal(provider.MockSpec{SubleadScripts: scripts})
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Unresolved blocking disagreement",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		MaxDebateRounds:    1,
		SpecPayload:        string(specBytes),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	esc := waitForState(t, st, task.ID, domain.StateEscalated, 15*time.Second)
	if esc.MASTFailureCode != "ESCALATED_UNRESOLVED_DISAGREEMENT" {
		t.Fatalf("expected ESCALATED_UNRESOLVED_DISAGREEMENT, got %q (err=%s)", esc.MASTFailureCode, esc.ErrorMessage)
	}
	subs, err := st.ListSubmissions(ctx, task.ID)
	if err != nil || len(subs) < 4 {
		t.Fatalf("expected dissenting Sublead submissions preserved in store, got %d err=%v", len(subs), err)
	}
}

func TestP2_20_ConcurrentSubmissionsRaceFree(t *testing.T) {
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	specs := []struct {
		title      string
		complexity domain.ComplexityClass
		file       string
	}{
		{"Concurrent complex 1", domain.ComplexityComplex, "c1.txt"},
		{"Concurrent complex 2", domain.ComplexityComplex, "c2.txt"},
		{"Concurrent standard 1", domain.ComplexityStandard, "s1.txt"},
		{"Concurrent trivial 1", domain.ComplexityTrivial, "t1.txt"},
	}

	var wg sync.WaitGroup
	var errCount atomic.Int32
	taskIDs := make([]string, len(specs))

	for i, s := range specs {
		wg.Add(1)
		go func(idx int, item struct {
			title      string
			complexity domain.ComplexityClass
			file       string
		}) {
			defer wg.Done()
			spec, _ := json.Marshal(provider.MockSpec{
				Files: []provider.MockFileEdit{{Path: item.file, Content: "ok\n"}},
			})
			tk, _, err := st.SubmitTask(ctx, domain.Task{
				ProjectID:          proj.ID,
				Title:              item.title,
				Complexity:         item.complexity,
				ProviderID:         "mock",
				SubleadAProviderID: "mock",
				SubleadBProviderID: "mock",
				SpecPayload:        string(spec),
			}, nil)
			if err != nil {
				errCount.Add(1)
				return
			}
			taskIDs[idx] = tk.ID
			eng.Wake()
		}(i, s)
	}
	wg.Wait()
	if errCount.Load() > 0 {
		t.Fatalf("concurrent task submissions failed: %d", errCount.Load())
	}

	for _, id := range taskIDs {
		waitForState(t, st, id, domain.StateCompleted, 20*time.Second)
	}
}

func TestHardening_ApprovalBoundToCommitAndArtifactHash(t *testing.T) {
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Approval binding check",
		Complexity:      domain.ComplexityTrivial,
		ProviderID:      "mock",
		RequireApproval: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForState(t, st, task.ID, domain.StateAwaitingApproval, 15*time.Second)
	evList, err := st.ListEvidence(ctx, task.ID)
	if err != nil || len(evList) == 0 {
		t.Fatalf("expected evidence, got %+v err=%v", evList, err)
	}

	if _, err := eng.ApproveTaskBound(ctx, awaiting.ID, "wrongsha", evList[0].ArtifactHash, "op", "bad commit"); !errors.Is(err, store.ErrApprovalMismatch) {
		t.Fatalf("expected ErrApprovalMismatch for commit mismatch, got %v", err)
	}
	if _, err := eng.ApproveTaskBound(ctx, awaiting.ID, awaiting.BaselineCommit, "wronghash", "op", "bad artifact"); !errors.Is(err, store.ErrApprovalMismatch) {
		t.Fatalf("expected ErrApprovalMismatch for artifact mismatch, got %v", err)
	}
	completed, err := eng.ApproveTaskBound(ctx, awaiting.ID, awaiting.BaselineCommit, evList[0].ArtifactHash, "op", "exact match")
	if err != nil || completed.State != domain.StateCompleted {
		t.Fatalf("expected COMPLETED on exact bound approval, got %+v err=%v", completed, err)
	}
}

func TestHardening_CrossProviderIdentityIsolation(t *testing.T) {
	codexSim := provider.NewNamedMockProvider("sublead-codex-sim")
	agySim := provider.NewNamedMockProvider("sublead-agy-sim")
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider(), codexSim, agySim)
	ctx := context.Background()

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Cross-provider Sublead A/B identity isolation",
		Complexity:         domain.ComplexityStandard,
		ProviderID:         "mock",
		SubleadAProviderID: "sublead-codex-sim",
		SubleadBProviderID: "sublead-agy-sim",
		SubleadAAccountID:  "acct-codex-1",
		SubleadBAccountID:  "acct-agy-1",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	waitForState(t, st, task.ID, domain.StateCompleted, 15*time.Second)

	subs, err := st.ListSubmissions(ctx, task.ID)
	if err != nil || len(subs) < 2 {
		t.Fatalf("expected at least 2 Sublead submissions, got %+v err=%v", subs, err)
	}
	seenProv := make(map[domain.AgentRole]string)
	for _, s := range subs {
		seenProv[s.AgentRole] = s.ProviderID
	}
	if seenProv[domain.RoleSubleadA] != "sublead-codex-sim" || seenProv[domain.RoleSubleadB] != "sublead-agy-sim" {
		t.Fatalf("expected distinct provider assignments preserved, got %+v", seenProv)
	}

	telRaw, err := st.GetLatestDebateTelemetry(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(telRaw, "sublead-codex-sim") || !strings.Contains(telRaw, "sublead-agy-sim") {
		t.Fatalf("expected both Sublead providers in telemetry: %s", telRaw)
	}
}

func mustControlRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(b)
}
