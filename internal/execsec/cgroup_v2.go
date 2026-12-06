package execsec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const EnvCgroupDelegateDir = "HAISE_CGROUP_DELEGATE_DIR"

// CgroupJobStats holds observed kernel cgroup v2 accounting metrics for one bounded job tree.
type CgroupJobStats struct {
	PeakMemoryBytes uint64
	CPUUsageUS      int64
	PeakPIDs        int64
}

// CgroupV2DelegatedEnforcer creates and tears down per-job cgroup v2 subtrees when
// unprivileged user delegation (e.g. systemd Delegate=yes or HAISE_CGROUP_DELEGATE_DIR) is present.
type CgroupV2DelegatedEnforcer struct {
	delegateRoot string
}

// NewCgroupV2DelegatedEnforcer resolves a delegated cgroup v2 root directory if explicitly set or inferred from /proc/self/cgroup.
func NewCgroupV2DelegatedEnforcer(rootOverride string) *CgroupV2DelegatedEnforcer {
	root := strings.TrimSpace(rootOverride)
	if root == "" {
		root = strings.TrimSpace(os.Getenv(EnvCgroupDelegateDir))
	}
	if root == "" {
		if b, err := os.ReadFile("/proc/self/cgroup"); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
				parts := strings.SplitN(line, ":", 3)
				if len(parts) == 3 && parts[0] == "0" {
					rel := strings.TrimSpace(parts[2])
					if rel != "" && rel != "/" {
						root = filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(rel, "/"))
					}
					break
				}
			}
		}
	}
	return &CgroupV2DelegatedEnforcer{delegateRoot: root}
}

// Root returns the configured or discovered cgroup v2 directory path.
func (e *CgroupV2DelegatedEnforcer) Root() string {
	return e.delegateRoot
}

// Available probes whether child cgroups can actually be created and populated with memory, cpu, and pids limits.
// It fails closed without requiring privilege escalation on non-delegated systems such as devbox.
func (e *CgroupV2DelegatedEnforcer) Available(_ context.Context) (bool, string) {
	if strings.TrimSpace(e.delegateRoot) == "" {
		return false, "cgroup v2 delegated root not found"
	}
	info, err := os.Lstat(e.delegateRoot)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Sprintf("cgroup v2 root %q inaccessible or non-directory", e.delegateRoot)
	}
	ctrlPath := filepath.Join(e.delegateRoot, "cgroup.controllers")
	ctrlBytes, err := os.ReadFile(ctrlPath)
	if err != nil {
		return false, fmt.Sprintf("read %s failed: %v", ctrlPath, err)
	}
	ctrls := strings.Fields(string(ctrlBytes))
	has := make(map[string]bool, len(ctrls))
	for _, c := range ctrls {
		has[c] = true
	}
	if !has["memory"] || !has["pids"] || !has["cpu"] {
		return false, fmt.Sprintf("delegated cgroup lacks required controllers (memory/cpu/pids): %q", strings.TrimSpace(string(ctrlBytes)))
	}

	probeDir, err := os.MkdirTemp(e.delegateRoot, "haise-cg-probe-*")
	if err != nil {
		return false, fmt.Sprintf("cgroup v2 delegation inactive (cannot create child cgroup under %s: %v)", e.delegateRoot, err)
	}
	defer func() { _ = os.RemoveAll(probeDir) }()

	// Attempt to enable memory, pids, cpu subtree controllers if not already visible in probe child.
	if _, statErr := os.Stat(filepath.Join(probeDir, "memory.max")); statErr != nil {
		_ = os.WriteFile(filepath.Join(e.delegateRoot, "cgroup.subtree_control"), []byte("+memory +cpu +pids"), 0o644)
	}
	for _, required := range []string{"memory.max", "pids.max", "cpu.max", "cgroup.procs"} {
		p := filepath.Join(probeDir, required)
		f, oErr := os.OpenFile(p, os.O_RDWR, 0)
		if oErr != nil {
			return false, fmt.Sprintf("cgroup v2 controller file %s not writable (%v)", required, oErr)
		}
		_ = f.Close()
	}
	return true, "delegated cgroup v2 root writable (" + e.delegateRoot + ")"
}

// CgroupJobHandle owns a per-job cgroup v2 subtree for its lifetime.
type CgroupJobHandle struct {
	Path string
}

