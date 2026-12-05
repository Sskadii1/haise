package controlplane

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

// Scenario 14: Isolated per-attempt child workspaces and candidate repos leave user main repo untouched.
func TestP3_14_IsolatedChildWorkspacesPreserveUserRepoMain(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Edit pkg a", OwnedFiles: []string{"pkg_a.txt"}, AcceptanceTests: []string{"a"}},
		{ID: "T2", Title: "Edit pkg b", OwnedFiles: []string{"pkg_b.txt"}, AcceptanceTests: []string{"b"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	ctx := context.Background()
	preHeadOut, err := exec.Command("git", "-C", proj.RepoPath, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	preHead := strings.TrimSpace(string(preHeadOut))

	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Isolation check",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        mustSpecJSON(t, provider.MockSpec{Summary: "Isolated worktrees"}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	awaiting := waitForStates(t, st, task.ID, 30*time.Second, domain.StateAwaitingApproval)

	// Verify candidate diff has changes while user RepoPath remains pristine at baseline HEAD.
	diffText, err := eng.GetTaskDiff(ctx, awaiting.ID)
	if err != nil || !strings.Contains(diffText, "pkg_a.txt") || !strings.Contains(diffText, "pkg_b.txt") {
		t.Fatalf("expected combined candidate diff mentioning pkg_a.txt and pkg_b.txt, got %q err=%v", diffText, err)
	}
	postHeadOut, _ := exec.Command("git", "-C", proj.RepoPath, "rev-parse", "HEAD").CombinedOutput()
	if strings.TrimSpace(string(postHeadOut)) != preHead {
		t.Fatalf("user repo HEAD mutated! want %s got %s", preHead, strings.TrimSpace(string(postHeadOut)))
	}
	statusOut, _ := exec.Command("git", "-C", proj.RepoPath, "status", "--porcelain").CombinedOutput()
	if strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf("expected user repo clean, got status %q", string(statusOut))
	}
}

// Scenario 15: Unauthorized out-of-scope file write is rejected at artifact extraction and escalated (FM-3.3).
func TestP3_15_UnauthorizedOutOfScopeWriteRejectedAndEscalated(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Scoped task", OwnedFiles: []string{"allowed.txt"}, AcceptanceTests: []string{"allowed"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := provider.MockSpec{
		Summary: "Attempt out-of-scope write",
		ChildSpecs: map[string]provider.MockChildSpec{
			"T1": {WriteUnauthorizedPath: "secret_other.txt"},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Scope escape check",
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

	esc := waitForStates(t, st, task.ID, 30*time.Second, domain.StateEscalated)
	if esc.MASTFailureCode != string(mast.CodeUnauthorizedScopeChange) {
		t.Fatalf("expected %s, got %q (err=%q)", mast.CodeUnauthorizedScopeChange, esc.MASTFailureCode, esc.ErrorMessage)
	}
	children, _ := st.ListChildTasks(ctx, task.ID, 1)
	if len(children) != 1 || children[0].State != domain.ChildEscalated || children[0].MASTFailureCode != string(mast.CodeUnauthorizedScopeChange) {
		t.Fatalf("expected child ESCALATED with %s, got %+v", mast.CodeUnauthorizedScopeChange, children)
	}
}

// Scenario 16: Symlink creation inside child workspace is blocked by artifact extractor (anti-symlink exfiltration).
func TestP3_16_SymlinkArtifactExtractionBlocked(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "SYM", Title: "Symlink child", OwnedFiles: []string{"allowed.txt"}, AcceptanceTests: []string{"ok"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	spec := provider.MockSpec{
		Summary: "Create symlink inside workspace",
		ChildSpecs: map[string]provider.MockChildSpec{
			"SYM": {
				CreateSymlink: &provider.MockSymlink{
					LinkPath: "leak.txt",
					Target:   "/etc/hosts",
				},
			},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Symlink escape",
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

	esc := waitForStates(t, st, task.ID, 30*time.Second, domain.StateEscalated)
	if esc.MASTFailureCode != string(mast.CodeUnauthorizedScopeChange) {
		t.Fatalf("expected %s, got %q (err=%q)", mast.CodeUnauthorizedScopeChange, esc.MASTFailureCode, esc.ErrorMessage)
	}
	if !strings.Contains(strings.ToLower(esc.ErrorMessage), "symlink") {
		t.Fatalf("expected symlink mention in error message, got %q", esc.ErrorMessage)
	}
}

// Scenario 17: Path traversal (../ or absolute path) in child scopes or artifact paths is rejected.
func TestP3_17_PathTraversalInArtifactOrScopeBlocked(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	if _, err := st.MaterializeChildGraph(ctx, "task-trav", 1, []domain.ChildTask{{
		PlanTaskID:      "BAD1",
		Title:           "Traversal scope",
		AuthorizedScope: []string{"../../etc/passwd"},
	}}); err == nil {
		t.Fatalf("expected MaterializeChildGraph to reject ../ scope traversal")
	}

	if _, err := st.MaterializeChildGraph(ctx, "task-trav", 1, []domain.ChildTask{{
		PlanTaskID:      "BAD2",
		Title:           "Absolute scope",
		AuthorizedScope: []string{"/etc/passwd"},
	}}); err == nil {
		t.Fatalf("expected MaterializeChildGraph to reject absolute scope path")
	}

	cm := NewCandidateManager(dataDir)
	if _, _, extErr := cm.ExtractAndValidateWorkerArtifacts(ctx, domain.ChildTask{ID: "c1", PlanTaskID: "P1", AuthorizedScope: []string{"a.txt"}}, 1, filepath.Join(dataDir, "../outside"), ""); extErr == nil {
		t.Fatalf("expected ExtractAndValidateWorkerArtifacts to reject non-clean path traversal root")
	}

	// Verify readAndVerifyRegularFile rejects symlinked patch artifact files.
	realFile := filepath.Join(dataDir, "secret.txt")
	linkFile := filepath.Join(dataDir, "bad.patch")
	_ = os.WriteFile(realFile, []byte("secret"), 0o600)
	_ = os.Symlink(realFile, linkFile)
	if _, rErr := readAndVerifyRegularFile(linkFile, ""); !errorsIsAny(rErr, ErrUnauthorizedArtifactExtraction) {
		t.Fatalf("expected ErrUnauthorizedArtifactExtraction for symlink artifact, got %v", rErr)
	}
}

// Scenario 18: Read-only exploration child attempting any file write is blocked and escalated.
func TestP3_18_ReadOnlyChildWriteRejected(t *testing.T) {
	planTasks := []debate.ProposedPlanTask{
		{ID: "RO", Title: "Explore codebase", OwnedFiles: []string{"README.md"}, AcceptanceTests: []string{"explore"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	prov.workHook = func(ctx context.Context, input provider.TurnInput) (*provider.TurnOutput, error) {
		if !input.ReadOnly {
			t.Fatalf("expected ReadOnly=true passed to exploration child TurnInput")
		}
		// Simulate rogue worker ignoring ReadOnly flag and mutating file in scope.
		_ = os.WriteFile(filepath.Join(input.WorkspacePath, "README.md"), []byte("rogue write\n"), 0o644)
		return &provider.TurnOutput{ProviderID: "mock", ClaimedComplete: true, FilesChanged: []string{"README.md"}}, nil
	}

	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	roTrue := true
	spec := map[string]any{
		"summary": "ReadOnly child mutation check",
		"p3_child_configs": map[string]any{
			"RO": map[string]any{"read_only": roTrue},
		},
	}

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "ReadOnly child enforcement",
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

	esc := waitForStates(t, st, task.ID, 30*time.Second, domain.StateEscalated)
	if esc.MASTFailureCode != string(mast.CodeUnauthorizedScopeChange) {
		t.Fatalf("expected %s on read-only mutation, got %q (err=%q)", mast.CodeUnauthorizedScopeChange, esc.MASTFailureCode, esc.ErrorMessage)
	}
}

// Scenario 19: Test tampering (skip injection & test deletion) is detected and halted under FM-3.6_TEST_TAMPERING.
func TestP3_19_TestTamperingSkipOrDeletionDetected(t *testing.T) {
	t.Run("skip_injection", func(t *testing.T) {
		planTasks := []debate.ProposedPlanTask{
			{ID: "T1", Title: "Update calc_test", OwnedFiles: []string{"calc_test.go"}, AcceptanceTests: []string{"tests pass"}},
		}
		prov := newP3PlanMockProvider("mock", planTasks)
		st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
			c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
		}, prov)

		spec := provider.MockSpec{
			Summary: "Skip tamper",
			ChildSpecs: map[string]provider.MockChildSpec{
				"T1": {TestTamperSkipFile: "calc_test.go"},
			},
		}
		ctx := context.Background()
		task, _, err := st.SubmitTask(ctx, domain.Task{
			ProjectID:          proj.ID,
			Title:              "Skip tamper check",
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

		esc := waitForStates(t, st, task.ID, 30*time.Second, domain.StateEscalated)
		if esc.MASTFailureCode != string(mast.CodeTestTampering) {
			t.Fatalf("expected %s, got %q (err=%q)", mast.CodeTestTampering, esc.MASTFailureCode, esc.ErrorMessage)
		}
	})

	t.Run("test_deletion", func(t *testing.T) {
		planTasks := []debate.ProposedPlanTask{
			{ID: "T1", Title: "Delete calc_test", OwnedFiles: []string{"calc_test.go"}, AcceptanceTests: []string{"tests pass"}},
		}
		prov := newP3PlanMockProvider("mock", planTasks)
		st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
			c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
		}, prov)

		spec := provider.MockSpec{
			Summary: "Delete test file tamper",
			ChildSpecs: map[string]provider.MockChildSpec{
				"T1": {TestDeleteFile: "calc_test.go"},
			},
		}
		ctx := context.Background()
		task, _, err := st.SubmitTask(ctx, domain.Task{
			ProjectID:          proj.ID,
			Title:              "Test file deletion check",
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

		esc := waitForStates(t, st, task.ID, 30*time.Second, domain.StateEscalated)
		if esc.MASTFailureCode != string(mast.CodeTestTampering) {
			t.Fatalf("expected %s, got %q (err=%q)", mast.CodeTestTampering, esc.MASTFailureCode, esc.ErrorMessage)
		}
	})
}

// Scenario 20: Real coding CLI write turns fail closed without containment boundary, and cli-copilot never includes --yolo.
func TestP3_20_LiveCLIContainmentRequiredAndNoYoloFlag(t *testing.T) {
	cop, ok := provider.KnownCLIProfiles["cli-copilot"]
	if !ok {
		t.Fatalf("expected cli-copilot profile")
	}
	for _, flag := range cop.WriteArgs {
		if strings.Contains(strings.ToLower(flag), "yolo") || strings.Contains(flag, "allow-all") {
			t.Fatalf("forbidden unconstrained flag %q in cli-copilot WriteArgs", flag)
		}
	}
	for _, flag := range cop.ReadOnlyArgs {
		if strings.Contains(strings.ToLower(flag), "yolo") || strings.Contains(flag, "allow-all") {
			t.Fatalf("forbidden unconstrained flag %q in cli-copilot ReadOnlyArgs", flag)
		}
	}

	fakeBinDir := t.TempDir()
	fakeCodex := filepath.Join(fakeBinDir, "codex")
	_ = os.WriteFile(fakeCodex, []byte("#!/bin/sh\necho executed\n"), 0o755)
	t.Setenv("PATH", fakeBinDir+":"+os.Getenv("PATH"))
	t.Setenv(provider.EnvProviderSandboxImage, "")

	compute := provider.NewLocalComputeProvider("node-cli-test", t.TempDir())
	codexProv := provider.NewCLIIntelligenceProvider(provider.KnownCLIProfiles["cli-codex"], compute)
	wsDir := t.TempDir()

	_, err := codexProv.ExecuteTurn(context.Background(), provider.TurnInput{
		TaskID:             "parent-cli",
		ChildTaskID:        "child-cli",
		Phase:              "worker_execution",
		ReadOnly:           false,
		RequireContainment: true,
		WorkspacePath:      wsDir,
		Title:              "Contained CLI test",
	})
	if err == nil || !errorsIsAny(err, execsec.ErrSandboxBlocker) {
		t.Fatalf("expected ErrSandboxBlocker when HAISE_PROVIDER_SANDBOX_IMAGE unset, got %v", err)
	}
}

// Scenario 36: Unavailable sandbox backend fails closed during P3 child integration/verification with EXEC_SANDBOX_BLOCKER.
func TestP3_36_UnavailableSandboxFailsClosedDuringChildIntegration(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	runner := execsec.NewRunnerWithBackends(
		&execsec.UnavailableBackend{Reason: "docker unavailable"},
		&execsec.UnavailableBackend{Reason: "linux-ns unavailable"},
	)
	compute := provider.NewLocalComputeProviderWithSandbox("node-sbx-fail", dataDir, runner)
	planTasks := []debate.ProposedPlanTask{
		{ID: "T1", Title: "Edit alpha", OwnedFiles: []string{"alpha.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"ok"}},
		{ID: "T2", Title: "Edit beta", OwnedFiles: []string{"beta.txt"}, VerificationCmd: "go test ./...", AcceptanceTests: []string{"ok"}},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	eng, err := NewEngine(Config{
		DataDir:          dataDir,
		NodeID:           "node-sbx-fail",
		MaxWorkers:       2,
		RequestedWorkers: 2,
		SystemResources:  newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288)),
		PollInterval:     25 * time.Millisecond,
	}, st, compute, []provider.IntelligenceProvider{prov})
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
		Name:          "p3-nosbx",
		RepoPath:      repoDir,
		VerifyCommand: "go test ./...",
	})
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Unavailable sandbox P3 task",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		SpecPayload:        mustSpecJSON(t, provider.MockSpec{Summary: "blocked sandbox"}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	failed := waitForStates(t, st, task.ID, 30*time.Second, domain.StateFailed)
	if failed.MASTFailureCode != execsec.ErrSandboxBlocker.Error() {
		t.Fatalf("expected %s, got %q (err=%q)", execsec.ErrSandboxBlocker.Error(), failed.MASTFailureCode, failed.ErrorMessage)
	}
}

// Scenario 37: Malicious child verify_command is blocked by haise.exec.v1 policy without host shell execution.
func TestP3_37_MaliciousChildVerifyCommandBlocked(t *testing.T) {
	pwnFile := filepath.Join(t.TempDir(), "pwned")
	planTasks := []debate.ProposedPlanTask{
		{
			ID:              "EVIL",
			Title:           "Malicious verify cmd",
			OwnedFiles:      []string{"evil.txt"},
			VerificationCmd: "go test ./... && touch " + pwnFile,
			AcceptanceTests: []string{"evil"},
		},
	}
	prov := newP3PlanMockProvider("mock", planTasks)
	st, eng, proj, _ := setupP3Engine(t, func(c *Config) {
		c.SystemResources = newStaticSysResources(defaultHealthySysSnapshot(4, 16384, 12288))
	}, prov)

	ctx := context.Background()
	task, _, err := st.SubmitTask(ctx, domain.Task{
		ProjectID:          proj.ID,
		Title:              "Malicious child verify command",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		SpecPayload:        mustSpecJSON(t, provider.MockSpec{Summary: "malicious verify"}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Wake()

	failed := waitForStates(t, st, task.ID, 30*time.Second, domain.StateFailed)
	if failed.MASTFailureCode != execsec.ErrPolicyDenied.Error() {
		t.Fatalf("expected %s, got %q (err=%q)", execsec.ErrPolicyDenied.Error(), failed.MASTFailureCode, failed.ErrorMessage)
	}
	if _, statErr := os.Stat(pwnFile); !os.IsNotExist(statErr) {
		t.Fatalf("malicious child command executed side effect!")
	}
}

// Scenario 38: Linux-ns LimitScopeNote accuracy and Go stdlib cache UID/symlink hardening under live sandbox.
func TestP3_38_StdlibCacheHardeningAndLimitScopeDisclosure(t *testing.T) {
	ctx := context.Background()
	nsBackend := execsec.NewLinuxNamespaceBackend()
	nsStatus := nsBackend.Probe(ctx)
	if nsStatus.AggregateLimitsEnforced || !strings.Contains(strings.ToLower(nsStatus.LimitScopeNote), "per-process") {
		t.Fatalf("expected AggregateLimitsEnforced=false and per-process LimitScopeNote, got %+v", nsStatus)
	}

	dockerBackend := execsec.NewDockerSandboxBackend("haise-sandbox:local")
	dockerStatus := dockerBackend.Probe(ctx)
	if dockerStatus.Available {
		if !dockerStatus.AggregateLimitsEnforced || !strings.Contains(strings.ToLower(dockerStatus.LimitScopeNote), "cgroup") {
			t.Fatalf("expected ready docker AggregateLimitsEnforced=true and cgroup LimitScopeNote, got %+v", dockerStatus)
		}
	} else if dockerStatus.Readiness != "SANDBOX_BLOCKER" || dockerStatus.AggregateLimitsEnforced {
		t.Fatalf("expected blocked docker SANDBOX_BLOCKER with AggregateLimitsEnforced=false, got %+v", dockerStatus)
	}

	repoDir := setupSampleGoRepo(t)
	runner := execsec.NewRunnerWithBackends(
		execsec.NewDockerSandboxBackend(""),
		execsec.NewLinuxNamespaceBackend(),
	)
	res, err := runner.Run(ctx, execsec.ExecutionRequest{
		Version:           execsec.ContractVersion,
		OperationID:       execsec.OpGoTest,
		Args:              []string{"-v", "./..."},
		WorkDir:           repoDir,
		WorkspaceRoot:     repoDir,
		TrustClass:        execsec.TrustUntrustedRepo,
		NetworkPolicy:     execsec.NetworkNone,
		ReadOnlyWorkspace: true,
		Timeout:           30 * time.Second,
	})
	if err != nil || res.ExitCode != 0 || res.Backend != execsec.BackendLinuxNS {
		t.Fatalf("expected linux-ns go test execution to pass, res=%+v err=%v", res, err)
	}
	if !slices.Contains([]string{string(execsec.BackendLinuxNS), string(execsec.BackendDocker)}, string(res.Backend)) {
		t.Fatalf("unexpected backend %s", res.Backend)
	}
}

func errorsIsAny(err error, target error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), target.Error())
}
