package domain

import (
	"fmt"
	"strings"
	"time"
)

// SecurityPrincipal separates human operator, control plane, registered execution node, provider, and worker identities.
type SecurityPrincipal string

const (
	PrincipalOperator        SecurityPrincipal = "operator"
	PrincipalControlPlane    SecurityPrincipal = "control_plane"
	PrincipalNode            SecurityPrincipal = "node"
	PrincipalProviderProcess SecurityPrincipal = "provider_process"
	PrincipalWorkerTask      SecurityPrincipal = "worker_task"
)

// NodeStatus represents the authoritative lifecycle state of a registered HAISE execution or client node.
type NodeStatus string

const (
	NodeStatusOnline      NodeStatus = "online"
	NodeStatusDegraded    NodeStatus = "degraded"
	NodeStatusDraining    NodeStatus = "draining"
	NodeStatusOffline     NodeStatus = "offline"
	NodeStatusQuarantined NodeStatus = "quarantined"
	NodeStatusRevoked     NodeStatus = "revoked"
)

// ValidateNodeStatus validates a node status string.
func ValidateNodeStatus(status string) error {
	switch NodeStatus(strings.ToLower(strings.TrimSpace(status))) {
	case NodeStatusOnline, NodeStatusDegraded, NodeStatusDraining, NodeStatusOffline, NodeStatusQuarantined, NodeStatusRevoked:
		return nil
	default:
		return fmt.Errorf("invalid node status %q", status)
	}
}

// IsNodeSchedulable reports whether a node in this status can receive new distributed work leases.
func IsNodeSchedulable(status string) bool {
	return NodeStatus(strings.ToLower(strings.TrimSpace(status))) == NodeStatusOnline
}

// NodeCapabilityReport captures node-reported live hardware, cgroup, toolchain, sandbox, and reservation telemetry.
// Self-reported telemetry NEVER overrides operator-configured NodeOperatorPolicy limits.
type NodeCapabilityReport struct {
	OS                      string            `json:"os"`
	Arch                    string            `json:"arch"`
	Hostname                string            `json:"hostname"`
	CPUCores                int               `json:"cpu_cores"`
	EffectiveCPUCap         int               `json:"effective_cpu_cap"`
	EffectiveIOCap          int               `json:"effective_io_cap"`
	TotalRAMMB              int64             `json:"total_ram_mb"`
	AvailRAMMB              int64             `json:"avail_ram_mb"`
	Cgroup                  *CgroupLimits     `json:"cgroup,omitempty"`
	DiskAvailMB             int64             `json:"disk_avail_mb"`
	GPUName                 string            `json:"gpu_name,omitempty"`
	GPUVRAMMB               int64             `json:"gpu_vram_mb,omitempty"`
	Toolchains              map[string]string `json:"toolchains,omitempty"`
	ReadyProviders          []string          `json:"ready_providers,omitempty"`
	SandboxBackends         []string          `json:"sandbox_backends,omitempty"`
	PrimarySandbox          string            `json:"primary_sandbox"`
	AggregateLimitsEnforced bool              `json:"aggregate_limits_enforced"`
	LimitScopeNote          string            `json:"limit_scope_note,omitempty"`
	ActiveReservations      int               `json:"active_reservations"`
	ReservedMemoryMB        int64             `json:"reserved_memory_mb"`
	ActiveAssignments       int               `json:"active_assignments"`
	HealthDetail            string            `json:"health_detail,omitempty"`
	SupportedWorkloads      []string          `json:"supported_workloads,omitempty"`
	RunnerRSSBytes          uint64            `json:"runner_rss_bytes,omitempty"`
	SampledTreeRSSBytes     uint64            `json:"sampled_tree_rss_bytes,omitempty"`
	ReportedAt              time.Time         `json:"reported_at"`
}

// NodeOperatorPolicy holds operator-authorized ceilings that bind placement regardless of node self-reports.
type NodeOperatorPolicy struct {
	Enabled                bool      `json:"enabled"`
	MaxWorkers             int       `json:"max_workers"`               // 0..4 authorized worker ceiling
	MaxMemoryMB            int64     `json:"max_memory_mb,omitempty"` // 0 = bounded by live node avail minus headroom
	ReserveControlPlaneMB  int64     `json:"reserve_control_plane_mb,omitempty"`
	AllowedWorkloadClasses []string  `json:"allowed_workload_classes,omitempty"`
	AllowedProviders       []string  `json:"allowed_providers,omitempty"`
	RequireAggregateLimits bool      `json:"require_aggregate_limits,omitempty"`
	Notes                  string    `json:"notes,omitempty"`
	UpdatedBy              string    `json:"updated_by,omitempty"`
	UpdatedAt              time.Time `json:"updated_at,omitempty"`
}

