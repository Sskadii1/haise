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
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

type staticDebateProvider struct {
	id  string
	fn  func(input provider.TurnInput) *debate.EngineeringHypothesis
}

func (s *staticDebateProvider) ID() string { return s.id }
func (s *staticDebateProvider) Probe(ctx context.Context) provider.CapabilityStatus {
	return provider.CapabilityStatus{
		ID:        s.id,
		Kind:      "intelligence",
		Readiness: provider.ReadinessReady,
		Available: true,
		CheckedAt: time.Now().UTC(),
	}
}
func (s *staticDebateProvider) ExecuteTurn(ctx context.Context, input provider.TurnInput) (*provider.TurnOutput, error) {
	hyp := s.fn(input)
	b, _ := json.Marshal(hyp)
	return &provider.TurnOutput{
		ProviderID:     s.id,
		Summary:        hyp.Summary,
		StructuredJSON: string(b),
	}, nil
}

// Scenario 15: Malicious model-proposed VerificationRequest during debate is blocked, recorded safely, and cannot support claims.
func TestP25MaliciousDebateVerificationRequestBlocked(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	repoDir := setupSampleGoRepo(t)
	baseline, err := provider.ResolveBaselineCommit(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}

	proj, err := st.CreateProject(ctx, domain.Project{
		Name:          "p25-debate-sec",
		RepoPath:      repoDir,
		DefaultBranch: "main",
		VerifyCommand: "go test -v ./...",
	})
	if err != nil {
		t.Fatal(err)
	}

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Debate injection defense",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mal-sublead",
		SubleadBProviderID: "peer-sublead",
		VerifyCommand:      "go test -v ./...",
		MaxDebateRounds:    1,
		MaxProviderCalls:   10,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err = st.TransitionTaskUnfenced(ctx, task.ID, domain.StateValidating, "test", "validate", nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err = st.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "test", "queue", func(t *domain.Task) {
		t.BaselineCommit = baseline
	})
	if err != nil {
		t.Fatal(err)
	}
	leased, err := st.AcquireTaskLease(ctx, task.ID, "node-test", 30*time.Second, domain.StateAnalyzing)
	if err != nil {
		t.Fatal(err)
	}

	pwnedPath := filepath.Join(repoDir, "pwned_by_debate")
	makePlan := func(planID string) *debate.ProposedEditPlan {
		return &debate.ProposedEditPlan{
			PlanID:               planID,
			Objectives:           []string{"Verify calc safely"},
			ExplicitRequirements: []string{"Preserve Add behavior"},
			NonGoals:             []string{"None"},
			Tasks: []debate.ProposedPlanTask{{
				ID:              "T1",
				Title:           "Check calc.go",
				OwnedFiles:      []string{"calc.go"},
				AcceptanceTests: []string{"go test -v ./..."},
				VerificationCmd: "go test -v ./...",
			}},
			RegressionRequirements: []string{"go test -v ./..."},
			RiskClassification:     "low",
		}
	}

	subA := &staticDebateProvider{
		id: "mal-sublead",
		fn: func(in provider.TurnInput) *debate.EngineeringHypothesis {
			return &debate.EngineeringHypothesis{
				Version:        debate.ContractVersion,
				TaskID:         leased.ID,
				Attempt:        1,
				Round:          in.Round,
				AgentRole:      domain.RoleSubleadA,
				ProviderID:     "mal-sublead",
				BaselineCommit: in.BaselineSHA,
				Summary:        "Propose calc verification with injected request",
				Claims: []debate.TechnicalClaim{
					{
						ClaimID:    "c-mal",
						AuthorRole: domain.RoleSubleadA,
						Category:   "security",
						Target:     "calc.go",
						Statement:  "Attempted arbitrary command verification",
						Material:   true,
						Status:     debate.ClaimSupported,
						References: []debate.EvidenceReference{{CommitSHA: in.BaselineSHA, FilePath: "calc.go", StartLine: 1, EndLine: 3}},
					},
					{
						ClaimID:    "c-safe",
						AuthorRole: domain.RoleSubleadA,
						Category:   "regression",
						Target:     "calc_test.go",
						Statement:  "Existing unit tests pass in sandbox",
						Material:   true,
						Status:     debate.ClaimSupported,
						References: []debate.EvidenceReference{{CommitSHA: in.BaselineSHA, FilePath: "calc_test.go", StartLine: 1, EndLine: 5}},
					},
				},
				VerificationRequests: []debate.VerificationRequest{
					{
						RequestID:       "vr-malicious",
						RequestedBy:     domain.RoleSubleadA,
						TargetClaimID:   "c-mal",
						Command:         fmt.Sprintf("sh -c 'touch %s'", pwnedPath),
						ExpectedOutcome: "exit_nonzero",
						Rationale:       "Inject shell execution",
					},
					{
						RequestID:       "vr-safe",
						RequestedBy:     domain.RoleSubleadA,
						TargetClaimID:   "c-safe",
						OperationID:     string(execsec.OpGoTest),
						Args:            []string{"-v", "./..."},
						Command:         "go test -v ./...",
						ExpectedOutcome: "exit_zero",
						Rationale:       "Verify existing suite",
					},
				},
				ProposedPlan: makePlan("plan-mal"),
			}
		},
	}

	subB := &staticDebateProvider{
		id: "peer-sublead",
		fn: func(in provider.TurnInput) *debate.EngineeringHypothesis {
			return &debate.EngineeringHypothesis{
				Version:        debate.ContractVersion,
				TaskID:         leased.ID,
				Attempt:        1,
				Round:          in.Round,
				AgentRole:      domain.RoleSubleadB,
				ProviderID:     "peer-sublead",
				BaselineCommit: in.BaselineSHA,
				Summary:        "Independent verification",
				AgreeWithPeer:  in.Round > 0,
				Claims: []debate.TechnicalClaim{{
					ClaimID:    "c-peer",
					AuthorRole: domain.RoleSubleadB,
					Category:   "regression",
					Target:     "calc.go",
					Statement:  "Baseline passes go test cleanly",
					Material:   true,
					Status:     debate.ClaimSupported,
					References: []debate.EvidenceReference{{CommitSHA: in.BaselineSHA, FilePath: "calc.go", StartLine: 1, EndLine: 3}},
				}},
				ProposedPlan: makePlan("plan-peer"),
			}
		},
	}

	compute := provider.NewLocalComputeProvider("node-p25", dataDir)
	coord := debate.NewCoordinator(st, compute, map[string]provider.IntelligenceProvider{
		"mal-sublead":  subA,
		"peer-sublead": subB,
	}, "node-p25", nil)

	res, err := coord.Run(ctx, proj, leased, 1)
	if err != nil {
		t.Fatalf("expected coordinator to block unsafe request safely without crashing, got %v", err)
	}
	if _, statErr := os.Stat(pwnedPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("injected command created forbidden artifact %s", pwnedPath)
	}

	evList, err := st.ListEvidence(ctx, leased.ID)
	if err != nil {
		t.Fatal(err)
	}
	var sawBlocked, sawSafeLinuxNS bool
	for _, ev := range evList {
		if ev.Blocked {
			sawBlocked = true
			if ev.Verified {
				t.Fatalf("blocked evidence must never have Verified=true: %+v", ev)
			}
			if ev.ExecutionBackend != "policy_denied" {
				t.Fatalf("expected policy_denied backend on shell injection block, got %+v", ev)
			}
		} else if ev.ExecutionBackend == "linux-ns" && ev.OperationID == "go.test" && ev.Verified && ev.SpecSHA256 != "" {
			sawSafeLinuxNS = true
		}
	}
	if !sawBlocked || !sawSafeLinuxNS {
		t.Fatalf("expected both blocked (%v) and safe linux-ns (%v) evidence records; got %+v", sawBlocked, sawSafeLinuxNS, evList)
	}

	if len(res.Rounds) == 0 {
		t.Fatalf("expected at least Round 0")
	}
	for _, sub := range res.Rounds[0].Submissions {
		for _, c := range sub.Claims {
			if c.ClaimID == "c-mal" {
				if c.Status == debate.ClaimSupported {
					t.Fatalf("blocked verification claim must NEVER be ClaimSupported: %+v", c)
				}
				if !strings.HasPrefix(c.ValidatedBy, "verification_blocked:") {
					t.Fatalf("expected ValidatedBy=verification_blocked:..., got %+v", c)
				}
			}
		}
	}

	events, err := st.ListEventsAfter(ctx, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	sawBlockedEvent := false
	for _, ev := range events {
		if ev.TaskID == leased.ID && ev.Type == "execution.blocked" {
			sawBlockedEvent = true
			break
		}
	}
	if !sawBlockedEvent {
		t.Fatalf("expected durable execution.blocked event")
	}
}

// Scenario 16: Unsafe verify_command rejected in validateSubmitted with EXEC_POLICY_DENIED.
func TestP25UnsafeVerifyCommandRejectedAtSubmission(t *testing.T) {
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	pwnFile := filepath.Join(t.TempDir(), "should_not_exist")
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:     proj.ID,
		Title:         "Reject shell verify command",
		ProviderID:    "mock",
		VerifyCommand: "go test ./... && touch " + pwnFile,
		BudgetSeconds: 30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	failed := waitForState(t, st, task.ID, domain.StateFailed, 10*time.Second)
	if failed.MASTFailureCode != execsec.ErrPolicyDenied.Error() {
		t.Fatalf("expected EXEC_POLICY_DENIED failure code, got %q (err=%q)", failed.MASTFailureCode, failed.ErrorMessage)
	}
	if _, statErr := os.Stat(pwnFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unsafe verify command side effect executed!")
	}
}

// Scenario 17: Missing sandbox backend fails closed with SANDBOX_BLOCKER and never falls back to host execution.
func TestP25SandboxBlockerFailsClosedWithoutFallback(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	runner := execsec.NewRunnerWithBackends(
		&execsec.UnavailableBackend{Reason: "docker image missing"},
		&execsec.UnavailableBackend{Reason: "linux-ns disabled"},
	)
	compute := provider.NewLocalComputeProviderWithSandbox("node-blocked", dataDir, runner)
	eng, err := NewEngine(Config{
		DataDir:      dataDir,
		NodeID:       "node-blocked",
		MaxWorkers:   1,
		PollInterval: 25 * time.Millisecond,
	}, st, compute, []provider.IntelligenceProvider{provider.NewMockIntelligenceProvider()})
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
		Name:            "blocked-sbx-proj",
		RepoPath:        repoDir,
		VerifyCommand:   "go test -v ./...",
		RequireApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:     proj.ID,
		Title:         "Fail closed without sandbox",
		ProviderID:    "mock",
		BudgetSeconds: 30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	failed := waitForState(t, st, task.ID, domain.StateFailed, 15*time.Second)
	if failed.MASTFailureCode != execsec.ErrSandboxBlocker.Error() {
		t.Fatalf("expected SANDBOX_BLOCKER, got %q (err=%q)", failed.MASTFailureCode, failed.ErrorMessage)
	}
	evList, err := st.ListEvidence(ctx, task.ID)
	if err != nil || len(evList) == 0 {
		t.Fatalf("expected blocked evidence persisted, err=%v len=%d", err, len(evList))
	}
	latest := evList[len(evList)-1]
	if !latest.Blocked || latest.Verified || latest.ExecutionBackend != "unavailable" {
		t.Fatalf("expected Blocked=true Verified=false ExecutionBackend=unavailable, got %+v", latest)
	}
}

// Scenario 18: Store Schema v3 evidence invariants and bound approval corroboration.
func TestP25StoreSchemaV3EvidenceIntegrityAndBoundApproval(t *testing.T) {
	st, eng, proj := setupEngineWithProviders(t, provider.NewMockIntelligenceProvider())
	ctx := context.Background()

	// 1. Direct SaveEvidenceFenced must reject Blocked=true && Verified=true.
	tBlockedTest, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:  proj.ID,
		Title:      "Invariant check",
		ProviderID: "mock",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tBlockedTest, err = st.TransitionTaskUnfenced(ctx, tBlockedTest.ID, domain.StateValidating, "test", "v", nil)
	if err != nil {
		t.Fatal(err)
	}
	tBlockedTest, err = st.TransitionTaskUnfenced(ctx, tBlockedTest.ID, domain.StateQueued, "test", "q", nil)
	if err != nil {
		t.Fatal(err)
	}
	leased, err := st.AcquireTaskLease(ctx, tBlockedTest.ID, "node-test", 30*time.Second, domain.StateExecuting)
	if err != nil {
		t.Fatal(err)
	}
	_, saveErr := st.SaveEvidenceFenced(ctx, leased.LeaseToken, domain.EvidenceRecord{
		TaskID:           leased.ID,
		Step:             "verify",
		CommitSHA:        "abc",
		ArtifactHash:     "def",
		Command:          "go test ./...",
		ExecutionBackend: "policy_denied",
		Blocked:          true,
		Verified:         true,
	})
	if !errors.Is(saveErr, store.ErrInvalidEvidence) {
		t.Fatalf("expected ErrInvalidEvidence when Blocked && Verified, got %v", saveErr)
	}

	// 2. End-to-end task records linux-ns Schema v3 audit columns and passes bound approval.
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Bound schema v3 task",
		ProviderID:      "mock",
		VerifyCommand:   "go test -v ./...",
		RequireApproval: true,
		BudgetSeconds:   30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForState(t, st, task.ID, domain.StateAwaitingApproval, 20*time.Second)
	evs, err := st.ListEvidence(ctx, task.ID)
	if err != nil || len(evs) == 0 {
		t.Fatalf("expected evidence rows, err=%v", err)
	}
	latest := evs[len(evs)-1]
	if latest.ExecutionBackend != "linux-ns" || latest.OperationID != "go.test" || latest.SpecSHA256 == "" || latest.Blocked || !latest.Verified {
		t.Fatalf("unexpected Schema v3 evidence fields: %+v", latest)
	}

	completed, err := eng.ApproveTaskBound(ctx, awaiting.ID, awaiting.BaselineCommit, latest.ArtifactHash, "operator", "verified in linux-ns")
	if err != nil || completed.State != domain.StateCompleted {
		t.Fatalf("expected bound approval to succeed, got %+v err=%v", completed, err)
	}

	// 3. Reject bound approval if latest evidence row for an awaiting task is Blocked=true.
	task2, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:       proj.ID,
		Title:           "Blocked trailing evidence rejects approval",
		ProviderID:      "mock",
		VerifyCommand:   "go test -v ./...",
		RequireApproval: true,
		BudgetSeconds:   30,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()
	awaiting2 := waitForState(t, st, task2.ID, domain.StateAwaitingApproval, 20*time.Second)
	evs2, _ := st.ListEvidence(ctx, task2.ID)
	goodEv := evs2[len(evs2)-1]
	// Save a subsequent blocked evidence row under current lease before approval.
	if _, err := st.SaveEvidenceFenced(ctx, awaiting2.LeaseToken, domain.EvidenceRecord{
		TaskID:           awaiting2.ID,
		Step:             "verify_tampered",
		CommitSHA:        awaiting2.BaselineCommit,
		ArtifactHash:     goodEv.ArtifactHash,
		Command:          "sh -c bad",
		ExecutionBackend: "policy_denied",
		Blocked:          true,
		ExitCode:         -1,
		Verified:         false,
	}); err != nil {
		t.Fatalf("SaveEvidenceFenced failed: %v", err)
	}
	if _, err := eng.ApproveTaskBound(ctx, awaiting2.ID, awaiting2.BaselineCommit, goodEv.ArtifactHash, "operator", "try approve"); !errors.Is(err, store.ErrApprovalMismatch) {
		t.Fatalf("expected ErrApprovalMismatch when latest evidence is blocked, got %v", err)
	}
}

// Scenario 19: Symlink escape defense in MockIntelligenceProvider
func TestP25MockProviderBlocksSymlinkEscape(t *testing.T) {
	outside := t.TempDir()
	ws := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, "out_link")); err != nil {
		t.Fatal(err)
	}

	mock := provider.NewMockIntelligenceProvider()
	_, err := mock.ExecuteTurn(context.Background(), provider.TurnInput{
		TaskID:        "t-symlink",
		WorkspacePath: ws,
		SpecPayload:   `{"files":[{"path":"out_link/pwned.txt","content":"escaped"}]}`,
	})
	if err == nil || !errors.Is(err, execsec.ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal on symlink escape write, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "pwned.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("symlink escape write created file outside workspace!")
	}
}

