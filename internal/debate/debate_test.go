package debate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

func setupDebateEnv(t *testing.T) (*store.SQLiteStore, provider.ComputeProvider, string, domain.Project, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/debatetest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	calcContent := "package debatetest\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "calc.go"), []byte(calcContent), 0o644); err != nil {
		t.Fatal(err)
	}
	testContent := "package debatetest\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"bad\")\n\t}\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "calc_test.go"), []byte(testContent), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][]string{
		{"git", "-C", repoDir, "init", "-b", "main"},
		{"git", "-C", repoDir, "config", "user.name", "HAISE Test"},
		{"git", "-C", repoDir, "config", "user.email", "haise@example.com"},
		{"git", "-C", repoDir, "add", "."},
		{"git", "-C", repoDir, "commit", "-m", "init"},
	} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", c, err, string(out))
		}
	}
	baseSHA, err := provider.ResolveBaselineCommit(context.Background(), repoDir)
	if err != nil {
		t.Fatal(err)
	}

	proj, err := st.CreateProject(context.Background(), domain.Project{
		Name:          "debate-proj",
		RepoPath:      repoDir,
		DefaultBranch: "main",
		VerifyCommand: "go test ./...",
	})
	if err != nil {
		t.Fatal(err)
	}
	compute := provider.NewLocalComputeProvider("node-debate-test", dataDir)
	return st, compute, repoDir, proj, baseSHA
}

func submitAndLeaseAnalyzing(t *testing.T, st *store.SQLiteStore, proj domain.Project, baseSHA string, task domain.Task) domain.Task {
	t.Helper()
	ctx := context.Background()
	task.ProjectID = proj.ID
	if task.Title == "" {
		task.Title = "Debate test task"
	}
	if task.Complexity == "" {
		task.Complexity = domain.ComplexityComplex
	}
	if task.ProviderID == "" {
		task.ProviderID = "mock"
	}
	created, _, err := st.SubmitTask(ctx, task, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTaskUnfenced(ctx, created.ID, domain.StateValidating, "test", "validate", nil); err != nil {
		t.Fatal(err)
	}
	queued, err := st.TransitionTaskUnfenced(ctx, created.ID, domain.StateQueued, "test", "ready", func(tk *domain.Task) {
		tk.BaselineCommit = baseSHA
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, err := st.AcquireTaskLease(ctx, queued.ID, "worker-debate", time.Minute, domain.StateAnalyzing)
	if err != nil {
		t.Fatal(err)
	}
	return leased
}

func TestP2_01_IndependentAnalysis(t *testing.T) {
	st, compute, repoDir, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()

	// Normal read-only Dual-Sublead run completes and keeps main repo untouched.
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{
		Title:              "Clean read-only analysis",
		Complexity:         domain.ComplexityStandard,
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
	})
	mockProv := provider.NewMockIntelligenceProvider()
	coord := NewCoordinator(st, compute, map[string]provider.IntelligenceProvider{"mock": mockProv}, "node-test", nil)
	res, err := coord.Run(ctx, proj, task, 1)
	if err != nil {
		t.Fatalf("clean read-only analysis failed: %v", err)
	}
	if !res.Decision.Accepted {
		t.Fatalf("expected accepted decision, got %+v", res.Decision)
	}

	// Mutating workspace during read-only analysis phase must fail the invariant check.
	mutSpec, _ := json.Marshal(provider.MockSpec{MutateOnAnalyze: true})
	mutTask := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{
		Title:              "Illegal mutation during analysis",
		Complexity:         domain.ComplexityComplex,
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		SpecPayload:        string(mutSpec),
	})
	_, err = coord.Run(ctx, proj, mutTask, 1)
	if err == nil || !strings.Contains(err.Error(), "violated read-only analysis invariant") {
		t.Fatalf("expected read-only violation error, got %v", err)
	}

	// Ensure baseline repo stays clean with zero untracked files.
	statusOut, err := exec.Command("git", "-C", repoDir, "status", "--porcelain").Output()
	if err != nil || strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf("expected clean baseline repo, got %q (err=%v)", string(statusOut), err)
	}
}

