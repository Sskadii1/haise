package nodeproto

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

const (
	ProtocolVersion            = "haise.node.v1"
	ArtifactManifestVersion    = "haise.p4.artifact.v1"
	HeaderNodeID               = "X-HAISE-Node-ID"
	HeaderProtocolVersion      = "X-HAISE-Protocol-Version"
	HeaderArtifactOffset       = "X-HAISE-Artifact-Offset"
	HeaderArtifactFinal        = "X-HAISE-Artifact-Final"
	HeaderArtifactSHA256       = "X-HAISE-Artifact-SHA256"
	HeaderArtifactLeaseToken   = "X-HAISE-Lease-Token"
	HeaderArtifactFormat       = "X-HAISE-Artifact-Format"
	MaxControlBodyBytes        = int64(1 << 20)  // 1 MiB
	DefaultMaxSourceBytes      = int64(32 << 20) // 32 MiB
	DefaultMaxArtifactBytes    = int64(16 << 20) // 16 MiB
	DefaultMaxArchiveBytes     = int64(32 << 20) // 32 MiB
	DefaultMaxArchiveFiles     = 4096
	MaxIdentifierLen           = 128
	MaxShortTextLen            = 512
	MaxErrorMessageLen         = 4096
	MaxResultJSONBytes         = 256 * 1024
	DefaultHeartbeatSec        = 5
	DefaultHeartbeatTimeoutSec = 20
)

var (
	ErrProtocolVersionMismatch = errors.New("PROTOCOL_VERSION_MISMATCH")
	ErrMalformedRequest        = errors.New("MALFORMED_NODE_REQUEST")
	ErrArtifactTooLarge        = errors.New("ARTIFACT_TOO_LARGE")
	ErrUnsafeArchive           = errors.New("UNSAFE_ARCHIVE_ENTRY")
)

var (
	safeIDRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	sha256Re   = regexp.MustCompile(`^[a-f0-9]{64}$`)
	gitHashRe  = regexp.MustCompile(`^[a-f0-9]{7,64}$`)
)

// ValidateProtocolVersion verifies the caller declared exact haise.node.v1 compatibility.
func ValidateProtocolVersion(v string) error {
	if strings.TrimSpace(v) != ProtocolVersion {
		return fmt.Errorf("%w: got %q want %q", ErrProtocolVersionMismatch, v, ProtocolVersion)
	}
	return nil
}

// ValidateSafeID verifies IDs contain only safe filename/header characters within MaxIdentifierLen.
func ValidateSafeID(field, v string) error {
	if !safeIDRe.MatchString(v) {
		return fmt.Errorf("%w: invalid %s %q", ErrMalformedRequest, field, v)
	}
	return nil
}

// ValidateSHA256 verifies a lowercase 64-char hex digest.
func ValidateSHA256(field, v string) error {
	if !sha256Re.MatchString(v) {
		return fmt.Errorf("%w: %s must be 64-char lowercase hex sha256", ErrMalformedRequest, field)
	}
	return nil
}

type RegisterRequest struct {
	ProtocolVersion string                       `json:"protocol_version"`
	EnrollmentToken string                       `json:"enrollment_token"`
	NodeName        string                       `json:"node_name"`
	Role            domain.NodeRole              `json:"role"`
	Capabilities    map[string]string            `json:"capabilities,omitempty"`
	Telemetry       *domain.NodeCapabilityReport `json:"telemetry,omitempty"`
}

func (r *RegisterRequest) Validate() error {
	if err := ValidateProtocolVersion(r.ProtocolVersion); err != nil {
		return err
	}
	if len(strings.TrimSpace(r.EnrollmentToken)) < 8 || len(r.EnrollmentToken) > MaxShortTextLen {
		return fmt.Errorf("%w: invalid enrollment_token length", ErrMalformedRequest)
	}
	if err := ValidateSafeID("node_name", r.NodeName); err != nil {
		return err
	}
	if r.Role == "" {
		r.Role = domain.NodeRoleWorker
	}
	if r.Role != domain.NodeRoleWorker && r.Role != domain.NodeRoleControlPlane {
		return fmt.Errorf("%w: disallowed enrollment role %q", ErrMalformedRequest, r.Role)
	}
	return nil
}

