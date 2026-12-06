package execsec

import (
	"context"
	"errors"
	"time"
)

const ContractVersion = "haise.exec.v1"

var (
	// ErrPolicyDenied indicates a request violated the structured execution allowlist, trust boundary, or env/path rules.
	ErrPolicyDenied = errors.New("EXEC_POLICY_DENIED")
	// ErrSandboxBlocker indicates no real isolation backend is available and host fallback is forbidden.
	ErrSandboxBlocker = errors.New("SANDBOX_BLOCKER")
	// ErrExecTimeout indicates execution exceeded its configured timeout and its process tree was terminated.
	ErrExecTimeout = errors.New("EXEC_TIMEOUT")
	// ErrPathTraversal indicates a workspace or argument path escapes the authorized workspace root (including symlinks).
	ErrPathTraversal = errors.New("EXEC_PATH_TRAVERSAL")
	// ErrLegacyUnsupported indicates a raw shell command string could not be mapped to a safe structured operation.
	ErrLegacyUnsupported = errors.New("EXEC_LEGACY_COMMAND_REJECTED")
	// ErrAggregateLimitsRequired indicates a workload requires aggregate memory/PID isolation not available on the target backend.
	ErrAggregateLimitsRequired = errors.New("AGGREGATE_LIMITS_REQUIRED")
)

// TrustClass classifies the caller origin and determines permitted backends and network policies.
type TrustClass string

const (
	TrustUntrustedModel   TrustClass = "untrusted_model"
	TrustUntrustedRepo    TrustClass = "untrusted_repo"
	TrustTrustedInternal  TrustClass = "trusted_internal"
	TrustSyntheticFixture TrustClass = "synthetic_fixture"
)

// NetworkPolicy determines network namespace access for an execution.
type NetworkPolicy string

const (
	NetworkNone         NetworkPolicy = "none"
	NetworkLoopbackOnly NetworkPolicy = "loopback_only"
)

// BackendKind identifies an execution isolation backend.
type BackendKind string

const (
	BackendAuto        BackendKind = "auto"
	BackendDocker      BackendKind = "docker"
	BackendLinuxNS     BackendKind = "linux-ns"
	BackendFixture     BackendKind = "fixture"
	BackendUnavailable BackendKind = "unavailable"
)

// OperationID names a registered deterministic command template in the HAISE allowlist.
type OperationID string

const (
	OpGoTest        OperationID = "go.test"
	OpGoVet         OperationID = "go.vet"
	OpGoBuild       OperationID = "go.build"
	OpPythonPytest  OperationID = "python.pytest"
	OpRustCargoTest OperationID = "rust.cargo_test"
	OpNodeTest      OperationID = "node.test"
	OpFSFileExists  OperationID = "fs.file_exists"
	OpFixtureExec   OperationID = "fixture.exec"
)

// FixtureExecFn runs deterministic synthetic test fixtures strictly under TrustSyntheticFixture.
type FixtureExecFn func(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error)

// ExecutionRequest is the versioned structured execution contract accepted by the policy engine and sandboxes.
type ExecutionRequest struct {
	Version                string            `json:"version"`
	OperationID            OperationID       `json:"operation_id"`
	Args                   []string          `json:"args,omitempty"`
	WorkDir                string            `json:"work_dir"`
	WorkspaceRoot          string            `json:"workspace_root"`
	TrustClass             TrustClass        `json:"trust_class"`
	NetworkPolicy          NetworkPolicy     `json:"network_policy"`
	PreferredBackend       BackendKind       `json:"preferred_backend,omitempty"`
	ReadOnlyWorkspace      bool              `json:"read_only_workspace"`
	RequireAggregateLimits bool              `json:"require_aggregate_limits,omitempty"`
	Timeout                time.Duration     `json:"timeout"`
	MaxOutputBytes         int               `json:"max_output_bytes,omitempty"`
	MemoryLimitBytes       int64             `json:"memory_limit_bytes,omitempty"`
	CPUQuotaSeconds        int64             `json:"cpu_quota_seconds,omitempty"`
	FileSizeLimitBytes     int64             `json:"file_size_limit_bytes,omitempty"`
	MaxOpenFiles           int64             `json:"max_open_files,omitempty"`
	PIDsLimit              int64             `json:"pids_limit,omitempty"`
	EnvOverrides           map[string]string `json:"env_overrides,omitempty"`
	AllowNonZero           bool              `json:"allow_non_zero,omitempty"`
	FixtureHandler         FixtureExecFn     `json:"-"`
}