func TestP2_02_PrematureRevealRejected(t *testing.T) {
	st, _, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{Title: "Blind barrier"})

	hyp := EngineeringHypothesis{
		Version:        ContractVersion,
		TaskID:         task.ID,
		Attempt:        1,
		Round:          0,
		AgentRole:      domain.RoleSubleadA,
		ProviderID:     "mock",
		BaselineCommit: baseSHA,
		Summary:        "SUPER_SECRET_SUBLEAD_A_ANALYSIS",
	}
	canon, hash, err := CanonicalMarshal(hyp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: hash,
		PayloadJSON:     string(canon),
	}); err != nil {
		t.Fatal(err)
	}

	// Only Sublead A committed -> RevealRoundFenced must reject.
	if _, err := st.RevealRoundFenced(ctx, task.ID, 1, 0, task.LeaseToken); !errors.Is(err, store.ErrBlindedRevealBlocked) {
		t.Fatalf("expected ErrBlindedRevealBlocked, got %v", err)
	}

	// Both ListSubmissions and ListHypotheses must hide payload_json while blinded.
	subs, err := st.ListSubmissions(ctx, task.ID)
	if err != nil || len(subs) != 1 || subs[0].Revealed || subs[0].PayloadJSON != "" {
		t.Fatalf("expected blinded empty PayloadJSON in ListSubmissions, got %+v err=%v", subs, err)
	}
	hyps, err := st.ListHypotheses(ctx, task.ID)
	if err != nil || len(hyps) != 1 || hyps[0].Revealed || hyps[0].PayloadJSON != "" {
		t.Fatalf("expected blinded empty PayloadJSON in ListHypotheses, got %+v err=%v", hyps, err)
	}
}

func TestP2_03_InvalidCommitmentRejected(t *testing.T) {
	st, _, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{Title: "Invalid commitment"})

	payload := `{"summary":"sublead a"}`
	// Wrong SHA-256 commitment digest must fail.
	_, err := st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: strings.Repeat("0", 64),
		PayloadJSON:     payload,
	})
	if !errors.Is(err, store.ErrInvalidCommitment) {
		t.Fatalf("expected ErrInvalidCommitment for wrong sha256, got %v", err)
	}

	// Wrong baseline commit must fail.
	sum := sha256.Sum256([]byte(payload))
	validHash := hex.EncodeToString(sum[:])
	_, err = st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  "deadbeef",
		CanonicalSHA256: validHash,
		PayloadJSON:     payload,
	})
	if !errors.Is(err, store.ErrInvalidCommitment) {
		t.Fatalf("expected ErrInvalidCommitment for mismatched baseline, got %v", err)
	}

	// Commit valid submission, then try overwriting with different payload -> ErrImmutableSubmission.
	if _, err := st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: validHash,
		PayloadJSON:     payload,
	}); err != nil {
		t.Fatal(err)
	}
	payload2 := `{"summary":"tampered sublead a"}`
	sum2 := sha256.Sum256([]byte(payload2))
	_, err = st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: hex.EncodeToString(sum2[:]),
		PayloadJSON:     payload2,
	})
	if !errors.Is(err, store.ErrImmutableSubmission) {
		t.Fatalf("expected ErrImmutableSubmission on overwrite, got %v", err)
	}
}

func TestP2_04_SharedContextNoBlindLeak(t *testing.T) {
	st, _, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{Title: "No blind leak in events"})

	const secretMarker = "PRIVATE_HYPOTHESIS_MARKER_DO_NOT_LEAK"
	hyp := EngineeringHypothesis{
		Version:        ContractVersion,
		TaskID:         task.ID,
		Attempt:        1,
		Round:          0,
		AgentRole:      domain.RoleSubleadA,
		ProviderID:     "mock",
		BaselineCommit: baseSHA,
		Summary:        secretMarker,
	}
	canon, hash, _ := CanonicalMarshal(hyp)
	if _, err := st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: hash,
		PayloadJSON:     string(canon),
	}); err != nil {
		t.Fatal(err)
	}

	events, err := st.ListEventsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	foundCommitted := false
	for _, ev := range events {
		if strings.Contains(ev.PayloadJSON, secretMarker) {
			t.Fatalf("event %d (%s) leaked unrevealed submission payload: %s", ev.Seq, ev.Type, ev.PayloadJSON)
		}
		if ev.Type == "hypothesis.committed" && ev.TaskID == task.ID {
			foundCommitted = true
			if !strings.Contains(ev.PayloadJSON, hash) {
				t.Fatalf("expected commitment hash %s in event payload %s", hash, ev.PayloadJSON)
			}
		}
	}
	if !foundCommitted {
		t.Fatalf("expected hypothesis.committed event")
	}
}