type RegisterResponse struct {
	ProtocolVersion      string                     `json:"protocol_version"`
	NodeID               string                     `json:"node_id"`
	NodeName             string                     `json:"node_name"`
	Role                 domain.NodeRole            `json:"role"`
	NodeToken            string                     `json:"node_token"`
	TokenExpiresAt       time.Time                  `json:"token_expires_at"`
	AuthorizedPolicy     *domain.NodeOperatorPolicy `json:"authorized_policy,omitempty"`
	HeartbeatIntervalSec int                        `json:"heartbeat_interval_sec"`
	ControlPlaneNodeID   string                     `json:"control_plane_node_id"`
}

type HeartbeatRequest struct {
	ProtocolVersion string                       `json:"protocol_version"`
	NodeID          string                       `json:"node_id"`
	Status          string                       `json:"status,omitempty"` // online | degraded | draining
	Capabilities    map[string]string            `json:"capabilities,omitempty"`
	Telemetry       *domain.NodeCapabilityReport `json:"telemetry,omitempty"`
}

func (r *HeartbeatRequest) Validate() error {
	if err := ValidateProtocolVersion(r.ProtocolVersion); err != nil {
		return err
	}
	if err := ValidateSafeID("node_id", r.NodeID); err != nil {
		return err
	}
	if r.Status != "" {
		if err := domain.ValidateNodeStatus(r.Status); err != nil {
			return fmt.Errorf("%w: %v", ErrMalformedRequest, err)
		}
		switch domain.NodeStatus(strings.ToLower(strings.TrimSpace(r.Status))) {
		case domain.NodeStatusOnline, domain.NodeStatusDegraded, domain.NodeStatusDraining:
		default:
			return fmt.Errorf("%w: runner cannot self-declare status %q", ErrMalformedRequest, r.Status)
		}
	}
	if r.Telemetry != nil && (r.Telemetry.CPUCores < 0 || r.Telemetry.TotalRAMMB < 0 || r.Telemetry.AvailRAMMB < 0) {
		return fmt.Errorf("%w: negative telemetry resource values", ErrMalformedRequest)
	}
	return nil
}

type HeartbeatResponse struct {
	ProtocolVersion     string                     `json:"protocol_version"`
	NodeID              string                     `json:"node_id"`
	Status              string                     `json:"status"`
	AuthorizedPolicy    *domain.NodeOperatorPolicy `json:"authorized_policy,omitempty"`
	CancelAssignmentIDs []string                   `json:"cancel_assignment_ids,omitempty"`
	TokenExpiresAt      *time.Time                 `json:"token_expires_at,omitempty"`
	ServerTime          time.Time                  `json:"server_time"`
}

type PollWorkRequest struct {
	ProtocolVersion    string                       `json:"protocol_version"`
	NodeID             string                       `json:"node_id"`
	RequestID          string                       `json:"request_id"`
	FreeSlots          int                          `json:"free_slots"`
	SupportedWorkloads []string                     `json:"supported_workloads,omitempty"`
	Telemetry          *domain.NodeCapabilityReport `json:"telemetry,omitempty"`
}

func (r *PollWorkRequest) Validate() error {
	if err := ValidateProtocolVersion(r.ProtocolVersion); err != nil {
		return err
	}
	if err := ValidateSafeID("node_id", r.NodeID); err != nil {
		return err
	}
	if err := ValidateSafeID("request_id", r.RequestID); err != nil {
		return err
	}
	if r.FreeSlots < 0 || r.FreeSlots > 4 {
		return fmt.Errorf("%w: free_slots %d out of [0..4]", ErrMalformedRequest, r.FreeSlots)
	}
	return nil
}

