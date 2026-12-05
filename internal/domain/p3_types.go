package domain

import (
	"fmt"
	"time"
)

const WorkerResultContractVersion = "haise.p3.worker_result.v1"

// WorkerRole identifies dynamically assigned logical worker responsibilities (not permanently bound to slots).
type WorkerRole string

const (
	WorkerRoleExploration        WorkerRole = "exploration"
	WorkerRoleImplementation     WorkerRole = "implementation"
	WorkerRoleTestEngineering    WorkerRole = "test_engineering"
	WorkerRoleDebugging          WorkerRole = "debugging"
	WorkerRoleIntegrationSupport WorkerRole = "integration_support"
	WorkerRoleIndependentReview  WorkerRole = "independent_review"
)

// ChildTaskState tracks durable per-child execution and integration lifecycle.
type ChildTaskState string

const (
	ChildPending             ChildTaskState = "PENDING"
	ChildReady               ChildTaskState = "READY"
	ChildQueued              ChildTaskState = "QUEUED"
	ChildRunning             ChildTaskState = "RUNNING"
	ChildVerifying           ChildTaskState = "VERIFYING"
	ChildAwaitingIntegration ChildTaskState = "AWAITING_INTEGRATION"
	ChildIntegrating         ChildTaskState = "INTEGRATING"
	ChildCompleted           ChildTaskState = "COMPLETED"
	ChildFailed              ChildTaskState = "FAILED"
	ChildBlockedDependency   ChildTaskState = "BLOCKED_DEPENDENCY"
	ChildRetrying            ChildTaskState = "RETRYING"
	ChildReworkRequired      ChildTaskState = "REWORK_REQUIRED"
	ChildCancelled           ChildTaskState = "CANCELLED"
	ChildEscalated           ChildTaskState = "ESCALATED"
)

// IsChildTerminal returns true when a child task cannot progress further.
func IsChildTerminal(s ChildTaskState) bool {
	switch s {
	case ChildCompleted, ChildFailed, ChildBlockedDependency, ChildCancelled, ChildEscalated:
		return true
	default:
		return false
	}
}

// IsChildInFlight returns true when a child task is actively running or integrating and requires crash recovery.
func IsChildInFlight(s ChildTaskState) bool {
	switch s {
	case ChildRunning, ChildVerifying, ChildIntegrating, ChildQueued, ChildAwaitingIntegration, ChildRetrying, ChildReworkRequired:
		return true
	default:
		return false
	}
}

var allowedChildTransitions = map[ChildTaskState]map[ChildTaskState]bool{
	ChildPending: {
		ChildReady:             true,
		ChildQueued:            true,
		ChildBlockedDependency: true,
		ChildCancelled:         true,
		ChildFailed:            true,
		ChildEscalated:         true,
	},
	ChildReady: {
		ChildQueued:            true,
		ChildRunning:           true,
		ChildBlockedDependency: true,
		ChildCancelled:         true,
		ChildFailed:            true,
		ChildEscalated:         true,
	},
	ChildQueued: {
		ChildRunning:           true,
		ChildBlockedDependency: true,
		ChildCancelled:         true,
		ChildFailed:            true,
		ChildEscalated:         true,
	},
	ChildRunning: {
		ChildVerifying:           true,
		ChildAwaitingIntegration: true,
		ChildRetrying:            true,
		ChildReworkRequired:      true,
		ChildFailed:              true,
		ChildCancelled:           true,
		ChildEscalated:           true,
	},
	ChildVerifying: {
		ChildAwaitingIntegration: true,
		ChildRetrying:            true,
		ChildReworkRequired:      true,
		ChildFailed:              true,
		ChildCancelled:           true,
		ChildEscalated:           true,
	},
	ChildAwaitingIntegration: {
		ChildIntegrating:    true,
		ChildCompleted:      true,
		ChildRetrying:       true,
		ChildReworkRequired: true,
		ChildFailed:         true,
		ChildCancelled:      true,
		ChildEscalated:      true,
	},
	ChildIntegrating: {
		ChildCompleted:           true,
		ChildAwaitingIntegration: true,
		ChildRetrying:            true,
		ChildReworkRequired:      true,
		ChildFailed:              true,
		ChildCancelled:           true,
		ChildEscalated:           true,
	},
	ChildRetrying: {
		ChildQueued:            true,
		ChildReady:             true,
		ChildBlockedDependency: true,
		ChildCancelled:         true,
		ChildFailed:            true,
		ChildEscalated:         true,
	},
	ChildReworkRequired: {
		ChildQueued:            true,
		ChildReady:             true,
		ChildBlockedDependency: true,
		ChildCancelled:         true,
		ChildFailed:            true,
		ChildEscalated:         true,
	},
	ChildCompleted:         {},
	ChildFailed:            {},
	ChildBlockedDependency: {},
	ChildCancelled:         {},
	ChildEscalated:         {},
}