func TestP2_05_ValidEvidenceAccepted(t *testing.T) {
	_, _, repoDir, _, baseSHA := setupDebateEnv(t)
	ctx := context.Background()

	calcBytes, err := os.ReadFile(filepath.Join(repoDir, "calc.go"))
	if err != nil {
		t.Fatal(err)
	}
	calcSum := sha256.Sum256(calcBytes)
	calcSHA := hex.EncodeToString(calcSum[:])

	hyp := &EngineeringHypothesis{
		Version:        ContractVersion,
		TaskID:         "task-valid",
		BaselineCommit: baseSHA,
		Claims: []TechnicalClaim{
			{
				ClaimID:    "c1",
				AuthorRole: domain.RoleSubleadA,
				Category:   "architecture",
				Target:     "calc.go",
				Statement:  "Add function exists at lines 3-5 of calc.go",
				Material:   true,
				Status:     ClaimRefuted, // Attempt to forge status must be recomputed.
				References: []EvidenceReference{{
					CommitSHA:      baseSHA,
					FilePath:       "calc.go",
					StartLine:      3,
					EndLine:        5,
					Symbol:         "Add",
					FileSHA256:     calcSHA,
					VerifiedStatus: ProvenanceFabricated,
				}},
			},
		},
	}

	ValidateHypothesisEvidence(ctx, repoDir, baseSHA, "task-valid", hyp, nil)
	if hyp.Claims[0].Status != ClaimSupported {
		t.Fatalf("expected ClaimSupported, got %s (ref=%+v)", hyp.Claims[0].Status, hyp.Claims[0].References[0])
	}
	if hyp.Claims[0].References[0].VerifiedStatus != ProvenanceValid {
		t.Fatalf("expected ProvenanceValid, got %s", hyp.Claims[0].References[0].VerifiedStatus)
	}
}

func TestP2_06_FabricatedEvidenceRejected(t *testing.T) {
	_, _, repoDir, _, baseSHA := setupDebateEnv(t)
	ctx := context.Background()

	hyp := &EngineeringHypothesis{
		Version:        ContractVersion,
		TaskID:         "task-fab",
		BaselineCommit: baseSHA,
		Claims: []TechnicalClaim{
			{
				ClaimID:   "missing-file",
				Statement: "Nonexistent file",
				Status:    ClaimSupported, // Forged status must be stripped.
				References: []EvidenceReference{{
					CommitSHA:      baseSHA,
					FilePath:       "does_not_exist.go",
					VerifiedStatus: ProvenanceValid,
				}},
			},
			{
				ClaimID:   "bad-lines",
				Statement: "Out of bounds lines",
				References: []EvidenceReference{{
					CommitSHA: baseSHA,
					FilePath:  "calc.go",
					StartLine: 1,
					EndLine:   999,
				}},
			},
			{
				ClaimID:   "missing-symbol",
				Statement: "Missing symbol",
				References: []EvidenceReference{{
					CommitSHA: baseSHA,
					FilePath:  "calc.go",
					StartLine: 1,
					EndLine:   5,
					Symbol:    "NonExistentFunc",
				}},
			},
			{
				ClaimID:   "wrong-sha",
				Statement: "Wrong file sha256",
				References: []EvidenceReference{{
					CommitSHA:  baseSHA,
					FilePath:   "calc.go",
					FileSHA256: strings.Repeat("a", 64),
				}},
			},
			{
				ClaimID:   "fake-artifact",
				Statement: "Fabricated test result ID",
				References: []EvidenceReference{{
					CommitSHA:    baseSHA,
					TestResultID: "ev-does-not-exist",
				}},
			},
		},
	}

	ValidateHypothesisEvidence(ctx, repoDir, baseSHA, "task-fab", hyp, nil)
	for _, c := range hyp.Claims {
		if c.Status != ClaimRefuted {
			t.Fatalf("expected fabricated claim %s to be ClaimRefuted, got %s (ref=%+v)", c.ClaimID, c.Status, c.References)
		}
		if c.References[0].VerifiedStatus != ProvenanceFabricated {
			t.Fatalf("expected claim %s ref ProvenanceFabricated, got %s", c.ClaimID, c.References[0].VerifiedStatus)
		}
	}
}