type WorkAssignment struct {
	AssignmentID            string                         `json:"assignment_id"`
	ParentTaskID            string                         `json:"parent_task_id"`
	ChildTaskID             string                         `json:"child_task_id"`
	PlanTaskID              string                         `json:"plan_task_id"`
	AttemptNumber           int                            `json:"attempt_number"`
	Title                   string                         `json:"title"`
	Description             string                         `json:"description,omitempty"`
	ProviderID              string                         `json:"provider_id"`
	AccountID               string                         `json:"account_id,omitempty"`
	SpecPayload             string                         `json:"spec_payload,omitempty"`
	AuthorizedScope         []string                       `json:"authorized_scope"`
	VerifyCommand           string                         `json:"verify_command,omitempty"`
	ResourceRequest         domain.ResourceRequest         `json:"resource_request"`
	ExecutionPermissions    domain.ExecutionPermissions    `json:"execution_permissions"`
	PlanHash                string                         `json:"plan_hash"`
	BaselineCommit          string                         `json:"baseline_commit"`
	DependencyCandidateHash string                         `json:"dependency_candidate_hash"`
	DependencyLineage       []domain.DependencyArtifactRef `json:"dependency_lineage,omitempty"`
	SourceBundleHash        string                         `json:"source_bundle_hash"`
	SourceBundleBytes       int64                          `json:"source_bundle_bytes"`
	LeaseToken              int64                          `json:"lease_token"`
	LeaseExpiresAt          time.Time                      `json:"lease_expires_at"`
	WorkspaceID             string                         `json:"workspace_id"`
	BudgetSeconds           int                            `json:"budget_seconds"`
	ReworkFeedback          []string                       `json:"rework_feedback,omitempty"`
	MaxArtifactBytes        int64                          `json:"max_artifact_bytes"`
}

type PollWorkResponse struct {
	ProtocolVersion string          `json:"protocol_version"`
	WorkAvailable   bool            `json:"work_available"`
	RetryAfterMs    int             `json:"retry_after_ms"`
	Reason          string          `json:"reason,omitempty"`
	Assignment      *WorkAssignment `json:"assignment,omitempty"`
}

type RenewLeaseRequest struct {
	ProtocolVersion string `json:"protocol_version"`
	NodeID          string `json:"node_id"`
	LeaseToken      int64  `json:"lease_token"`
	ExtendSeconds   int    `json:"extend_seconds,omitempty"`
}

func (r *RenewLeaseRequest) Validate() error {
	if err := ValidateProtocolVersion(r.ProtocolVersion); err != nil {
		return err
	}
	if err := ValidateSafeID("node_id", r.NodeID); err != nil {
		return err
	}
	if r.LeaseToken <= 0 {
		return fmt.Errorf("%w: positive lease_token required", ErrMalformedRequest)
	}
	if r.ExtendSeconds < 0 || r.ExtendSeconds > 300 {
		return fmt.Errorf("%w: extend_seconds out of bounds [0..300]", ErrMalformedRequest)
	}
	return nil
}

type RenewLeaseResponse struct {
	ProtocolVersion string    `json:"protocol_version"`
	LeaseToken      int64     `json:"lease_token"`
	LeaseExpiresAt  time.Time `json:"lease_expires_at"`
	CancelRequested bool      `json:"cancel_requested"`
	ServerTime      time.Time `json:"server_time"`
}

type ProgressEventRequest struct {
	ProtocolVersion  string `json:"protocol_version"`
	NodeID           string `json:"node_id"`
	LeaseToken       int64  `json:"lease_token"`
	Step             string `json:"step"`
	Message          string `json:"message,omitempty"`
	ObservedMemBytes uint64 `json:"observed_mem_bytes,omitempty"`
}

func (r *ProgressEventRequest) Validate() error {
	if err := ValidateProtocolVersion(r.ProtocolVersion); err != nil {
		return err
	}
	if err := ValidateSafeID("node_id", r.NodeID); err != nil {
		return err
	}
	if r.LeaseToken <= 0 || strings.TrimSpace(r.Step) == "" || len(r.Step) > 64 || len(r.Message) > MaxErrorMessageLen {
		return fmt.Errorf("%w: invalid progress payload", ErrMalformedRequest)
	}
	return nil
}