// Normalize clamps operator policy bounds safely (worker ceiling never exceeds 4).
func (p *NodeOperatorPolicy) Normalize() {
	if p.MaxWorkers < 0 {
		p.MaxWorkers = 0
	}
	if p.MaxWorkers > 4 {
		p.MaxWorkers = 4
	}
	if p.MaxMemoryMB < 0 {
		p.MaxMemoryMB = 0
	}
	if p.ReserveControlPlaneMB < 0 {
		p.ReserveControlPlaneMB = 0
	}
}

// NodeEnrollmentToken represents a single-use, expiring operator-issued credential for enrolling one node.
type NodeEnrollmentToken struct {
	ID               string              `json:"id"`
	NodeName         string              `json:"node_name"`
	AllowedRole      NodeRole            `json:"allowed_role"`
	TokenHash        string              `json:"-"`
	AuthorizedPolicy *NodeOperatorPolicy `json:"authorized_policy,omitempty"`
	CreatedBy        string              `json:"created_by"`
	ExpiresAt        time.Time           `json:"expires_at"`
	UsedAt           *time.Time          `json:"used_at,omitempty"`
	UsedByNodeID     string              `json:"used_by_node_id,omitempty"`
	RevokedAt        *time.Time          `json:"revoked_at,omitempty"`
	CreatedAt        time.Time           `json:"created_at"`
}

// NodeAssignmentState tracks the lifecycle of a distributed child execution lease on a registered runner.
type NodeAssignmentState string

const (
	AssignmentAssigned         NodeAssignmentState = "ASSIGNED"
	AssignmentRunning          NodeAssignmentState = "RUNNING"
	AssignmentCancelling       NodeAssignmentState = "CANCELLING"
	AssignmentArtifactReceived NodeAssignmentState = "ARTIFACT_RECEIVED"
	AssignmentCompleted        NodeAssignmentState = "COMPLETED"
	AssignmentExpired          NodeAssignmentState = "EXPIRED"
	AssignmentCancelled        NodeAssignmentState = "CANCELLED"
	AssignmentFailed           NodeAssignmentState = "FAILED"
	AssignmentRejectedStale    NodeAssignmentState = "REJECTED_STALE"
)

// IsAssignmentActive reports whether a distributed assignment currently holds cluster concurrency budget.
func IsAssignmentActive(s NodeAssignmentState) bool {
	switch s {
	case AssignmentAssigned, AssignmentRunning, AssignmentCancelling, AssignmentArtifactReceived:
		return true
	default:
		return false
	}
}

// NodeAssignment durably binds a remote execution lease in SQLite so stale results cannot bypass fencing.
type NodeAssignment struct {
	ID                      string              `json:"id"`
	ParentTaskID            string              `json:"parent_task_id"`
	ChildTaskID             string              `json:"child_task_id"`
	AttemptNumber           int                 `json:"attempt_number"`
	PlanTaskID              string              `json:"plan_task_id"`
	NodeID                  string              `json:"node_id"`
	WorkspaceID             string              `json:"workspace_id"`
	PlanHash                string              `json:"plan_hash"`
	BaselineCommit          string              `json:"baseline_commit"`
	DependencyCandidateHash string              `json:"dependency_candidate_hash"`
	LeaseToken              int64               `json:"lease_token"`
	LeaseExpiresAt          time.Time           `json:"lease_expires_at"`
	RequestID               string              `json:"request_id,omitempty"`
	State                   NodeAssignmentState `json:"state"`
	CancelRequested         bool                `json:"cancel_requested"`
	SourceBundleHash        string              `json:"source_bundle_hash,omitempty"`
	SourceBundleBytes       int64               `json:"source_bundle_bytes,omitempty"`
	ArtifactPath            string              `json:"artifact_path,omitempty"`
	ArtifactHash            string              `json:"artifact_hash,omitempty"`
	ArtifactBytes           int64               `json:"artifact_bytes,omitempty"`
	ManifestJSON            string              `json:"manifest_json,omitempty"`
	ExecutionBackend        string              `json:"execution_backend,omitempty"`
	ResultJSON              string              `json:"result_json,omitempty"`
	ErrorMessage            string              `json:"error_message,omitempty"`
	AssignedAt              time.Time           `json:"assigned_at"`
	RenewedAt               *time.Time          `json:"renewed_at,omitempty"`
	CompletedAt             *time.Time          `json:"completed_at,omitempty"`
	UpdatedAt               time.Time           `json:"updated_at"`
}