func TestP2_07_StaleRepoRefRejected(t *testing.T) {
	_, _, repoDir, _, baseSHA := setupDebateEnv(t)
	hyp := &EngineeringHypothesis{
		Version:        ContractVersion,
		TaskID:         "task-stale",
		BaselineCommit: baseSHA,
		Claims: []TechnicalClaim{{
			ClaimID:   "stale-ref",
			Statement: "Cites old commit",
			Status:    ClaimSupported,
			References: []EvidenceReference{{
				CommitSHA: "0000000000000000000000000000000000000000",
				FilePath:  "calc.go",
				Symbol:    "Add",
			}},
		}},
	}
	ValidateHypothesisEvidence(context.Background(), repoDir, baseSHA, "task-stale", hyp, nil)
	if hyp.Claims[0].Status != ClaimRefuted || hyp.Claims[0].References[0].VerifiedStatus != ProvenanceStale {
		t.Fatalf("expected ClaimRefuted + ProvenanceStale, got status=%s prov=%s", hyp.Claims[0].Status, hyp.Claims[0].References[0].VerifiedStatus)
	}
}

func TestP2_08_AgreementWithoutEvidenceRejected(t *testing.T) {
	subA := &EngineeringHypothesis{
		Version:       ContractVersion,
		AgentRole:     domain.RoleSubleadA,
		AgreeWithPeer: true,
		Claims: []TechnicalClaim{{
			ClaimID:   "unverified-a",
			Statement: "Trust me it works",
			Status:    ClaimUnverified,
		}},
		ProposedPlan: &ProposedEditPlan{
			PlanID:               "plan-ungrounded",
			Objectives:           []string{"Do thing"},
			ExplicitRequirements: []string{"Req 1"},
			Tasks:                []ProposedPlanTask{{ID: "t1", Title: "Edit", OwnedFiles: []string{"calc.go"}, AcceptanceTests: []string{"TestAdd"}}},
		},
	}
	subB := &EngineeringHypothesis{
		Version:       ContractVersion,
		AgentRole:     domain.RoleSubleadB,
		AgreeWithPeer: true,
		Claims: []TechnicalClaim{{
			ClaimID:   "unverified-b",
			Statement: "I agree without evidence",
			Status:    ClaimUnverified,
		}},
	}
	summary := ReconcileCrossRoundClaims([]*EngineeringHypothesis{subA, subB}, nil, nil)
	dec, err := SynthesizeAndValidatePlan(domain.Task{ID: "task-consensus-no-ev"}, 1, []*EngineeringHypothesis{subA, subB}, summary, time.Now())
	if err == nil || dec.Accepted || dec.Outcome != "ESCALATED_INSUFFICIENT_EVIDENCE" || !dec.ConsensusReached {
		t.Fatalf("expected anti-false-consensus rejection, got dec=%+v err=%v", dec, err)
	}
}