// ValidateChildTransition checks whether from -> to is permitted in the child state machine.
func ValidateChildTransition(from, to ChildTaskState) error {
	targets, ok := allowedChildTransitions[from]
	if !ok || !targets[to] {
		return fmt.Errorf("illegal child task state transition %s -> %s", from, to)
	}
	return nil
}

// ResourceRequest specifies expected execution budget and workload class for resource-aware admission.
type ResourceRequest struct {
	MemoryMB      int64  `json:"memory_mb"`
	CPUMilli      int64  `json:"cpu_milli"`
	DiskMB        int64  `json:"disk_mb"`
	WorkloadClass string `json:"workload_class"` // io | cpu
}

// ExecutionPermissions enforces least-privilege sandbox and containment constraints on a child execution.
type ExecutionPermissions struct {
	ReadOnly               bool `json:"read_only"`
	AllowNetwork           bool `json:"allow_network"`
	RequireContainment     bool `json:"require_containment"`
	RequireSandbox         bool `json:"require_sandbox"`
	RequireAggregateLimits bool `json:"require_aggregate_limits,omitempty"`
}

// DependencyArtifactRef records the verified output artifact and integrated commit inherited from an upstream dependency.
type DependencyArtifactRef struct {
	ChildTaskID      string `json:"child_task_id"`
	PlanTaskID       string `json:"plan_task_id"`
	ArtifactHash     string `json:"artifact_hash"`
	DiffHash         string `json:"diff_hash"`
	IntegratedCommit string `json:"integrated_commit"`
}

// ChildTask is a durable DAG node materialized from a validated SynthesizedEngineeringPlan.
type ChildTask struct {
	ID                      string                  `json:"id"`
	ParentTaskID            string                  `json:"parent_task_id"`
	ParentAttempt           int                     `json:"parent_attempt"`
	PlanTaskID              string                  `json:"plan_task_id"`
	Title                   string                  `json:"title"`
	Module                  string                  `json:"module,omitempty"`
	ApprovedPlanHash        string                  `json:"approved_plan_hash"`
	BaselineCommit          string                  `json:"baseline_commit"`
	DependencyCandidateBase string                  `json:"dependency_candidate_base,omitempty"`
	Dependencies            []string                `json:"dependencies,omitempty"`
	DependencyArtifacts     []DependencyArtifactRef `json:"dependency_artifacts,omitempty"`
	ExpectedInterfaces      []string                `json:"expected_interfaces,omitempty"`
	AcceptanceCriteria      []string                `json:"acceptance_criteria,omitempty"`
	AuthorizedScope         []string                `json:"authorized_scope"`
	VerifyCommand           string                  `json:"verify_command,omitempty"`
	ResourceRequest         ResourceRequest         `json:"resource_request"`
	ExecutionPermissions    ExecutionPermissions    `json:"execution_permissions"`
	TargetNodeID            string                  `json:"target_node_id,omitempty"`
	ProviderID              string                  `json:"provider_id"`
	AccountID               string                  `json:"account_id,omitempty"`
	AssignedWorkerID        AgentRole               `json:"assigned_worker_id,omitempty"`
	AssignedWorkerRole      WorkerRole              `json:"assigned_worker_role,omitempty"`
	Priority                int                     `json:"priority"`
	MaxRetries              int                     `json:"max_retries"`
	RetryCount              int                     `json:"retry_count"`
	MaxReworkCycles         int                     `json:"max_rework_cycles"`
	ReworkCount             int                     `json:"rework_count"`
	BudgetSeconds           int                     `json:"budget_seconds"`
	State                   ChildTaskState          `json:"state"`
	CurrentAttempt          int                     `json:"current_attempt"`
	LeaseOwner              string                  `json:"lease_owner,omitempty"`
	LeaseToken              int64                   `json:"lease_token"`
	LeaseExpiresAt          *time.Time              `json:"lease_expires_at,omitempty"`
	WorkspaceID             string                  `json:"workspace_id,omitempty"`
	WorkspacePath           string                  `json:"workspace_path,omitempty"`
	ArtifactID              string                  `json:"artifact_id,omitempty"`
	ArtifactHash            string                  `json:"artifact_hash,omitempty"`
	DiffHash                string                  `json:"diff_hash,omitempty"`
	IntegratedCommit        string                  `json:"integrated_commit,omitempty"`
	ResultJSON              string                  `json:"result_json,omitempty"`
	ConflictReportJSON      string                  `json:"conflict_report_json,omitempty"`
	ReworkFeedback          []string                `json:"rework_feedback,omitempty"`
	MASTFailureCode         string                  `json:"mast_failure_code,omitempty"`
	ErrorMessage            string                  `json:"error_message,omitempty"`
	QueuedAt                *time.Time              `json:"queued_at,omitempty"`
	StartedAt               *time.Time              `json:"started_at,omitempty"`
	CompletedAt             *time.Time              `json:"completed_at,omitempty"`
	CreatedAt               time.Time               `json:"created_at"`
	UpdatedAt               time.Time               `json:"updated_at"`
}

