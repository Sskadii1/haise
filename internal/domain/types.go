package domain

import (
	"time"
)

// TaskState represents the deterministic lifecycle state of a HAISE task.
type TaskState string

const (
	StateSubmitted        TaskState = "SUBMITTED"
	StateValidating       TaskState = "VALIDATING"
	StateQueued           TaskState = "QUEUED"
	StateAnalyzing        TaskState = "ANALYZING"
	StateDebating         TaskState = "DEBATING"
	StatePlanning         TaskState = "PLANNING"
	StateExecuting        TaskState = "EXECUTING"
	StateVerifying        TaskState = "VERIFYING"
	StateReviewing        TaskState = "REVIEWING"
	StateAwaitingApproval TaskState = "AWAITING_APPROVAL"
	StateReworkRequested  TaskState = "REWORK_REQUESTED"
	StateRetrying         TaskState = "RETRYING"
	StatePaused           TaskState = "PAUSED"
	StateCancelling       TaskState = "CANCELLING"
	StateCancelled        TaskState = "CANCELLED"
	StateCompleted        TaskState = "COMPLETED"
	StateFailed           TaskState = "FAILED"
	StateEscalated        TaskState = "ESCALATED"
)

// ComplexityClass classifies whether a task uses the simplified trivial fast-path
// or the full Dual-Sublead engineering loop.
type ComplexityClass string

const (
	ComplexityTrivial ComplexityClass = "trivial"
	ComplexityComplex ComplexityClass = "complex"
)

// AgentRole identifies the seven logical agent roles in HAISE.
type AgentRole string

const (
	RoleSubleadA   AgentRole = "sublead_a"
	RoleSubleadB   AgentRole = "sublead_b"
	RoleWorker1    AgentRole = "worker_1"
	RoleWorker2    AgentRole = "worker_2"
	RoleWorker3    AgentRole = "worker_3"
	RoleWorker4    AgentRole = "worker_4"
	RoleSupervisor AgentRole = "supervisor"
)

// NodeRole defines the permitted operational responsibility of a physical or cloud node.
type NodeRole string

const (
	NodeRoleClientOnly     NodeRole = "client_only"
	NodeRoleControlPlane   NodeRole = "control_plane"
	NodeRoleWorker         NodeRole = "worker"
	NodeRoleEphemeralColab NodeRole = "ephemeral_colab"
)

// AgentIdentity separates logical agent roles from provider configs and accounts.
type AgentIdentity struct {
	ID   string    `json:"id"`
	Role AgentRole `json:"role"`
	Name string    `json:"name"`
}

// ProviderConfig describes an IntelligenceProvider backend and its strict limits.
type ProviderConfig struct {
	ID                  string   `json:"id"`
	Type                string   `json:"type"` // mock, cli-codex, cli-antigravity, cli-copilot, local-llm
	BinaryOrEndpoint    string   `json:"binary_or_endpoint"`
	ConcurrencyLimit    int      `json:"concurrency_limit"`
	AccountID           string   `json:"account_id"`
	AutoAccountRotation bool     `json:"auto_account_rotation"` // MUST remain false per policy
	BackupAccounts      []string `json:"backup_accounts,omitempty"`
}

// AccountBinding explicitly links a logical agent identity to a single authenticated account
// on a provider without sharing credentials or performing automatic quota circumvention.
type AccountBinding struct {
	ID              string    `json:"id"`
	AgentID         string    `json:"agent_id"`
	ProviderID      string    `json:"provider_id"`
	AccountLabel    string    `json:"account_label"`
	NodeID          string    `json:"node_id"`
	ConcurrencyCap  int       `json:"concurrency_cap"`
	CreatedAt       time.Time `json:"created_at"`
}

// NodeInfo describes a registered compute or client node.
type NodeInfo struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Role          NodeRole          `json:"role"`
	Capabilities  map[string]string `json:"capabilities"`
	Status        string            `json:"status"` // online, offline, degraded
	TokenHash     string            `json:"-"`
	LastHeartbeat time.Time         `json:"last_heartbeat"`
	LeaseEpoch    int64             `json:"lease_epoch"`
	CreatedAt     time.Time         `json:"created_at"`
}