func TestP2_09_ConflictingHypothesesTriggerVerification(t *testing.T) {
	st, compute, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()

	scripts := map[string]json.RawMessage{
		"sublead_a:0": mustRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Add passes baseline",
			"claims": []map[string]any{{
				"claim_id":   "cA",
				"category":   "architecture",
				"target":     "calc.go",
				"statement":  "Add passes baseline tests",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}},
			}},
			"proposed_plan": map[string]any{
				"plan_id":               "p1",
				"objectives":            []string{"Add Sub"},
				"explicit_requirements": []string{"go test ./..."},
				"tasks":                 []map[string]any{{"id": "t1", "title": "Edit calc", "owned_files": []string{"calc.go"}, "acceptance_tests": []string{"TestAdd"}}},
			},
			"agree_with_peer": false,
		}),
		"sublead_b:0": mustRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Challenge Add and request test execution",
			"claims": []map[string]any{{
				"claim_id":   "cB",
				"category":   "architecture",
				"target":     "calc.go",
				"statement":  "Add behavior requires runtime test execution",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}},
			}},
			"challenges": []map[string]any{{
				"challenge_id":    "ch1",
				"challenger_role": "sublead_b",
				"target_claim_id": "cA",
				"severity":        "blocking",
				"rationale":       "Execute go test at baseline",
				"resolved":        false,
			}},
			"verification_requests": []map[string]any{{
				"request_id":       "vr1",
				"requested_by":     "sublead_b",
				"target_claim_id":  "cA",
				"command":          "go test ./...",
				"expected_outcome": "exit_zero",
				"rationale":        "Verify TestAdd at baseline",
			}},
			"agree_with_peer": false,
		}),
		"sublead_a:1": mustRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Verified",
			"claims": []map[string]any{{
				"claim_id":   "cA",
				"category":   "architecture",
				"target":     "calc.go",
				"statement":  "Add passes baseline tests",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}},
			}},
			"proposed_plan": map[string]any{
				"plan_id":               "p1",
				"objectives":            []string{"Add Sub"},
				"explicit_requirements": []string{"go test ./..."},
				"tasks":                 []map[string]any{{"id": "t1", "title": "Edit calc", "owned_files": []string{"calc.go"}, "acceptance_tests": []string{"TestAdd"}}},
			},
			"agree_with_peer": true,
		}),
		"sublead_b:1": mustRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Settled by verification",
			"claims": []map[string]any{{
				"claim_id":   "cB",
				"category":   "architecture",
				"target":     "calc.go",
				"statement":  "Add passes baseline tests",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}},
			}},
			"challenges": []map[string]any{{
				"challenge_id":    "ch1",
				"challenger_role": "sublead_b",
				"target_claim_id": "cA",
				"severity":        "blocking",
				"rationale":       "Resolved by vr1",
				"resolved":        true,
			}},
			"agree_with_peer": true,
		}),
	}
	specBytes, _ := json.Marshal(provider.MockSpec{SubleadScripts: scripts})
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{
		Title:              "Conflict resolved by verification",
		Complexity:         domain.ComplexityComplex,
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		SpecPayload:        string(specBytes),
	})

	coord := NewCoordinator(st, compute, map[string]provider.IntelligenceProvider{"mock": provider.NewMockIntelligenceProvider()}, "node-test", nil)
	res, err := coord.Run(ctx, proj, task, 1)
	if err != nil {
		t.Fatalf("coordinator Run failed: %v", err)
	}
	if !res.Decision.Accepted || res.Telemetry.VerificationActions < 1 || res.Telemetry.DebateRounds < 1 {
		t.Fatalf("expected verification settlement and plan acceptance, got decision=%+v telemetry=%+v", res.Decision, res.Telemetry)
	}
	evList, err := st.ListEvidence(ctx, task.ID)
	if err != nil || len(evList) == 0 || !evList[0].Verified || evList[0].Step != "debate_verify_r0" {
		t.Fatalf("expected persisted debate_verify_r0 evidence, got %+v err=%v", evList, err)
	}
}

func TestP2_10_RepeatedDebateTerminates(t *testing.T) {
	st, compute, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()

	// Identical claim & unresolved challenge repeated across rounds -> repeated_arguments_no_progress halt.
	scripts := map[string]json.RawMessage{
		"sublead_a": mustRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Repeated claim A",
			"claims": []map[string]any{{
				"claim_id":   "cA",
				"category":   "architecture",
				"target":     "calc.go",
				"statement":  "Static assertion A",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}},
			}},
			"agree_with_peer": false,
		}),
		"sublead_b": mustRawJSON(t, map[string]any{
			"version": "haise.p2.v1",
			"summary": "Repeated objection B",
			"claims": []map[string]any{{
				"claim_id":   "cB",
				"category":   "architecture",
				"target":     "calc.go",
				"statement":  "Different assertion B",
				"material":   true,
				"references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}},
			}},
			"challenges": []map[string]any{{
				"challenge_id":    "ch-loop",
				"challenger_role": "sublead_b",
				"target_claim_id": "cA",
				"severity":        "blocking",
				"rationale":       "Repeating exact same challenge",
				"resolved":        false,
			}},
			"agree_with_peer": false,
		}),
	}
	specBytes, _ := json.Marshal(provider.MockSpec{SubleadScripts: scripts})
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{
		Title:              "Looping debate",
		Complexity:         domain.ComplexityComplex,
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		MaxDebateRounds:    5,
		MaxProviderCalls:   14,
		SpecPayload:        string(specBytes),
	})

	coord := NewCoordinator(st, compute, map[string]provider.IntelligenceProvider{"mock": provider.NewMockIntelligenceProvider()}, "node-test", nil)
	res, err := coord.Run(ctx, proj, task, 1)
	if err != nil {
		t.Fatalf("coordinator Run failed: %v", err)
	}
	if res.Decision.Outcome != "ESCALATED_NO_PROGRESS" || !res.Decision.Escalate {
		t.Fatalf("expected ESCALATED_NO_PROGRESS on repeated no-progress debate, got %+v", res.Decision)
	}
	if res.Telemetry.DebateRounds != 1 {
		t.Fatalf("expected early halt after round 1, got rounds=%d", res.Telemetry.DebateRounds)
	}
}

