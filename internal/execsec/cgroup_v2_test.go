package execsec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestCgroupV2DelegatedEnforcerFailClosedOnUnwritableRoot(t *testing.T) {
	// Simulate non-delegated read-only or missing root: must fail closed cleanly.
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "nonexistent-cgroup-root")
	enforcer := NewCgroupV2DelegatedEnforcer(missing)
	if ok, reason := enforcer.Available(context.Background()); ok || reason == "" {
		t.Fatalf("expected missing cgroup root to be unavailable with reason, got ok=%v reason=%q", ok, reason)
	}

	// Simulate root without required controllers file.
	noCtrlDir := filepath.Join(tmp, "no-ctrls")
	if err := os.MkdirAll(noCtrlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	enforcer = NewCgroupV2DelegatedEnforcer(noCtrlDir)
	if ok, _ := enforcer.Available(context.Background()); ok {
		t.Fatalf("expected dir without cgroup.controllers to be unavailable")
	}

	// CreateJobCgroup must fail closed with ErrAggregateLimitsRequired.
	if _, err := enforcer.CreateJobCgroup(context.Background(), "job-1", 64<<20, 10, 32); !errors.Is(err, ErrAggregateLimitsRequired) {
		t.Fatalf("expected ErrAggregateLimitsRequired, got %v", err)
	}
}

func TestCgroupV2DelegatedEnforcerSimulatedDelegateLifecycle(t *testing.T) {
	// Point HAISE_CGROUP_DELEGATE_DIR at an unwritable dir with valid controllers to verify CreateJobCgroup probe/error handling
	// AND test direct CgroupJobHandle creation/read/kill using a mock delegated dir that pre-seeds files or verifies cleanup.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("memory cpu pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Because kernel cgroupfs auto-populates memory.max/pids.max inside MkdirTemp only inside real cgroupfs,
	// our probe checks those files exist/are writable: so here root correctly reports delegation inactive on plain tmpfs!
	enforcer := NewCgroupV2DelegatedEnforcer(root)
	if ok, reason := enforcer.Available(context.Background()); ok {
		t.Fatalf("expected plain tmpfs directory without kernel cgroup files to report unavailable, reason=%q", reason)
	}

	// Exercise CgroupJobHandle.ReadStats and Kill/KillAndCleanup on a populated handle directory.
	jobDir := filepath.Join(root, "haise-simjob-01")
	if err := os.MkdirAll(jobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "memory.peak"), []byte("12582912\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "pids.peak"), []byte("7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jobDir, "cpu.stat"), []byte("usage_usec 45210\nuser_usec 30000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := &CgroupJobHandle{Path: jobDir}
	if err := h.AttachPID(12345); err != nil {
		t.Fatalf("attach pid to simulated handle: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(jobDir, "cgroup.procs"))
	if err != nil || string(b) != strconv.Itoa(12345) {
		t.Fatalf("expected pid written to cgroup.procs, got %q err=%v", string(b), err)
	}

	h.Kill()
	// Kill alone MUST keep stats files intact for ReadStats before cleanup.
	stats := h.ReadStats()
	if stats.PeakMemoryBytes != 12582912 || stats.PeakPIDs != 7 || stats.CPUUsageUS != 45210 {
		t.Fatalf("unexpected cgroup stats: %+v", stats)
	}

	h.KillAndCleanup()
	if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
		t.Fatalf("expected job cgroup directory to be removed after KillAndCleanup")
	}
}

func TestRunnerRequireAggregateLimitsFailClosedWhenUndelegated(t *testing.T) {
	ws := t.TempDir()
	// Ensure HAISE_CGROUP_DELEGATE_DIR points nowhere valid.
	t.Setenv(EnvCgroupDelegateDir, filepath.Join(ws, "no-cgroup"))

	runner := NewDefaultRunner()
	ctx := context.Background()
	st := NewLinuxNamespaceBackend().Probe(ctx)
	if !st.Available {
		t.Fatalf("expected linux-ns backend available on Linux host, got blocker=%q", st.BlockerReason)
	}
	if st.AggregateLimitsEnforced {
		t.Fatalf("expected AggregateLimitsEnforced=false when HAISE_CGROUP_DELEGATE_DIR is invalid")
	}

	res, err := runner.Run(ctx, ExecutionRequest{
		OperationID:            OpGoTest,
		WorkspaceRoot:          ws,
		TrustClass:             TrustUntrustedRepo,
		NetworkPolicy:          NetworkNone,
		RequireAggregateLimits: true,
		PreferredBackend:       BackendLinuxNS,
		Args:                   []string{"./..."},
	})
	if !errors.Is(err, ErrAggregateLimitsRequired) {
		t.Fatalf("expected ErrAggregateLimitsRequired when aggregate limits required on non-delegated host, got err=%v res=%+v", err, res)
	}
	if res == nil || !res.Blocked || res.AggregateLimitsEnforced {
		t.Fatalf("expected blocked result with AggregateLimitsEnforced=false, got %+v", res)
	}
}
