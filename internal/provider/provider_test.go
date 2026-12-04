package provider

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestProcessGroupCancellationKillsChildTree(t *testing.T) {
	compute := NewLocalComputeProvider("node-test", t.TempDir())
	wsDir := t.TempDir()
	pidFile := filepath.Join(wsDir, "child.pid")

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	// Spawn a background sleep inside the shell child so we can verify the entire process group dies.
	cmd := "sleep 30 & echo $! > " + pidFile + "; wait"
	res, err := compute.RunCommand(ctx, ExecSpec{
		WorkDir: wsDir,
		Command: cmd,
	})
	if err != nil {
		t.Fatalf("RunCommand returned unexpected error: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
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