func TestP2_11_MaxDebateRoundsEnforced(t *testing.T) {
	st, compute, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()

	scripts := map[string]json.RawMessage{
		"sublead_a": mustRawJSON(t, map[string]any{
			"version":         "haise.p2.v1",
			"summary":         "A disagrees",
			"claims":          []map[string]any{{"claim_id": "cA", "category": "architecture", "target": "calc.go", "statement": "Claim A", "material": true, "references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc.go", "symbol": "Add"}}}},
			"agree_with_peer": false,
		}),
		"sublead_b": mustRawJSON(t, map[string]any{
			"version":         "haise.p2.v1",
			"summary":         "B disagrees",
			"claims":          []map[string]any{{"claim_id": "cB", "category": "architecture", "target": "calc.go", "statement": "Claim B", "material": true, "references": []map[string]any{{"commit_sha": "__BASELINE__", "file_path": "calc_test.go", "symbol": "TestAdd"}}}},
			"challenges":      []map[string]any{{"challenge_id": "ch1", "challenger_role": "sublead_b", "target_claim_id": "cA", "severity": "blocking", "rationale": "Disagree", "resolved": false}},
			"agree_with_peer": false,
		}),
	}
	specBytes, _ := json.Marshal(provider.MockSpec{SubleadScripts: scripts})

	// Enforce MaxDebateRounds=1 (Round 0 + 1 debate round = 4 calls total).
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{
		Title:              "Bounded max rounds",
		Complexity:         domain.ComplexityComplex,
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		MaxDebateRounds:    1,
		MaxProviderCalls:   10,
		SpecPayload:        string(specBytes),
	})
	coord := NewCoordinator(st, compute, map[string]provider.IntelligenceProvider{"mock": provider.NewMockIntelligenceProvider()}, "node-test", nil)
	res, err := coord.Run(ctx, proj, task, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Telemetry.DebateRounds > 1 || res.Telemetry.ProviderCalls > 4 {
		t.Fatalf("expected DebateRounds<=1 and ProviderCalls<=4, got %+v", res.Telemetry)
	}

	// Enforce MaxProviderCalls=2 (only Round 0 executes, debate loop stops immediately).
	task2 := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{
		Title:              "Bounded max provider calls",
		Complexity:         domain.ComplexityComplex,
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		MaxDebateRounds:    3,
		MaxProviderCalls:   2,
		SpecPayload:        string(specBytes),
	})
	res2, err := coord.Run(ctx, proj, task2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Telemetry.ProviderCalls != 2 || res2.Telemetry.DebateRounds != 0 {
		t.Fatalf("expected ProviderCalls=2 and DebateRounds=0 under tight call budget, got %+v", res2.Telemetry)
	}
}