// ResolvedExecution is the validated, canonicalized, non-shell invocation ready for an isolation backend.
type ResolvedExecution struct {
	Version                string        `json:"version"`
	OperationID            OperationID   `json:"operation_id"`
	DisplayCommand         string        `json:"display_command"`
	Executable             string        `json:"executable"`
	Argv                   []string      `json:"argv"`
	WorkDir                string        `json:"work_dir"`
	WorkspaceRoot          string        `json:"workspace_root"`
	WorkSubdir             string        `json:"work_subdir"`
	TrustClass             TrustClass    `json:"trust_class"`
	NetworkPolicy          NetworkPolicy `json:"network_policy"`
	ReadOnlyWorkspace      bool          `json:"read_only_workspace"`
	RequireAggregateLimits bool          `json:"require_aggregate_limits,omitempty"`
	Timeout                time.Duration `json:"timeout"`
	MaxOutputBytes         int           `json:"max_output_bytes"`
	MemoryLimitBytes       int64         `json:"memory_limit_bytes"`
	CPUQuotaSeconds        int64         `json:"cpu_quota_seconds"`
	FileSizeLimitBytes     int64         `json:"file_size_limit_bytes"`
	MaxOpenFiles           int64         `json:"max_open_files"`
	PIDsLimit              int64         `json:"pids_limit,omitempty"`
	AllowNonZero           bool          `json:"allow_non_zero,omitempty"`
	Env                    []string      `json:"-"`
	SpecSHA256             string        `json:"spec_sha256"`
	FixtureHandler         FixtureExecFn `json:"-"`
}

// ExecutionResult captures bounded, sandbox-attributed execution outcomes.
type ExecutionResult struct {
	OperationID             OperationID   `json:"operation_id"`
	DisplayCommand          string        `json:"display_command"`
	Backend                 BackendKind   `json:"backend"`
	SpecSHA256              string        `json:"spec_sha256"`
	ExitCode                int           `json:"exit_code"`
	Stdout                  string        `json:"stdout"`
	Stderr                  string        `json:"stderr"`
	StdoutTruncated         bool          `json:"stdout_truncated"`
	StderrTruncated         bool          `json:"stderr_truncated"`
	Duration                time.Duration `json:"duration"`
	TimedOut                bool          `json:"timed_out"`
	Blocked                 bool          `json:"blocked"`
	DenialReason            string        `json:"denial_reason,omitempty"`
	AggregateLimitsEnforced bool          `json:"aggregate_limits_enforced"`
	CgroupPeakMemoryBytes   uint64        `json:"cgroup_peak_memory_bytes,omitempty"`
	CgroupCPUUsageUS        int64         `json:"cgroup_cpu_usage_us,omitempty"`
	CgroupPeakPIDs          int64         `json:"cgroup_peak_pids,omitempty"`
}

// BackendStatus reports live readiness and isolation posture for a sandbox backend.
type BackendStatus struct {
	Kind                    BackendKind `json:"kind"`
	Available               bool        `json:"available"`
	Readiness               string      `json:"readiness"`
	IsolationDetail         string      `json:"isolation_detail"`
	BlockerReason           string      `json:"blocker_reason,omitempty"`
	Image                   string      `json:"image,omitempty"`
	AggregateLimitsEnforced bool        `json:"aggregate_limits_enforced"`
	LimitScopeNote          string      `json:"limit_scope_note,omitempty"`
}

// Backend executes already-validated ResolvedExecution contracts within an isolation boundary.
type Backend interface {
	Kind() BackendKind
	Probe(ctx context.Context) BackendStatus
	Execute(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error)
}