// ChildAttempt captures a single isolated execution attempt for a ChildTask.
type ChildAttempt struct {
	ID                  string     `json:"id"`
	ChildTaskID         string     `json:"child_task_id"`
	ParentTaskID        string     `json:"parent_task_id"`
	AttemptNumber       int        `json:"attempt_number"`
	WorkerID            AgentRole  `json:"worker_id"`
	WorkerRole          WorkerRole `json:"worker_role"`
	ProviderID          string     `json:"provider_id"`
	AccountID           string     `json:"account_id,omitempty"`
	NodeID              string     `json:"node_id"`
	LeaseToken          int64      `json:"lease_token"`
	WorkspaceID         string     `json:"workspace_id"`
	WorkspacePath       string     `json:"workspace_path"`
	BaseCommit          string     `json:"base_commit"`
	CandidateBaseCommit string     `json:"candidate_base_commit"`
	Status              string     `json:"status"` // RUNNING | COMPLETED | FAILED | CANCELLED | STALE
	ExitCode            int        `json:"exit_code"`
	DiffHash            string     `json:"diff_hash,omitempty"`
	ArtifactPath        string     `json:"artifact_path,omitempty"`
	ArtifactHash        string     `json:"artifact_hash,omitempty"`
	ChangedFiles        []string   `json:"changed_files,omitempty"`
	ResultJSON          string     `json:"result_json,omitempty"`
	ErrorMessage        string     `json:"error_message,omitempty"`
	ObservedMemBytes    uint64     `json:"observed_mem_bytes"`
	QueueWaitMs         int64      `json:"queue_wait_ms"`
	DurationMs          int64      `json:"duration_ms"`
	StartedAt           time.Time  `json:"started_at"`
	CompletedAt         *time.Time `json:"completed_at,omitempty"`
}

// WorkerResultContract is the versioned structured result produced per completed child attempt.
type WorkerResultContract struct {
	Version                 string                  `json:"version"`
	ParentTaskID            string                  `json:"parent_task_id"`
	ChildTaskID             string                  `json:"child_task_id"`
	PlanTaskID              string                  `json:"plan_task_id"`
	AttemptID               string                  `json:"attempt_id"`
	AttemptNumber           int                     `json:"attempt_number"`
	WorkerID                AgentRole               `json:"worker_id"`
	WorkerRole              WorkerRole              `json:"worker_role"`
	ProviderID              string                  `json:"provider_id"`
	AccountID               string                  `json:"account_id,omitempty"`
	WorkspaceID             string                  `json:"workspace_id"`
	OriginalBaseline        string                  `json:"original_baseline"`
	DependencyCandidateBase string                  `json:"dependency_candidate_base"`
	DependencyLineage       []DependencyArtifactRef `json:"dependency_lineage,omitempty"`
	ApprovedPlanHash        string                  `json:"approved_plan_hash"`
	LeaseToken              int64                   `json:"lease_token"`
	ChangedFiles            []string                `json:"changed_files"`
	DiffHash                string                  `json:"diff_hash"`
	ArtifactPath            string                  `json:"artifact_path"`
	ArtifactHash            string                  `json:"artifact_hash"`
	ArtifactHashes          map[string]string       `json:"artifact_hashes"`
	EvidenceIDs             []string                `json:"evidence_ids,omitempty"`
	ExecutionBackend        string                  `json:"execution_backend"`
	ObservedMemBytes        uint64                  `json:"observed_mem_bytes"`
	QueueWaitMs             int64                   `json:"queue_wait_ms"`
	DurationMs              int64                   `json:"duration_ms"`
	RemainingAssumptions    []string                `json:"remaining_assumptions,omitempty"`
	Limitations             []string                `json:"limitations,omitempty"`
	ClaimedComplete         bool                    `json:"claimed_complete"`
	CompletedAt             time.Time               `json:"completed_at"`
}