// Project represents a registered software engineering or research repository.
type Project struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	RepoPath          string    `json:"repo_path"`
	DefaultBranch     string    `json:"default_branch"`
	VerifyCommand     string    `json:"verify_command"`
	RequireApproval   bool      `json:"require_approval"`
	SecurityLabScope  bool      `json:"security_lab_scope"`
	ScopeManifestPath string    `json:"scope_manifest_path,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// Task represents the authoritative unit of orchestrated engineering work.
type Task struct {
	ID              string          `json:"id"`
	IdempotencyKey  string          `json:"idempotency_key,omitempty"`
	ProjectID       string          `json:"project_id"`
	Title           string          `json:"title"`
	Description     string          `json:"description"`
	Complexity      ComplexityClass `json:"complexity"`
	ProviderID      string          `json:"provider_id"`
	State           TaskState       `json:"state"`
	PrePauseState   TaskState       `json:"pre_pause_state,omitempty"`
	Priority        int             `json:"priority"`
	BaselineCommit  string          `json:"baseline_commit"`
	WorkspacePath   string          `json:"workspace_path"`
	AssignedNodeID  string          `json:"assigned_node_id"`
	LeaseOwner      string          `json:"lease_owner,omitempty"`
	LeaseToken      int64           `json:"lease_token"`
	LeaseExpiresAt  *time.Time      `json:"lease_expires_at,omitempty"`
	VerifyCommand   string          `json:"verify_command"`
	RequireApproval bool            `json:"require_approval"`
	SpecPayload     string          `json:"spec_payload,omitempty"`
	ToolCategory    string          `json:"tool_category,omitempty"` // standard, security_research, external_publish
	MaxRetries      int             `json:"max_retries"`
	RetryCount      int             `json:"retry_count"`
	MaxReworkCycles int             `json:"max_rework_cycles"`
	ReworkCount     int             `json:"rework_count"`
	MaxDebateRounds int             `json:"max_debate_rounds"`
	BudgetSeconds   int             `json:"budget_seconds"`
	MASTFailureCode string          `json:"mast_failure_code,omitempty"`
	ErrorMessage    string          `json:"error_message,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
	CompletedAt     *time.Time      `json:"completed_at,omitempty"`
}

// TaskLedger tracks verified facts, assumptions, baseline commit, and structured plan steps
// following the Magentic-One ledger architecture.
type TaskLedger struct {
	TaskID         string    `json:"task_id"`
	BaselineSHA    string    `json:"baseline_sha"`
	KnownFacts     []string  `json:"known_facts"`
	Assumptions    []string  `json:"assumptions"`
	PlanSteps      []string  `json:"plan_steps"`
	ReworkFeedback []string  `json:"rework_feedback"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// ProgressLedger tracks step execution progress, stall signals, loop counters, and recovery decisions.
type ProgressLedger struct {
	TaskID            string    `json:"task_id"`
	CurrentStep       string    `json:"current_step"`
	LoopCount         int       `json:"loop_count"`
	RepeatedFailCount int       `json:"repeated_fail_count"`
	LastAttemptHash   string    `json:"last_attempt_hash,omitempty"`
	Stalled           bool      `json:"stalled"`
	StallReason       string    `json:"stall_reason,omitempty"`
	NextAction        string    `json:"next_action"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// HypothesisRecord stores blinded Sublead commits and revealed analyses.
type HypothesisRecord struct {
	ID               string     `json:"id"`
	TaskID           string     `json:"task_id"`
	AgentRole        AgentRole  `json:"agent_role"`
	Round            int        `json:"round"`
	CommitmentSHA256 string     `json:"commitment_sha256"`
	PayloadJSON      string     `json:"payload_json"`
	Revealed         bool       `json:"revealed"`
	CreatedAt        time.Time  `json:"created_at"`
	RevealedAt       *time.Time `json:"revealed_at,omitempty"`
}

// EvidenceRecord captures immutable verification execution evidence bound to commit and artifact hashes.
type EvidenceRecord struct {
	ID            string    `json:"id"`
	TaskID        string    `json:"task_id"`
	Step          string    `json:"step"`
	CommitSHA     string    `json:"commit_sha"`
	ArtifactHash  string    `json:"artifact_hash"`
	Command       string    `json:"command"`
	ExitCode      int       `json:"exit_code"`
	StdoutExcerpt string    `json:"stdout_excerpt"`
	StderrExcerpt string    `json:"stderr_excerpt"`
	DurationMs    int64     `json:"duration_ms"`
	Verified      bool      `json:"verified"`
	CreatedAt     time.Time `json:"created_at"`
}

// ApprovalStatus represents the decision state of a human or policy approval gate.
type ApprovalStatus string

const (
	ApprovalPending         ApprovalStatus = "pending"
	ApprovalApproved        ApprovalStatus = "approved"
	ApprovalRejected        ApprovalStatus = "rejected"
	ApprovalReworkRequested ApprovalStatus = "rework_requested"
)

// ApprovalRecord tracks mandatory approval gates and operator decisions.
type ApprovalRecord struct {
	ID          string         `json:"id"`
	TaskID      string         `json:"task_id"`
	GateType    string         `json:"gate_type"`
	Status      ApprovalStatus `json:"status"`
	RequestedBy string         `json:"requested_by"`
	DecidedBy   string         `json:"decided_by,omitempty"`
	Reason      string         `json:"reason,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	DecidedAt   *time.Time     `json:"decided_at,omitempty"`
}

// Checkpoint records durable control-plane recovery state for an active task.
type Checkpoint struct {
	ID           string    `json:"id"`
	TaskID       string    `json:"task_id"`
	State        TaskState `json:"state"`
	Step         string    `json:"step"`
	BaselineSHA  string    `json:"baseline_sha"`
	Workspace    string    `json:"workspace_path"`
	MetadataJSON string    `json:"metadata_json"`
	CreatedAt    time.Time `json:"created_at"`
}

// Event is an ordered durable control-plane event journal entry for CLI and SSE streaming.
type Event struct {
	Seq         int64     `json:"seq"`
	TaskID      string    `json:"task_id,omitempty"`
	ProjectID   string    `json:"project_id,omitempty"`
	Type        string    `json:"type"`
	Actor       string    `json:"actor"`
	PayloadJSON string    `json:"payload_json"`
	CreatedAt   time.Time `json:"created_at"`
}
