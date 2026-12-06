package execsec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// TrustedFixtureBackend runs strictly synthetic test fixtures (TrustSyntheticFixture + OpFixtureExec).
// Untrusted inputs are rejected unconditionally even if directly invoked.
type TrustedFixtureBackend struct{}

func NewTrustedFixtureBackend() *TrustedFixtureBackend {
	return &TrustedFixtureBackend{}
}

func (f *TrustedFixtureBackend) Kind() BackendKind {
	return BackendFixture
}

func (f *TrustedFixtureBackend) Probe(ctx context.Context) BackendStatus {
	return BackendStatus{
		Kind:            BackendFixture,
		Available:       true,
		Readiness:       "READY",
		IsolationDetail: "synthetic unit-test fixture backend (untrusted callers rejected)",
	}
}

func (f *TrustedFixtureBackend) Execute(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error) {
	if resolved == nil {
		return nil, fmt.Errorf("%w: nil ResolvedExecution", ErrPolicyDenied)
	}
	if resolved.TrustClass != TrustSyntheticFixture {
		return &ExecutionResult{
			OperationID:    resolved.OperationID,
			DisplayCommand: resolved.DisplayCommand,
			Backend:        BackendFixture,
			SpecSHA256:     resolved.SpecSHA256,
			ExitCode:       -1,
			Blocked:        true,
			DenialReason:   fmt.Sprintf("fixture backend refuses trust_class=%s", resolved.TrustClass),
		}, fmt.Errorf("%w: fixture backend refuses trust_class=%s", ErrPolicyDenied, resolved.TrustClass)
	}
	if resolved.OperationID == OpFixtureExec && resolved.FixtureHandler != nil {
		start := time.Now()
		res, err := resolved.FixtureHandler(ctx, resolved)
		if res == nil {
			res = &ExecutionResult{}
		}
		res.OperationID = resolved.OperationID
		res.DisplayCommand = resolved.DisplayCommand
		res.Backend = BackendFixture
		res.SpecSHA256 = resolved.SpecSHA256
		if res.Duration == 0 {
			res.Duration = time.Since(start)
		}
		return res, err
	}
	if resolved.OperationID == OpFixtureExec && len(resolved.Argv) >= 1 {
		bin := resolved.Argv[0]
		if !filepath.IsAbs(bin) {
			return &ExecutionResult{
				OperationID:    resolved.OperationID,
				DisplayCommand: resolved.DisplayCommand,
				Backend:        BackendFixture,
				SpecSHA256:     resolved.SpecSHA256,
				ExitCode:       -1,
				Blocked:        true,
				DenialReason:   "fixture.exec binary must be an absolute path",
			}, fmt.Errorf("%w: fixture.exec binary must be absolute path", ErrPolicyDenied)
		}
		cmd := exec.Command(bin, resolved.Argv[1:]...)
		cmd.Dir = resolved.WorkDir
		cmd.Env = resolved.Env
		return runBoundedProcess(ctx, cmd, resolved, BackendFixture)
	}
	return &ExecutionResult{
		OperationID:    resolved.OperationID,
		DisplayCommand: resolved.DisplayCommand,
		Backend:        BackendFixture,
		SpecSHA256:     resolved.SpecSHA256,
		ExitCode:       -1,
		Blocked:        true,
		DenialReason:   fmt.Sprintf("fixture backend requires FixtureHandler or synthetic binary for op=%s", resolved.OperationID),
	}, fmt.Errorf("%w: missing fixture handler", ErrPolicyDenied)
}

// UnavailableBackend represents an environment with zero usable sandbox backends and always fails closed with ErrSandboxBlocker.
type UnavailableBackend struct {
	Reason string
}

func (u *UnavailableBackend) Kind() BackendKind {
	return BackendUnavailable
}

func (u *UnavailableBackend) Probe(ctx context.Context) BackendStatus {
	reason := strings.TrimSpace(u.Reason)
	if reason == "" {
		reason = "no isolation backend available"
	}
	return BackendStatus{
		Kind:          BackendUnavailable,
		Available:     false,
		Readiness:     "SANDBOX_BLOCKER",
		BlockerReason: reason,
	}
}

func (u *UnavailableBackend) Execute(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error) {
	reason := strings.TrimSpace(u.Reason)
	if reason == "" {
		reason = "no isolation backend available"
	}
	var op OperationID
	var cmd string
	var specHash string
	if resolved != nil {
		op = resolved.OperationID
		cmd = resolved.DisplayCommand
		specHash = resolved.SpecSHA256
	}
	return &ExecutionResult{
		OperationID:    op,
		DisplayCommand: cmd,
		Backend:        BackendUnavailable,
		SpecSHA256:     specHash,
		ExitCode:       -1,
		Blocked:        true,
		DenialReason:   reason,
	}, fmt.Errorf("%w: %s", ErrSandboxBlocker, reason)
}