// IntegrationState tracks a queued patch within the serialized integration boundary.
type IntegrationState string

const (
	IntegrationQueued             IntegrationState = "QUEUED"
	IntegrationIntegrating        IntegrationState = "INTEGRATING"
	IntegrationVerifying          IntegrationState = "VERIFYING"
	IntegrationAccepted           IntegrationState = "ACCEPTED"
	IntegrationConflict           IntegrationState = "CONFLICT"
	IntegrationFailedVerification IntegrationState = "FAILED_VERIFICATION"
	IntegrationRejectedStale      IntegrationState = "REJECTED_STALE"
	IntegrationCancelled          IntegrationState = "CANCELLED"
)

// ConflictReport captures structured merge/ownership/contract conflicts detected during integration.
type ConflictReport struct {
	ChildTaskID       string    `json:"child_task_id"`
	PlanTaskID        string    `json:"plan_task_id"`
	AttemptNumber     int       `json:"attempt_number"`
	Reason            string    `json:"reason"`
	ConflictingFiles  []string  `json:"conflicting_files,omitempty"`
	CompetingChildIDs []string  `json:"competing_child_ids,omitempty"`
	Details           string    `json:"details"`
	DetectedAt        time.Time `json:"detected_at"`
}

// IntegrationItem represents one child submission in the serialized integration queue.
type IntegrationItem struct {
	ID                  string           `json:"id"`
	ParentTaskID        string           `json:"parent_task_id"`
	ChildTaskID         string           `json:"child_task_id"`
	AttemptID           string           `json:"attempt_id"`
	AttemptNumber       int              `json:"attempt_number"`
	LeaseToken          int64            `json:"lease_token"`
	ApprovedPlanHash    string           `json:"approved_plan_hash"`
	CandidateBaseCommit string           `json:"candidate_base_commit"`
	IntegratedCommit    string           `json:"integrated_commit,omitempty"`
	ArtifactPath        string           `json:"artifact_path"`
	ArtifactHash        string           `json:"artifact_hash"`
	DiffHash            string           `json:"diff_hash"`
	State               IntegrationState `json:"state"`
	ConflictReport      *ConflictReport  `json:"conflict_report,omitempty"`
	VerificationEvID    string           `json:"verification_ev_id,omitempty"`
	CreatedAt           time.Time        `json:"created_at"`
	UpdatedAt           time.Time        `json:"updated_at"`
}

// IntegrationCheckpoint records the durable integrated candidate commit per parent task.
type IntegrationCheckpoint struct {
	ParentTaskID          string    `json:"parent_task_id"`
	ParentAttempt         int       `json:"parent_attempt"`
	BaselineCommit        string    `json:"baseline_commit"`
	CandidateCommit       string    `json:"candidate_commit"`
	CandidateWorkspace    string    `json:"candidate_workspace"`
	IntegratedChildIDs    []string  `json:"integrated_child_ids,omitempty"`
	IntegratedArtifactMap map[string]string `json:"integrated_artifact_map,omitempty"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// CgroupLimits records real cgroup v2 memory, CPU, and PID constraints observed by the control plane.
type CgroupLimits struct {
	Path               string `json:"path"`
	MemoryMaxBytes     uint64 `json:"memory_max_bytes"`
	HasMemoryMax       bool   `json:"has_memory_max"`
	MemoryHighBytes    uint64 `json:"memory_high_bytes"`
	HasMemoryHigh      bool   `json:"has_memory_high"`
	MemoryCurrentBytes uint64 `json:"memory_current_bytes"`
	MemoryPeakBytes    uint64 `json:"memory_peak_bytes"`
	HasMemoryPeak      bool   `json:"has_memory_peak"`
	CPUQuotaUS         int64  `json:"cpu_quota_us"`
	CPUPeriodUS        int64  `json:"cpu_period_us"`
	PIDsMax            int64  `json:"pids_max"`
	HasPIDsMax         bool   `json:"has_pids_max"`
	PIDsCurrent        int64  `json:"pids_current"`
}

// ResourceReservation holds an active atomic budget slice allocated by the ResourceGovernor.
type ResourceReservation struct {
	ID            string    `json:"id"`
	ChildTaskID   string    `json:"child_task_id"`
	ParentTaskID  string    `json:"parent_task_id"`
	ProviderID    string    `json:"provider_id"`
	AccountID     string    `json:"account_id,omitempty"`
	WorkerID      AgentRole `json:"worker_id"`
	WorkloadClass string    `json:"workload_class"`
	MemoryMB      int64     `json:"memory_mb"`
	CPUMilli      int64     `json:"cpu_milli"`
	DiskMB        int64     `json:"disk_mb"`
	ReservedAt    time.Time `json:"reserved_at"`
}

// AdmissionDecision records why the ResourceGovernor admitted or deferred a ready child task.
type AdmissionDecision struct {
	ChildTaskID      string    `json:"child_task_id"`
	ParentTaskID     string    `json:"parent_task_id"`
	Admitted         bool      `json:"admitted"`
	ReasonCode       string    `json:"reason_code"`
	ReasonDetail     string    `json:"reason_detail"`
	EffectiveCap     int       `json:"effective_cap"`
	ActiveWorkers    int       `json:"active_workers"`
	RequestedMemMB   int64     `json:"requested_mem_mb"`
	AvailableMemMB   int64     `json:"available_mem_mb"`
	DecidedAt        time.Time `json:"decided_at"`
}

// WorkerSlotStatus reports live logical slot allocation without permanent role hardcoding.
type WorkerSlotStatus struct {
	WorkerID      AgentRole  `json:"worker_id"`
	Busy          bool       `json:"busy"`
	AssignedRole  WorkerRole `json:"assigned_role,omitempty"`
	ParentTaskID  string     `json:"parent_task_id,omitempty"`
	ChildTaskID   string     `json:"child_task_id,omitempty"`
	ProviderID    string     `json:"provider_id,omitempty"`
	AccountID     string     `json:"account_id,omitempty"`
	AttemptNumber int        `json:"attempt_number,omitempty"`
	WorkspaceID   string     `json:"workspace_id,omitempty"`
	WorkspacePath string     `json:"workspace_path,omitempty"`
	NodeID        string     `json:"node_id,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
}