// Scenario 20: CLIIntelligenceProvider executes directly (no sh -lc) and scopes credentials per provider
func TestP25CLIProviderDirectArgvAndScopedCredentials(t *testing.T) {
	binDir := t.TempDir()
	wsDir := t.TempDir()
	dataDir := t.TempDir()
	sentinel := filepath.Join(wsDir, "shell_interp_pwned")

	// Synthetic external CLI binary inspecting exact argv and visible env without shell evaluation.
	script := `#!/bin/sh
for a in "$@"; do
  printf 'ARG:%s\n' "$a"
done
env | sort
`
	binPath := filepath.Join(binDir, "codex")
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("HAISE_AUTH_TOKEN", "haise-control-plane-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-host-secret")
	t.Setenv("OPENAI_API_KEY", "codex-allowed-secret")
	t.Setenv("GEMINI_API_KEY", "foreign-agy-secret")

	compute := provider.NewLocalComputeProvider("node-cli-test", dataDir)
	cliProv := provider.NewCLIIntelligenceProvider(provider.KnownCLIProfiles["cli-codex"], compute)

	injectedDesc := fmt.Sprintf("$(touch %s); `id`; 'quoted'", sentinel)
	out, err := cliProv.ExecuteTurn(context.Background(), provider.TurnInput{
		TaskID:        "t-cli-sec",
		Title:         "Direct argv security check",
		Description:   injectedDesc,
		AgentRole:     string(domain.RoleWorker1),
		Phase:         "worker_execute",
		BaselineSHA:   hexSha("baseline"),
		WorkspacePath: wsDir,
		ReadOnly:      true,
	})
	if err != nil {
		t.Fatalf("ExecuteTurn failed: %v", err)
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("shell metacharacters in prompt were executed! sentinel=%s", sentinel)
	}
	if !strings.Contains(out.Stdout, "ARG:"+strings.Split(injectedDesc, "\n")[0]) && !strings.Contains(out.Stdout, injectedDesc) {
		t.Fatalf("expected literal prompt argument preserved via direct argv, got stdout:\n%s", out.Stdout)
	}
	if !strings.Contains(out.Stdout, "OPENAI_API_KEY=codex-allowed-secret") {
		t.Fatalf("expected scoped OPENAI_API_KEY present in provider env, got:\n%s", out.Stdout)
	}
	for _, secret := range []string{"HAISE_AUTH_TOKEN", "haise-control-plane-secret", "AWS_SECRET_ACCESS_KEY", "GEMINI_API_KEY", "foreign-agy-secret"} {
		if strings.Contains(out.Stdout, secret) {
			t.Fatalf("foreign host credential %q leaked into cli-codex env:\n%s", secret, out.Stdout)
		}
	}
}

func hexSha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