func TestP2_13_DuplicateSubmissionIdempotent(t *testing.T) {
	st, _, _, proj, baseSHA := setupDebateEnv(t)
	ctx := context.Background()
	task := submitAndLeaseAnalyzing(t, st, proj, baseSHA, domain.Task{Title: "Idempotent submission"})

	hyp := EngineeringHypothesis{
		Version:        ContractVersion,
		TaskID:         task.ID,
		Attempt:        1,
		Round:          0,
		AgentRole:      domain.RoleSubleadA,
		ProviderID:     "mock",
		BaselineCommit: baseSHA,
		Summary:        "Same canonical payload",
	}
	canon, hash, _ := CanonicalMarshal(hyp)
	sub1, err := st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: hash,
		PayloadJSON:     string(canon),
	})
	if err != nil {
		t.Fatal(err)
	}
	sub2, err := st.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
		TaskID:          task.ID,
		Attempt:         1,
		Round:           0,
		AgentRole:       domain.RoleSubleadA,
		ProviderID:      "mock",
		BaselineCommit:  baseSHA,
		CanonicalSHA256: hash,
		PayloadJSON:     string(canon),
	})
	if err != nil {
		t.Fatalf("duplicate identical submission failed: %v", err)
	}
	if sub1.ID != sub2.ID {
		t.Fatalf("expected same row ID on idempotent resubmit, got %s != %s", sub1.ID, sub2.ID)
	}
	rows, err := st.ListRoundSubmissions(ctx, task.ID, 1, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected exactly 1 submission row, got %+v err=%v", rows, err)
	}
}

func TestP2_16_InvalidDependencyCycleRejected(t *testing.T) {
	supported := ValidationSummary{SupportedCount: 1}
	makeSub := func(plan *ProposedEditPlan) []*EngineeringHypothesis {
		return []*EngineeringHypothesis{{
			Version:   ContractVersion,
			AgentRole: domain.RoleSubleadA,
			Claims: []TechnicalClaim{{
				ClaimID: "c1",
				Status:  ClaimSupported,
			}},
			ProposedPlan: plan,
		}}
	}

	cases := []struct {
		name string
		plan *ProposedEditPlan
	}{
		{
			name: "cycle",
			plan: &ProposedEditPlan{
				PlanID:               "cycle-plan",
				Objectives:           []string{"Cycle"},
				ExplicitRequirements: []string{"Req"},
				Tasks: []ProposedPlanTask{
					{ID: "t1", Title: "A", OwnedFiles: []string{"a.go"}, DependsOn: []string{"t2"}, AcceptanceTests: []string{"TestA"}},
					{ID: "t2", Title: "B", OwnedFiles: []string{"b.go"}, DependsOn: []string{"t1"}, AcceptanceTests: []string{"TestB"}},
				},
			},
		},
		{
			name: "unknown_dep",
			plan: &ProposedEditPlan{
				PlanID:               "unknown-dep",
				Objectives:           []string{"Unknown"},
				ExplicitRequirements: []string{"Req"},
				Tasks: []ProposedPlanTask{
					{ID: "t1", Title: "A", OwnedFiles: []string{"a.go"}, DependsOn: []string{"missing"}, AcceptanceTests: []string{"TestA"}},
				},
			},
		},
		{
			name: "missing_acceptance_tests",
			plan: &ProposedEditPlan{
				PlanID:               "no-tests",
				Objectives:           []string{"No tests"},
				ExplicitRequirements: []string{"Req"},
				Tasks: []ProposedPlanTask{
					{ID: "t1", Title: "A", OwnedFiles: []string{"a.go"}, AcceptanceTests: nil},
				},
			},
		},
		{
			name: "concurrent_file_conflict",
			plan: &ProposedEditPlan{
				PlanID:               "file-conflict",
				Objectives:           []string{"Conflict"},
				ExplicitRequirements: []string{"Req"},
				Tasks: []ProposedPlanTask{
					{ID: "t1", Title: "A", OwnedFiles: []string{"shared.go"}, AcceptanceTests: []string{"TestA"}},
					{ID: "t2", Title: "B", OwnedFiles: []string{"shared.go"}, AcceptanceTests: []string{"TestB"}},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := SynthesizeAndValidatePlan(domain.Task{ID: "task-" + tc.name}, 1, makeSub(tc.plan), supported, time.Now())
			if err == nil || dec.Accepted || dec.Outcome != "ESCALATED_INVALID_PLAN" {
				t.Fatalf("expected ESCALATED_INVALID_PLAN for %s, got dec=%+v err=%v", tc.name, dec, err)
			}
		})
	}
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(b)
}