// ArtifactManifest is the authenticated content-addressed envelope accompanying an uploaded worker patch/artifact.
type ArtifactManifest struct {
	Version                 string                  `json:"version"` // haise.p4.artifact.v1
	ProducingNodeID         string                  `json:"producing_node_id"`
	ParentTaskID            string                  `json:"parent_task_id"`
	ChildTaskID             string                  `json:"child_task_id"`
	AssignmentID            string                  `json:"assignment_id"`
	AttemptNumber           int                     `json:"attempt_number"`
	LeaseToken              int64                   `json:"lease_token"`
	PlanHash                string                  `json:"plan_hash"`
	BaselineCommit          string                  `json:"baseline_commit"`
	DependencyCandidateHash string                  `json:"dependency_candidate_hash"`
	DependencyLineage       []DependencyArtifactRef `json:"dependency_lineage,omitempty"`
	ExecutionBackend        string                  `json:"execution_backend"`
	VerificationOp          string                  `json:"verification_op,omitempty"`
	AggregateLimitsEnforced bool                    `json:"aggregate_limits_enforced"`
	ArtifactFormat          string                  `json:"artifact_format"` // patch | tar.gz
	ArtifactHash            string                  `json:"artifact_hash"`
	DiffHash                string                  `json:"diff_hash"`
	ArtifactBytes           int64                   `json:"artifact_bytes"`
	ChangedFiles            []string                `json:"changed_files,omitempty"`
	ExecutionDurationMs     int64                   `json:"execution_duration_ms"`
	ObservedMemBytes        uint64                  `json:"observed_mem_bytes"`
	CreatedAt               time.Time               `json:"created_at"`
}

// P4Metrics records distributed scheduling, transport, heartbeat, and recovery measurements.
type P4Metrics struct {
	HeartbeatRequests        int64   `json:"heartbeat_requests"`
	HeartbeatBytes           int64   `json:"heartbeat_bytes"`
	AssignmentsCreated       int64   `json:"assignments_created"`
	AssignmentsExpired       int64   `json:"assignments_expired"`
	AssignmentsReassigned    int64   `json:"assignments_reassigned"`
	SourceBytesTransferred   int64   `json:"source_bytes_transferred"`
	ArtifactBytesTransferred int64   `json:"artifact_bytes_transferred"`
	SchedulingLatencyMsLast  float64 `json:"scheduling_latency_ms_last"`
	AssignmentLatencyMsLast  float64 `json:"assignment_latency_ms_last"`
	ArtifactTransferMsLast   float64 `json:"artifact_transfer_ms_last"`
	RecoveryDurationMsLast   float64 `json:"recovery_duration_ms_last"`
}

// ClusterSnapshot provides the authoritative Cluster view for HTTP API, CLI, and Dashboard.
type ClusterSnapshot struct {
	ControlPlaneNodeID      string           `json:"control_plane_node_id"`
	GlobalMaxWorkers        int              `json:"global_max_workers"`
	GlobalActiveWorkers     int              `json:"global_active_workers"`
	LocalWorkersCap         int              `json:"local_workers_cap"`
	TotalNodes              int              `json:"total_nodes"`
	OnlineNodes             int              `json:"online_nodes"`
	AggregateLimitsRequired bool             `json:"aggregate_limits_required,omitempty"`
	Nodes                   []NodeInfo       `json:"nodes"`
	ActiveAssignments       []NodeAssignment `json:"active_assignments"`
	RecentAssignments       []NodeAssignment `json:"recent_assignments,omitempty"`
	Metrics                 P4Metrics        `json:"metrics"`
	CapturedAt              time.Time        `json:"captured_at"`
}