// Runner enforces haise.exec.v1 policy validation, sandbox selection without host fallback, and bounded execution.
type Runner struct {
	docker  Backend
	linuxNS Backend
	fixture Backend
}

// NewDefaultRunner builds a Runner configured with real Docker (fail-closed) and Linux namespace backends.
func NewDefaultRunner() *Runner {
	return &Runner{
		docker:  NewDockerSandboxBackend(""),
		linuxNS: NewLinuxNamespaceBackend(),
		fixture: NewTrustedFixtureBackend(),
	}
}

// NewRunnerWithBackends constructs a Runner with explicit sandbox backends (useful for fail-closed tests).
func NewRunnerWithBackends(docker Backend, linuxNS Backend) *Runner {
	return &Runner{
		docker:  docker,
		linuxNS: linuxNS,
		fixture: NewTrustedFixtureBackend(),
	}
}

// Status probes all real isolation backends (docker and linux-ns).
func (r *Runner) Status(ctx context.Context) []BackendStatus {
	var out []BackendStatus
	if r.docker != nil {
		out = append(out, r.docker.Probe(ctx))
	}
	if r.linuxNS != nil {
		out = append(out, r.linuxNS.Probe(ctx))
	}
	return out
}

// AutoSelectBackend picks the strongest available real isolation backend or returns UnavailableBackend (never unsandboxed host execution).
func AutoSelectBackend(ctx context.Context, candidates ...Backend) Backend {
	var reasons []string
	for _, b := range candidates {
		if b == nil {
			continue
		}
		if b.Kind() == BackendFixture {
			continue
		}
		st := b.Probe(ctx)
		if st.Available {
			return b
		}
		reasons = append(reasons, fmt.Sprintf("%s: %s", b.Kind(), st.BlockerReason))
	}
	return &UnavailableBackend{
		Reason: strings.Join(reasons, "; "),
	}
}

// SelectBackend resolves the backend permitted for preferred and trustClass. Untrusted callers cannot reach fixture backends.
func (r *Runner) SelectBackend(ctx context.Context, preferred BackendKind, trust TrustClass) Backend {
	switch preferred {
	case BackendFixture:
		if trust != TrustSyntheticFixture {
			return &UnavailableBackend{Reason: fmt.Sprintf("%s: fixture backend forbidden for trust_class=%s", ErrPolicyDenied, trust)}
		}
		return r.fixture
	case BackendDocker:
		if r.docker == nil {
			return &UnavailableBackend{Reason: "docker backend not configured"}
		}
		return r.docker
	case BackendLinuxNS:
		if r.linuxNS == nil {
			return &UnavailableBackend{Reason: "linux-ns backend not configured"}
		}
		return r.linuxNS
	case BackendUnavailable:
		return &UnavailableBackend{Reason: "sandbox unavailable by configuration"}
	default:
		return AutoSelectBackend(ctx, r.docker, r.linuxNS)
	}
}

// Run validates req under ValidateAndResolve, picks an isolated backend without host fallback, and returns a bounded ExecutionResult.
func (r *Runner) Run(ctx context.Context, req ExecutionRequest) (*ExecutionResult, error) {
	resolved, err := ValidateAndResolve(req)
	if err != nil {
		return &ExecutionResult{
			OperationID:  req.OperationID,
			Backend:      BackendUnavailable,
			ExitCode:     -1,
			Blocked:      true,
			DenialReason: err.Error(),
		}, err
	}

	backend := r.SelectBackend(ctx, req.PreferredBackend, req.TrustClass)
	if req.RequireAggregateLimits {
		st := backend.Probe(ctx)
		if !st.Available {
			reason := st.BlockerReason
			if reason == "" {
				reason = "selected sandbox backend unavailable"
			}
			return &ExecutionResult{
				OperationID:    resolved.OperationID,
				DisplayCommand: resolved.DisplayCommand,
				Backend:        backend.Kind(),
				SpecSHA256:     resolved.SpecSHA256,
				ExitCode:       -1,
				Blocked:        true,
				DenialReason:   reason,
			}, fmt.Errorf("%w: %s", ErrSandboxBlocker, reason)
		}
		if !st.AggregateLimitsEnforced {
			reason := fmt.Sprintf("backend %s does not enforce aggregate cgroup/container resource limits (%s)", backend.Kind(), st.LimitScopeNote)
			return &ExecutionResult{
				OperationID:             resolved.OperationID,
				DisplayCommand:          resolved.DisplayCommand,
				Backend:                 backend.Kind(),
				SpecSHA256:              resolved.SpecSHA256,
				ExitCode:                -1,
				Blocked:                 true,
				DenialReason:            reason,
				AggregateLimitsEnforced: false,
			}, fmt.Errorf("%w: %s", ErrAggregateLimitsRequired, reason)
		}
	}

	res, execErr := backend.Execute(ctx, resolved)
	if res == nil {
		res = &ExecutionResult{
			OperationID:    resolved.OperationID,
			DisplayCommand: resolved.DisplayCommand,
			Backend:        backend.Kind(),
			SpecSHA256:     resolved.SpecSHA256,
			ExitCode:       -1,
		}
	}
	res.OperationID = resolved.OperationID
	res.DisplayCommand = resolved.DisplayCommand
	res.SpecSHA256 = resolved.SpecSHA256
	if res.Backend == "" {
		res.Backend = backend.Kind()
	}
	return res, execErr
}