// PoolSnapshot summarizes live P3 worker pool, resource reservations, and cgroup state for API/UI/CLI.
type PoolSnapshot struct {
	RequestedConcurrency int                   `json:"requested_concurrency"`
	EffectiveMaxAdmitted int                   `json:"effective_max_admitted"`
	ActiveWorkers        int                   `json:"active_workers"`
	ReservedMemoryMB     int64                 `json:"reserved_memory_mb"`
	ReservedCPUMilli     int64                 `json:"reserved_cpu_milli"`
	AvailableHostRAMMB   int64                 `json:"available_host_ram_mb"`
	TotalHostRAMMB       int64                 `json:"total_host_ram_mb"`
	CPUCores             int                   `json:"cpu_cores"`
	SampledTreeRSSBytes  uint64                `json:"sampled_tree_rss_bytes"`
	SampleNote           string                `json:"sample_note"`
	WorkspaceDiskBytes   int64                 `json:"workspace_disk_bytes"`
	Cgroup               *CgroupLimits         `json:"cgroup,omitempty"`
	Slots                []WorkerSlotStatus    `json:"slots"`
	Reservations         []ResourceReservation `json:"reservations"`
	RecentDecisions      []AdmissionDecision   `json:"recent_decisions"`
	CapturedAt           time.Time             `json:"captured_at"`
}

// P3Telemetry captures execution graph, timing, concurrency, and resource observability metrics.
type P3Telemetry struct {
	ParentTaskID          string    `json:"parent_task_id"`
	ParentAttempt         int       `json:"parent_attempt"`
	TotalChildren         int       `json:"total_children"`
	CompletedChildren     int       `json:"completed_children"`
	FailedChildren        int       `json:"failed_children"`
	BlockedChildren       int       `json:"blocked_children"`
	RequestedConcurrency  int       `json:"requested_concurrency"`
	EffectiveConcurrency  int       `json:"effective_concurrency"`
	PeakConcurrentWorkers int       `json:"peak_concurrent_workers"`
	QueueWaitTotalMs      int64     `json:"queue_wait_total_ms"`
	ExecutionTotalMs      int64     `json:"execution_total_ms"`
	IntegrationTotalMs    int64     `json:"integration_total_ms"`
	VerificationTotalMs   int64     `json:"verification_total_ms"`
	ProviderCalls         int       `json:"provider_calls"`
	ObservableTokenUsage  string    `json:"observable_token_usage"` // "UNKNOWN" when unavailable
	PeakControlPlaneRSS   uint64    `json:"peak_control_plane_rss_bytes"`
	SampledPeakTreeRSS    uint64    `json:"sampled_peak_tree_rss_bytes"`
	CgroupPeakMemoryBytes uint64    `json:"cgroup_peak_memory_bytes"`
	WorkspaceDiskBytes    int64     `json:"workspace_disk_bytes"`
	SandboxBackend        string    `json:"sandbox_backend"`
	RecordedAt            time.Time `json:"recorded_at"`
}
