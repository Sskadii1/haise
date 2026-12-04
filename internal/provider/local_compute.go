package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// LocalComputeProvider executes isolated git worktrees and process-group-bounded commands locally.
type LocalComputeProvider struct {
	id         string
	nodeID     string
	workRoot   string
}

// NewLocalComputeProvider initializes a local compute adapter rooted under dataDir/workspaces.
func NewLocalComputeProvider(nodeID, dataDir string) *LocalComputeProvider {
	return &LocalComputeProvider{
		id:       "local-compute",
		nodeID:   nodeID,
		workRoot: filepath.Join(dataDir, "workspaces"),
	}
}

func (l *LocalComputeProvider) ID() string {
	return l.id
}

// DiscoverHardware inspects real CPU, RAM, process RSS, and optional GPU state on Linux.
func (l *LocalComputeProvider) DiscoverHardware(ctx context.Context) (*HardwareProfile, error) {
	hostname, _ := os.Hostname()
	prof := &HardwareProfile{
		NodeID:   l.nodeID,
		Hostname: hostname,
		OS:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		CPUCores: runtime.NumCPU(),
	}

	if f, err := os.Open("/proc/cpuinfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "model name") {
				parts := strings.SplitN(line, ":", 2)
				if len(parts) == 2 {
					prof.CPUModel = strings.TrimSpace(parts[1])
					break
				}
			}
		}
		_ = f.Close()
	}

	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 2 {
				continue
			}
			valKB, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				prof.TotalRAMBytes = valKB * 1024
			case "MemAvailable:":
				prof.AvailRAMBytes = valKB * 1024
			}
		}
		_ = f.Close()
	}

	prof.ProcessRSSBytes = ReadSelfRSSBytes()

	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(probeCtx, "nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits").Output()
		if err == nil {
			line := strings.TrimSpace(strings.Split(string(out), "\n")[0])
			if line != "" {
				parts := strings.Split(line, ",")
				prof.GPUName = strings.TrimSpace(parts[0])
				if len(parts) > 1 {
					if mb, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
						prof.GPUVRAMMB = mb
					}
				}
			}
		}
	}

	return prof, nil
}

// ReadSelfRSSBytes reads VmRSS in bytes from /proc/self/status.
func ReadSelfRSSBytes() uint64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

// ResolveBaselineCommit reads the exact HEAD commit SHA of repoPath.
func ResolveBaselineCommit(ctx context.Context, repoPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD failed in %s: %v (%s)", repoPath, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// CreateWorkspace creates an isolated detached git worktree pinned to BaselineSHA.
func (l *LocalComputeProvider) CreateWorkspace(ctx context.Context, spec WorkspaceSpec) (*Workspace, error) {
	if spec.RepoPath == "" || spec.TaskID == "" {
		return nil, errors.New("repo_path and task_id are required")
	}
	if err := os.MkdirAll(l.workRoot, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir workRoot: %w", err)
	}
	baseline := spec.BaselineSHA
	if baseline == "" {
		var err error
		baseline, err = ResolveBaselineCommit(ctx, spec.RepoPath)
		if err != nil {
			return nil, err
		}
	}

	wsName := fmt.Sprintf("%s-lease%d", spec.TaskID, spec.LeaseToken)
	wsPath := filepath.Join(l.workRoot, wsName)
	// Ensure stale leftover worktree path is cleaned before creation.
	if _, err := os.Stat(wsPath); err == nil {
		_ = exec.CommandContext(ctx, "git", "-C", spec.RepoPath, "worktree", "remove", "--force", wsPath).Run()
		_ = os.RemoveAll(wsPath)
	}

	cmd := exec.CommandContext(ctx, "git", "-C", spec.RepoPath, "worktree", "add", "--detach", wsPath, baseline)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("git worktree add failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	return &Workspace{
		TaskID:      spec.TaskID,
		LeaseToken:  spec.LeaseToken,
		RepoPath:    spec.RepoPath,
		Path:        wsPath,
		BaselineSHA: baseline,
	}, nil
}

// RunCommand executes a shell command inside a fresh OS process group and kills the full
// process tree on context cancellation or timeout.
func (l *LocalComputeProvider) RunCommand(ctx context.Context, spec ExecSpec) (*ExecResult, error) {
	if strings.TrimSpace(spec.Command) == "" {
		return nil, errors.New("command must not be empty")
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	start := time.Now()
	cmd := exec.Command("sh", "-lc", spec.Command)
	cmd.Dir = spec.WorkDir
	if len(spec.Env) > 0 {
		cmd.Env = append(os.Environ(), spec.Env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdoutBuf, stderrBuf cappedBuffer
	stdoutBuf.limit = 32 * 1024
	stderrBuf.limit = 32 * 1024
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}
	pgid := cmd.Process.Pid

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false

	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		// Send SIGTERM to the entire process group, then SIGKILL if still alive.
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case waitErr = <-waitCh:
		case <-time.After(250 * time.Millisecond):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			waitErr = <-waitCh
		}
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	res := &ExecResult{
		Command:    spec.Command,
		ExitCode:   exitCode,
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		TimedOut:   timedOut,
		DurationMs: time.Since(start).Milliseconds(),
	}
	if runCtx.Err() != nil && exitCode == 0 {
		res.ExitCode = -1
	}
	return res, nil
}

// DiffWorkspace captures tracked and untracked changes relative to BaselineSHA and hashes the diff.
func (l *LocalComputeProvider) DiffWorkspace(ctx context.Context, ws *Workspace) (string, string, string, error) {
	if ws == nil || ws.Path == "" {
		return "", "", "", errors.New("workspace is required")
	}
	// Mark untracked files with intent-to-add so git diff captures new files cleanly.
	_ = exec.CommandContext(ctx, "git", "-C", ws.Path, "add", "-N", ".").Run()

	targetRef := ws.BaselineSHA
	if targetRef == "" {
		targetRef = "HEAD"
	}
	diffOut, err := exec.CommandContext(ctx, "git", "-C", ws.Path, "diff", targetRef).CombinedOutput()
	if err != nil {
		return "", "", "", fmt.Errorf("git diff failed: %v (%s)", err, strings.TrimSpace(string(diffOut)))
	}
	headOut, err := exec.CommandContext(ctx, "git", "-C", ws.Path, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		return "", "", "", fmt.Errorf("git rev-parse HEAD failed: %v", err)
	}
	diffStr := string(diffOut)
	sum := sha256.Sum256(diffOut)
	return diffStr, strings.TrimSpace(string(headOut)), hex.EncodeToString(sum[:]), nil
}

// CleanupWorkspace removes the isolated git worktree cleanly.
func (l *LocalComputeProvider) CleanupWorkspace(ctx context.Context, ws *Workspace) error {
	if ws == nil || ws.Path == "" {
		return nil
	}
	if ws.RepoPath != "" {
		_ = exec.CommandContext(ctx, "git", "-C", ws.RepoPath, "worktree", "remove", "--force", ws.Path).Run()
		_ = exec.CommandContext(ctx, "git", "-C", ws.RepoPath, "worktree", "prune").Run()
	}
	return os.RemoveAll(ws.Path)
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit > 0 && c.buf.Len() < c.limit {
		rem := c.limit - c.buf.Len()
		if len(p) > rem {
			_, _ = c.buf.Write(p[:rem])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}
