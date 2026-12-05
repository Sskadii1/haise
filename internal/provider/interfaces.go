package provider

import (
	"context"
	"time"

	"github.com/Sskadii1/haise/internal/execsec"
)

// ReadinessState classifies provider or external CLI availability honestly.
type ReadinessState string

const (
	ReadinessReady           ReadinessState = "READY"
	ReadinessConfigBlocker   ReadinessState = "CONFIG_BLOCKER"
	ReadinessAuthBlocker     ReadinessState = "AUTH_BLOCKER"
	ReadinessResourceBlocker ReadinessState = "RESOURCE_BLOCKER"
	ReadinessSandboxBlocker  ReadinessState = "SANDBOX_BLOCKER"
)

// CapabilityStatus describes probed availability and capabilities of a provider or tool.
type CapabilityStatus struct {
	ID        string         `json:"id"`
	Kind      string         `json:"kind"` // intelligence | compute | toolchain
	Readiness ReadinessState `json:"readiness"`
	Available bool           `json:"available"`
	Binary    string         `json:"binary,omitempty"`
	Detail    string         `json:"detail,omitempty"`
	CheckedAt time.Time      `json:"checked_at"`
}

// TurnInput passes isolated workspace context and instructions to an IntelligenceProvider.
type TurnInput struct {
	TaskID                string
	ChildTaskID           string
	PlanTaskID            string
	AgentRole             string
	WorkerRole            string
	Phase                 string // worker_execution | sublead_analysis | sublead_debate
	ReadOnly              bool
	RequireContainment    bool
	SessionID             string
	AccountID             string
	NodeID                string
	Title                 string
	Description           string
	SpecPayload           string
	StructuredContextJSON string
	WorkspacePath         string
	BaselineSHA           string
	CandidateBaseSHA      string
	AuthorizedScope       []string
	ReworkFeedback        []string
	Round                 int
}

// TurnOutput represents the structured result of a single IntelligenceProvider turn.
type TurnOutput struct {
	ProviderID      string   `json:"provider_id"`
	Summary         string   `json:"summary"`
	StructuredJSON  string   `json:"structured_json,omitempty"`
	FilesChanged    []string `json:"files_changed"`
	ClaimedComplete bool     `json:"claimed_complete"`
	Stdout          string   `json:"stdout,omitempty"`
	Stderr          string   `json:"stderr,omitempty"`
	InputTokens     *int64   `json:"input_tokens,omitempty"`
	OutputTokens    *int64   `json:"output_tokens,omitempty"`
	DurationMs      int64    `json:"duration_ms"`
}

// IntelligenceProvider abstracts model reasoning and coding agent execution independently from hardware nodes.
type IntelligenceProvider interface {
	ID() string
	Probe(ctx context.Context) CapabilityStatus
	ExecuteTurn(ctx context.Context, input TurnInput) (*TurnOutput, error)
}

// HardwareProfile describes discovered compute resources on a node.
type HardwareProfile struct {
	NodeID         string `json:"node_id"`
	Hostname       string `json:"hostname"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	CPUCores       int    `json:"cpu_cores"`
	CPUModel       string `json:"cpu_model"`
	TotalRAMBytes  uint64 `json:"total_ram_bytes"`
	AvailRAMBytes  uint64 `json:"avail_ram_bytes"`
	ProcessRSSBytes uint64 `json:"process_rss_bytes"`
	GPUName        string `json:"gpu_name,omitempty"`
	GPUVRAMMB      int    `json:"gpu_vram_mb,omitempty"`
}

// WorkspaceSpec defines an isolated workspace request on a ComputeProvider.
type WorkspaceSpec struct {
	TaskID      string
	LeaseToken  int64
	RepoPath    string
	BaselineSHA string
}

// Workspace tracks an active isolated execution directory.
type Workspace struct {
	TaskID      string `json:"task_id"`
	LeaseToken  int64  `json:"lease_token"`
	RepoPath    string `json:"repo_path"`
	Path        string `json:"path"`
	BaselineSHA string `json:"baseline_sha"`
}

// ExecSpec defines a deterministic command execution inside an isolated workspace.
type ExecSpec struct {
	WorkDir string
	Command string
	Env     []string
	Timeout time.Duration
}

// ExecResult records bounded execution output and timing.
type ExecResult struct {
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	TimedOut   bool   `json:"timed_out"`
	DurationMs int64  `json:"duration_ms"`
}

// ComputeProvider abstracts hardware discovery, workspace isolation, execution, and cleanup.
// ProviderProcessSpec describes a direct host execution for an authenticated external CLI provider with scoped credentials.
type ProviderProcessSpec struct {
	ProviderID string
	WorkDir    string
	Binary     string
	Argv       []string
	Timeout    time.Duration
}

// ComputeProvider abstracts local, containerized, and remote node execution backends.
type ComputeProvider interface {
	ID() string
	WorkRoot() string
	DiscoverHardware(ctx context.Context) (*HardwareProfile, error)
	SandboxStatus(ctx context.Context) []execsec.BackendStatus
	CreateWorkspace(ctx context.Context, spec WorkspaceSpec) (*Workspace, error)
	RunCommand(ctx context.Context, spec ExecSpec) (*ExecResult, error)
	RunSandboxed(ctx context.Context, req execsec.ExecutionRequest) (*execsec.ExecutionResult, error)
	RunProviderProcess(ctx context.Context, spec ProviderProcessSpec) (*ExecResult, error)
	DiffWorkspace(ctx context.Context, ws *Workspace) (diffText string, headSHA string, diffSHA256 string, err error)
	CleanupWorkspace(ctx context.Context, ws *Workspace) error
}