// CreateJobCgroup creates an isolated per-job cgroup subtree and configures memory.max, cpu.max, and pids.max.
func (e *CgroupV2DelegatedEnforcer) CreateJobCgroup(ctx context.Context, jobID string, memBytes, cpuSeconds, pidsLimit int64) (*CgroupJobHandle, error) {
	ok, reason := e.Available(ctx)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrAggregateLimitsRequired, reason)
	}

	randBuf := make([]byte, 4)
	_, _ = rand.Read(randBuf)
	safeID := sanitizeCGName(jobID)
	if safeID == "" {
		safeID = "job"
	}
	dir := filepath.Join(e.delegateRoot, fmt.Sprintf("haise-%s-%s", safeID, hex.EncodeToString(randBuf)))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir job cgroup: %w", err)
	}

	cleanupOnErr := func(err error) (*CgroupJobHandle, error) {
		_ = os.RemoveAll(dir)
		return nil, err
	}

	if memBytes > 0 {
		if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.FormatInt(memBytes, 10)), 0o644); err != nil {
			return cleanupOnErr(fmt.Errorf("set cgroup memory.max: %w", err))
		}
		_ = os.WriteFile(filepath.Join(dir, "memory.oom.group"), []byte("1"), 0o644)
	}
	if pidsLimit <= 0 {
		pidsLimit = 128
	}
	if err := os.WriteFile(filepath.Join(dir, "pids.max"), []byte(strconv.FormatInt(pidsLimit, 10)), 0o644); err != nil {
		return cleanupOnErr(fmt.Errorf("set cgroup pids.max: %w", err))
	}
	if cpuSeconds > 0 {
		// Enforce 1 vCPU equivalent quota cadence (100000us per 100000us window) for aggregate CPU accounting.
		_ = os.WriteFile(filepath.Join(dir, "cpu.max"), []byte("100000 100000"), 0o644)
	}

	return &CgroupJobHandle{Path: dir}, nil
}

// AttachPID places pid into the job cgroup's cgroup.procs so the process and all descendants are tracked and bounded.
func (h *CgroupJobHandle) AttachPID(pid int) error {
	if h == nil || h.Path == "" || pid <= 0 {
		return fmt.Errorf("invalid cgroup handle or pid")
	}
	return os.WriteFile(filepath.Join(h.Path, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644)
}

// ReadStats collects memory.peak, pids.peak, and cpu.stat usage_usec if exposed by the cgroup subtree.
func (h *CgroupJobHandle) ReadStats() CgroupJobStats {
	var stats CgroupJobStats
	if h == nil || h.Path == "" {
		return stats
	}
	if v, ok := readUintCG(filepath.Join(h.Path, "memory.peak")); ok {
		stats.PeakMemoryBytes = v
	} else if v, ok := readUintCG(filepath.Join(h.Path, "memory.current")); ok {
		stats.PeakMemoryBytes = v
	}
	if v, ok := readIntCG(filepath.Join(h.Path, "pids.peak")); ok {
		stats.PeakPIDs = v
	} else if v, ok := readIntCG(filepath.Join(h.Path, "pids.current")); ok {
		stats.PeakPIDs = v
	}
	if b, err := os.ReadFile(filepath.Join(h.Path, "cpu.stat")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "usage_usec" {
				if v, pErr := strconv.ParseInt(fields[1], 10, 64); pErr == nil {
					stats.CPUUsageUS = v
				}
			}
		}
	}
	return stats
}

// Kill atomically kills any lingering processes in the cgroup (via cgroup.kill and SIGKILL fallback) while preserving stats files for reading.
func (h *CgroupJobHandle) Kill() {
	if h == nil || h.Path == "" {
		return
	}
	_ = os.WriteFile(filepath.Join(h.Path, "cgroup.kill"), []byte("1"), 0o644)
	if b, err := os.ReadFile(filepath.Join(h.Path, "cgroup.procs")); err == nil {
		for _, line := range strings.Fields(string(b)) {
			if pid, pErr := strconv.Atoi(line); pErr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
}

// KillAndCleanup atomically kills any lingering processes in the cgroup and removes the job cgroup directory.
func (h *CgroupJobHandle) KillAndCleanup() {
	if h == nil || h.Path == "" {
		return
	}
	h.Kill()
	_ = os.RemoveAll(h.Path)
}

func readUintCG(p string) (uint64, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	return v, err == nil
}

func readIntCG(p string) (int64, bool) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil
}

func sanitizeCGName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 24 {
			break
		}
	}
	return b.String()
}