type ArtifactUploadResponse struct {
	ProtocolVersion string `json:"protocol_version"`
	AssignmentID    string `json:"assignment_id"`
	ReceivedBytes   int64  `json:"received_bytes"`
	Finalized       bool   `json:"finalized"`
	ArtifactHash    string `json:"artifact_hash,omitempty"`
}

type AssignmentResultRequest struct {
	ProtocolVersion         string                   `json:"protocol_version"`
	NodeID                  string                   `json:"node_id"`
	LeaseToken              int64                    `json:"lease_token"`
	AttemptNumber           int                      `json:"attempt_number"`
	PlanHash                string                   `json:"plan_hash"`
	BaselineCommit          string                   `json:"baseline_commit"`
	DependencyCandidateHash string                   `json:"dependency_candidate_hash"`
	Status                  string                   `json:"status"` // SUCCEEDED | FAILED
	ExecutionBackend        string                   `json:"execution_backend"`
	AggregateLimitsEnforced bool                     `json:"aggregate_limits_enforced"`
	Manifest                *domain.ArtifactManifest `json:"manifest,omitempty"`
	ResultJSON              string                   `json:"result_json,omitempty"`
	ErrorMessage            string                   `json:"error_message,omitempty"`
	ChangedFiles            []string                 `json:"changed_files,omitempty"`
	ArtifactHash            string                   `json:"artifact_hash,omitempty"`
	DiffHash                string                   `json:"diff_hash,omitempty"`
	ArtifactBytes           int64                    `json:"artifact_bytes,omitempty"`
	ObservedMemBytes        uint64                   `json:"observed_mem_bytes,omitempty"`
	DurationMs              int64                    `json:"duration_ms,omitempty"`
}

func (r *AssignmentResultRequest) Validate() error {
	if err := ValidateProtocolVersion(r.ProtocolVersion); err != nil {
		return err
	}
	if err := ValidateSafeID("node_id", r.NodeID); err != nil {
		return err
	}
	if r.LeaseToken <= 0 || r.AttemptNumber <= 0 {
		return fmt.Errorf("%w: positive lease_token and attempt_number required", ErrMalformedRequest)
	}
	if !gitHashRe.MatchString(r.BaselineCommit) {
		return fmt.Errorf("%w: invalid baseline_commit", ErrMalformedRequest)
	}
	if r.DependencyCandidateHash != "" && !gitHashRe.MatchString(r.DependencyCandidateHash) {
		return fmt.Errorf("%w: invalid dependency_candidate_hash", ErrMalformedRequest)
	}
	if len(r.ResultJSON) > MaxResultJSONBytes || len(r.ErrorMessage) > MaxErrorMessageLen {
		return fmt.Errorf("%w: result or error payload exceeds size limit", ErrMalformedRequest)
	}
	switch strings.ToUpper(strings.TrimSpace(r.Status)) {
	case "SUCCEEDED":
		if err := ValidateSHA256("artifact_hash", r.ArtifactHash); err != nil {
			return err
		}
		if err := ValidateSHA256("diff_hash", r.DiffHash); err != nil {
			return err
		}
		if r.ArtifactBytes < 0 || r.ArtifactBytes > DefaultMaxArtifactBytes {
			return fmt.Errorf("%w: artifact_bytes %d exceeds %d", ErrArtifactTooLarge, r.ArtifactBytes, DefaultMaxArtifactBytes)
		}
		if r.Manifest == nil || r.Manifest.Version != ArtifactManifestVersion {
			return fmt.Errorf("%w: valid haise.p4.artifact.v1 manifest required", ErrMalformedRequest)
		}
	case "FAILED":
	default:
		return fmt.Errorf("%w: invalid result status %q", ErrMalformedRequest, r.Status)
	}
	return nil
}

type AssignmentResultResponse struct {
	ProtocolVersion  string    `json:"protocol_version"`
	Accepted         bool      `json:"accepted"`
	IntegrationState string    `json:"integration_state,omitempty"`
	Reason           string    `json:"reason,omitempty"`
	ServerTime       time.Time `json:"server_time"`
}
