package provider

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/execsec"
)

func initTestGitRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	cmds := [][]string{
		{"git", "-C", dir, "init", "-b", "main"},
		{"git", "-C", dir, "config", "user.name", "Test User"},
		{"git", "-C", dir, "config", "user.email", "test@example.com"},
	}
	for _, c := range cmds {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", c, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "README.md").CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v (%s)", err, string(out))
	}
	if out, err := exec.Command("git", "-C", dir, "commit", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("git commit failed: %v (%s)", err, string(out))
	}
	sha, err := ResolveBaselineCommit(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, sha
}

func TestWorktreeIsolationAndDiffHashing(t *testing.T) {
	repoDir, baseSHA := initTestGitRepo(t)
	dataDir := t.TempDir()
	compute := NewLocalComputeProvider("node-test", dataDir)
	mock := NewMockIntelligenceProvider()

	ws, err := compute.CreateWorkspace(context.Background(), WorkspaceSpec{
		TaskID:      "task-iso1",
		LeaseToken:  1,
		RepoPath:    repoDir,
		BaselineSHA: baseSHA,
	})
	if err != nil {
		t.Fatalf("CreateWorkspace failed: %v", err)
	}
	defer func() { _ = compute.CleanupWorkspace(context.Background(), ws) }()

	out, err := mock.ExecuteTurn(context.Background(), TurnInput{
		TaskID:        "task-iso1",
		AgentRole:     "worker_1",
		Title:         "Add feature file",
		WorkspacePath: ws.Path,
		BaselineSHA:   baseSHA,
		SpecPayload:   `{"files":[{"path":"hello.txt","content":"hello haise\n"}]}`,
	})
	if err != nil {
		t.Fatalf("Mock ExecuteTurn failed: %v", err)
	}
	if len(out.FilesChanged) != 1 || out.FilesChanged[0] != "hello.txt" {
		t.Fatalf("unexpected files changed: %+v", out.FilesChanged)
	}

	// Main repository checkout MUST stay completely untouched.
	if _, err := os.Stat(filepath.Join(repoDir, "hello.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated edit leaked into main repo: err=%v", err)
	}

	diffText, headSHA, diffHash, err := compute.DiffWorkspace(context.Background(), ws)
	if err != nil {
		t.Fatalf("DiffWorkspace failed: %v", err)
	}
	if headSHA != baseSHA {
		t.Fatalf("expected headSHA=%s, got %s", baseSHA, headSHA)
	}
	if !strings.Contains(diffText, "hello haise") || len(diffHash) != 64 {
		t.Fatalf("unexpected diff or hash: len(hash)=%d diff=%s", len(diffHash), diffText)
	}

	if err := compute.CleanupWorkspace(context.Background(), ws); err != nil {
		t.Fatalf("CleanupWorkspace failed: %v", err)
	}
	if _, err := os.Stat(ws.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected worktree dir removed after cleanup, err=%v", err)
	}
}

func TestHelperChildTreeProcessGroup(t *testing.T) {
	if _, err := os.Stat("spawn_child.marker"); err != nil {
		return
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn sleep failed: %v", err)
	}
	if err := os.WriteFile("child.pid", []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		t.Fatalf("write child.pid failed: %v", err)
	}
	_ = cmd.Wait()
}

func TestProcessGroupCancellationKillsChildTree(t *testing.T) {
	compute := NewLocalComputeProvider("node-test", t.TempDir())
	wsDir := t.TempDir()
	pidFile := filepath.Join(wsDir, "child.pid")
	if err := os.WriteFile(filepath.Join(wsDir, "spawn_child.marker"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	res, err := compute.RunSandboxed(ctx, execsec.ExecutionRequest{
		Version:           execsec.ContractVersion,
		OperationID:       execsec.OpFixtureExec,
		Args:              []string{os.Args[0], "-test.run=TestHelperChildTreeProcessGroup"},
		WorkDir:           wsDir,
		WorkspaceRoot:     wsDir,
		TrustClass:        execsec.TrustSyntheticFixture,
		PreferredBackend:  execsec.BackendFixture,
		NetworkPolicy:     execsec.NetworkNone,
		ReadOnlyWorkspace: false,
		Timeout:           200 * time.Millisecond,
	})
	if err != nil && !errors.Is(err, execsec.ErrExecTimeout) {
		t.Fatalf("RunSandboxed returned unexpected error: %v", err)
	}
	if res == nil || !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v err=%v", res, err)
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected child.pid written before kill: %v", err)
	}
	pidStr := strings.TrimSpace(string(pidBytes))
	// Give kernel a brief moment to reap the killed process.
	time.Sleep(50 * time.Millisecond)
	if err := exec.Command("kill", "-0", pidStr).Run(); err == nil {
		t.Fatalf("orphaned child process %s survived process-group cancellation", pidStr)
	}
}

func TestMockProviderBlocksPathTraversal(t *testing.T) {
	mock := NewMockIntelligenceProvider()
	_, err := mock.ExecuteTurn(context.Background(), TurnInput{
		TaskID:        "t-sec",
		WorkspacePath: t.TempDir(),
		SpecPayload:   `{"files":[{"path":"../../etc/pwned","content":"bad"}]}`,
	})
	if err == nil {
		t.Fatalf("expected path traversal edit to be rejected")
	}
}

func TestCLIProviderFailsClosedWithoutContainment(t *testing.T) {
	binDir := t.TempDir()
	wsDir := t.TempDir()
	dataDir := t.TempDir()
	sentinel := filepath.Join(wsDir, "ran_without_containment")

	// Even when binary IS present on PATH and env secret exists, write or RequireContainment turns MUST fail closed if HAISE_PROVIDER_SANDBOX_IMAGE is unset.
	script := "#!/bin/sh\ntouch \"" + sentinel + "\"\necho should-not-run\n"
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv(EnvProviderSandboxImage, "")

	compute := NewLocalComputeProvider("node-cli-containment", dataDir)
	cliProv := NewCLIIntelligenceProvider(KnownCLIProfiles["cli-codex"], compute)

	for _, tc := range []struct {
		name               string
		readOnly           bool
		requireContainment bool
	}{
		{name: "write_turn", readOnly: false, requireContainment: false},
		{name: "explicit_containment", readOnly: true, requireContainment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cliProv.ExecuteTurn(context.Background(), TurnInput{
				TaskID:             "t-contain",
				Title:              "Containment check",
				WorkspacePath:      wsDir,
				ReadOnly:           tc.readOnly,
				RequireContainment: tc.requireContainment,
			})
			if !errors.Is(err, ErrProviderContainmentBlocked) {
				t.Fatalf("expected ErrProviderContainmentBlocked, got %v", err)
			}
			if _, stErr := os.Stat(sentinel); !errors.Is(stErr, os.ErrNotExist) {
				t.Fatalf("external CLI binary executed despite missing containment!")
			}
		})
	}
}