func runBoundedProcess(ctx context.Context, cmd *exec.Cmd, resolved *ResolvedExecution, backend BackendKind) (*ExecutionResult, error) {
	return runBoundedProcessWithCgroup(ctx, cmd, resolved, backend, nil)
}

func runBoundedProcessWithCgroup(ctx context.Context, cmd *exec.Cmd, resolved *ResolvedExecution, backend BackendKind, cg *CgroupJobHandle) (*ExecutionResult, error) {
	execCtx, cancel := context.WithTimeout(ctx, resolved.Timeout)
	defer cancel()

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 500 * time.Millisecond

	stdoutBuf := &cappedBuffer{max: resolved.MaxOutputBytes}
	stderrBuf := &cappedBuffer{max: resolved.MaxOutputBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	start := time.Now()
	if err := cmd.Start(); err != nil {
		if cg != nil {
			cg.KillAndCleanup()
		}
		return &ExecutionResult{
			OperationID:    resolved.OperationID,
			DisplayCommand: resolved.DisplayCommand,
			Backend:        backend,
			SpecSHA256:     resolved.SpecSHA256,
			ExitCode:       -1,
			Stdout:         stdoutBuf.String(),
			Stderr:         stderrBuf.String(),
			Duration:       time.Since(start),
		}, err
	}

	pgid := cmd.Process.Pid
	attachOK := false
	if cg != nil {
		if attachErr := cg.AttachPID(pgid); attachErr != nil {
			if resolved.RequireAggregateLimits {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				_ = cmd.Wait()
				cg.KillAndCleanup()
				return &ExecutionResult{
					OperationID:    resolved.OperationID,
					DisplayCommand: resolved.DisplayCommand,
					Backend:        backend,
					SpecSHA256:     resolved.SpecSHA256,
					ExitCode:       -1,
					Blocked:        true,
					DenialReason:   fmt.Sprintf("attach pid to job cgroup: %v", attachErr),
					Duration:       time.Since(start),
				}, fmt.Errorf("%w: attach pid %d to job cgroup: %v", ErrAggregateLimitsRequired, pgid, attachErr)
			}
			cg.KillAndCleanup()
			cg = nil
		} else {
			attachOK = true
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false

	select {
	case waitErr = <-done:
	case <-execCtx.Done():
		timedOut = errors.Is(execCtx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled)
		if cg != nil {
			cg.Kill()
		}
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		waitErr = <-done
	}

	var cgStats CgroupJobStats
	aggEnforced := false
	if cg != nil {
		cgStats = cg.ReadStats()
		aggEnforced = attachOK
		cg.KillAndCleanup()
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

	res := &ExecutionResult{
		OperationID:             resolved.OperationID,
		DisplayCommand:          resolved.DisplayCommand,
		Backend:                 backend,
		SpecSHA256:              resolved.SpecSHA256,
		ExitCode:                exitCode,
		Stdout:                  stdoutBuf.String(),
		Stderr:                  stderrBuf.String(),
		StdoutTruncated:         stdoutBuf.truncated,
		StderrTruncated:         stderrBuf.truncated,
		Duration:                time.Since(start),
		TimedOut:                timedOut,
		AggregateLimitsEnforced: aggEnforced,
		CgroupPeakMemoryBytes:   cgStats.PeakMemoryBytes,
		CgroupCPUUsageUS:        cgStats.CPUUsageUS,
		CgroupPeakPIDs:          cgStats.PeakPIDs,
	}

	if execCtx.Err() != nil {
		return res, fmt.Errorf("%w: %w", ErrExecTimeout, execCtx.Err())
	}
	if exitCode != 0 && !resolved.AllowNonZero {
		return res, fmt.Errorf("%s exited with code %d", resolved.DisplayCommand, exitCode)
	}
	return res, nil
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	origLen := len(p)
	if c.max <= 0 {
		return origLen, nil
	}
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = c.buf.Write(p[:rem])
			c.truncated = true
		} else {
			_, _ = c.buf.Write(p)
		}
	} else {
		c.truncated = true
	}
	return origLen, nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.buf.String()
	if c.truncated {
		s += "\n...[truncated]..."
	}
	return s
}
