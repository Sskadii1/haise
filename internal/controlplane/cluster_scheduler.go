package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/store"
)

// ClusterScheduler coordinates pull-based distributed child placement, operator-policy enforcement,
// source bundle distribution, resumable artifact ingestion, lease sweeping, and result validation.
type ClusterScheduler struct {
	store                  *store.SQLiteStore
	candMgr                *CandidateManager
	dataDir                string
	controlPlaneNodeID     string
	globalMaxWorkers       int
	localWorkersCap        int
	heartbeatTimeout       time.Duration
	leaseTTL               time.Duration
	requireAggregateLimits bool
	maxSourceBytes         int64
	maxArtifactBytes       int64
	wakeEngine             func()
	wakeParent             func(parentTaskID string)
	uploadMu               sync.Mutex
}

// NewClusterScheduler initializes distributed placement and artifact handling for an Engine.
func NewClusterScheduler(
	st *store.SQLiteStore,
	candMgr *CandidateManager,
	cfg Config,
	localCap int,
	wakeEngine func(),
	wakeParent func(string),
) *ClusterScheduler {
	globalCap := cfg.MaxWorkers
	if globalCap <= 0 {
		globalCap = 4
	}
	if globalCap > 4 {
		globalCap = 4
	}
	hbTimeout := cfg.HeartbeatTimeout
	if hbTimeout <= 0 {
		hbTimeout = time.Duration(nodeproto.DefaultHeartbeatTimeoutSec) * time.Second
	}
	leaseTTL := cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}
	maxSrc := cfg.MaxSourceBytes
	if maxSrc <= 0 {
		maxSrc = nodeproto.DefaultMaxSourceBytes
	}
	maxArt := cfg.MaxArtifactBytes
	if maxArt <= 0 {
		maxArt = nodeproto.DefaultMaxArtifactBytes
	}
	return &ClusterScheduler{
		store:                  st,
		candMgr:                candMgr,
		dataDir:                cfg.DataDir,
		controlPlaneNodeID:     cfg.NodeID,
		globalMaxWorkers:       globalCap,
		localWorkersCap:        localCap,
		heartbeatTimeout:       hbTimeout,
		leaseTTL:               leaseTTL,
		requireAggregateLimits: cfg.RequireAggregateLimits,
		maxSourceBytes:         maxSrc,
		maxArtifactBytes:       maxArt,
		wakeEngine:             wakeEngine,
		wakeParent:             wakeParent,
	}
}

// ValidateNodeCompatibility strictly enforces operator policy ceilings over self-reported node telemetry.
func (s *ClusterScheduler) ValidateNodeCompatibility(
	node domain.NodeInfo,
	child domain.ChildTask,
	globalActive int,
	nodeActive int,
	freeSlots int,
) (bool, string) {
	if node.Role == domain.NodeRoleClientOnly || node.Role == domain.NodeRoleEphemeralColab {
		return false, fmt.Sprintf("node role %s cannot run worker tasks", node.Role)
	}
	if !domain.IsNodeSchedulable(node.Status) {
		return false, fmt.Sprintf("node status is %s", node.Status)
	}
	if err := nodeproto.ValidateProtocolVersion(node.ProtocolVersion); err != nil {
		return false, err.Error()
	}
	if node.AuthorizedPolicy == nil || !node.AuthorizedPolicy.Enabled {
		return false, "operator policy disables scheduling for node"
	}
	if s.store != nil && node.TokenExpiresAt != nil && !node.TokenExpiresAt.After(s.store.Now()) {
		return false, "node token expired"
	}
	if child.ExecutionPermissions.AllowNetwork {
		return false, "network-enabled worker tasks forbidden by execution policy"
	}
	if child.TargetNodeID != "" && child.TargetNodeID != node.ID && child.TargetNodeID != node.Name {
		return false, fmt.Sprintf("child pinned to target node %s", child.TargetNodeID)
	}
	if globalActive >= s.globalMaxWorkers {
		return false, fmt.Sprintf("GLOBAL_WORKER_CAP_REACHED (%d/%d)", globalActive, s.globalMaxWorkers)
	}
	pol := *node.AuthorizedPolicy
	pol.Normalize()
	if pol.MaxWorkers <= 0 || freeSlots <= 0 || nodeActive >= pol.MaxWorkers {
		return false, fmt.Sprintf("node policy/slot capacity saturated (active=%d policy_max=%d free_slots=%d)", nodeActive, pol.MaxWorkers, freeSlots)
	}

	if node.Telemetry == nil || node.Telemetry.TotalRAMMB <= 0 || node.Telemetry.CPUCores <= 0 {
		return false, "unknown node hardware telemetry; failing closed"
	}

	needAgg := s.requireAggregateLimits || pol.RequireAggregateLimits || child.ExecutionPermissions.RequireAggregateLimits
	if needAgg && !node.Telemetry.AggregateLimitsEnforced {
		return false, execsecAggregateDeniedReason(node.Telemetry.LimitScopeNote)
	}

	if len(pol.AllowedProviders) > 0 && !containsCI(pol.AllowedProviders, child.ProviderID) {
		return false, fmt.Sprintf("provider %q denied by operator policy", child.ProviderID)
	}
	if len(node.Telemetry.ReadyProviders) > 0 && !containsCI(node.Telemetry.ReadyProviders, child.ProviderID) {
		return false, fmt.Sprintf("provider %q not ready on node", child.ProviderID)
	}

	wl := strings.TrimSpace(child.ResourceRequest.WorkloadClass)
	if wl == "" {
		wl = "cpu"
	}
	if len(pol.AllowedWorkloadClasses) > 0 && !containsCI(pol.AllowedWorkloadClasses, wl) {
		return false, fmt.Sprintf("workload class %q denied by operator policy", wl)
	}
	if len(node.Telemetry.SupportedWorkloads) > 0 && !containsCI(node.Telemetry.SupportedWorkloads, wl) {
		return false, fmt.Sprintf("workload class %q unsupported by node", wl)
	}

	reqMB := child.ResourceRequest.MemoryMB
	if reqMB <= 0 {
		if strings.EqualFold(wl, "io") {
			reqMB = 512
		} else {
			reqMB = 1024
		}
	}
	if pol.MaxMemoryMB > 0 && node.Telemetry.ReservedMemoryMB+reqMB > pol.MaxMemoryMB {
		return false, fmt.Sprintf("node operator memory cap exceeded (%d+%d > %d MB)", node.Telemetry.ReservedMemoryMB, reqMB, pol.MaxMemoryMB)
	}
	headroom := reservedSystemHeadroomMB(node.Telemetry.TotalRAMMB) + pol.ReserveControlPlaneMB
	if node.Telemetry.AvailRAMMB-headroom < reqMB {
		return false, fmt.Sprintf("insufficient node RAM headroom (%d-%d < %d MB)", node.Telemetry.AvailRAMMB, headroom, reqMB)
	}
	return true, ""
}

func execsecAggregateDeniedReason(note string) string {
	if note == "" {
		return "AGGREGATE_LIMITS_REQUIRED: node lacks delegated cgroup v2 or container aggregate limits"
	}
	return "AGGREGATE_LIMITS_REQUIRED: " + note
}

func containsCI(items []string, target string) bool {
	for _, it := range items {
		if strings.EqualFold(strings.TrimSpace(it), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

// SweepLiveness marks timed-out workers offline and expires/requeues stale remote leases cleanly.
func (s *ClusterScheduler) SweepLiveness(ctx context.Context) error {
	expired, _, err := s.store.ExpireStaleNodeAssignments(ctx, s.heartbeatTimeout)
	if err != nil {
		return err
	}
	for _, a := range expired {
		s.notifyParent(a.ParentTaskID)
	}
	return nil
}

func (s *ClusterScheduler) notifyParent(parentTaskID string) {
	if s.wakeParent != nil && parentTaskID != "" {
		s.wakeParent(parentTaskID)
	}
	if s.wakeEngine != nil {
		s.wakeEngine()
	}
}

// PollWorkForNode idempotently assigns the highest-priority compatible ready child task to an authenticated runner.
func (s *ClusterScheduler) PollWorkForNode(ctx context.Context, nodeID string, req nodeproto.PollWorkRequest) (nodeproto.PollWorkResponse, error) {
	schedStart := time.Now()
	if err := req.Validate(); err != nil {
		return nodeproto.PollWorkResponse{}, err
	}
	if req.NodeID != nodeID {
		return nodeproto.PollWorkResponse{}, store.ErrInvalidAuth
	}

	_ = s.SweepLiveness(ctx)

	// Idempotent poll check first.
	if existing, err := s.store.GetNodeAssignmentByRequestID(ctx, nodeID, req.RequestID); err == nil {
		if domain.IsAssignmentActive(existing.State) {
			work, bErr := s.buildWorkAssignmentPayload(ctx, existing)
			if bErr == nil {
				return nodeproto.PollWorkResponse{
					ProtocolVersion: nodeproto.ProtocolVersion,
					WorkAvailable:   true,
					Assignment:      work,
				}, nil
			}
		}
		return nodeproto.PollWorkResponse{
			ProtocolVersion: nodeproto.ProtocolVersion,
			WorkAvailable:   false,
			RetryAfterMs:    500,
			Reason:          "idempotent poll already completed/expired (" + string(existing.State) + ")",
		}, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nodeproto.PollWorkResponse{}, err
	}

	node, err := s.store.GetNode(ctx, nodeID)
	if err != nil {
		return nodeproto.PollWorkResponse{}, err
	}
	if req.Telemetry != nil {
		// Record refreshed telemetry safely without letting node self-promote status or override policy ceilings.
		updatedNode, _, hbErr := s.store.UpdateNodeHeartbeat(ctx, nodeID, "", nil, req.Telemetry, 0)
		if hbErr == nil {
			node = updatedNode
		}
	}
	if !domain.IsNodeSchedulable(node.Status) {
		return nodeproto.PollWorkResponse{
			ProtocolVersion: nodeproto.ProtocolVersion,
			WorkAvailable:   false,
			RetryAfterMs:    1500,
			Reason:          "node status is " + node.Status,
		}, nil
	}
	if req.FreeSlots <= 0 {
		return nodeproto.PollWorkResponse{
			ProtocolVersion: nodeproto.ProtocolVersion,
			WorkAvailable:   false,
			RetryAfterMs:    500,
			Reason:          "runner has zero free slots",
		}, nil
	}

	localActive, remoteActive, err := s.store.CountGlobalActiveWorkers(ctx)
	if err != nil {
		return nodeproto.PollWorkResponse{}, err
	}
	globalActive := localActive + remoteActive
	nodeActive, err := s.store.CountActiveNodeAssignments(ctx, nodeID)
	if err != nil {
		return nodeproto.PollWorkResponse{}, err
	}
	if globalActive >= s.globalMaxWorkers {
		return nodeproto.PollWorkResponse{
			ProtocolVersion: nodeproto.ProtocolVersion,
			WorkAvailable:   false,
			RetryAfterMs:    250,
			Reason:          "GLOBAL_WORKER_CAP_REACHED",
		}, nil
	}

	execTasks, err := s.store.ListTasks(ctx, string(domain.StateExecuting), "", 50)
	if err != nil {
		return nodeproto.PollWorkResponse{}, err
	}
	sort.SliceStable(execTasks, func(i, j int) bool {
		if execTasks[i].Priority != execTasks[j].Priority {
			return execTasks[i].Priority > execTasks[j].Priority
		}
		return execTasks[i].CreatedAt.Before(execTasks[j].CreatedAt)
	})

	lastReason := "no ready child tasks"
	for _, parent := range execTasks {
		allChildren, _ := s.store.ListChildTasks(ctx, parent.ID, 0)
		activeAttempt := 0
		for _, ch := range allChildren {
			if ch.ParentAttempt > activeAttempt {
				activeAttempt = ch.ParentAttempt
			}
		}
		ready, rErr := s.store.ListReadyChildTasks(ctx, parent.ID, activeAttempt)
		if rErr != nil || len(ready) == 0 {
			continue
		}
		sort.SliceStable(ready, func(i, j int) bool {
			if ready[i].Priority != ready[j].Priority {
				return ready[i].Priority > ready[j].Priority
			}
			ti := ready[i].CreatedAt
			if ready[i].QueuedAt != nil {
				ti = *ready[i].QueuedAt
			}
			tj := ready[j].CreatedAt
			if ready[j].QueuedAt != nil {
				tj = *ready[j].QueuedAt
			}
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return ready[i].ID < ready[j].ID
		})

		proj, pErr := s.store.GetProject(ctx, parent.ProjectID)
		if pErr != nil {
			continue
		}
		byChildID := make(map[string]domain.ChildTask, len(allChildren))
		artPaths := make(map[string]string, len(allChildren))
		for _, ch := range allChildren {
			if activeAttempt > 0 && ch.ParentAttempt != activeAttempt {
				continue
			}
			byChildID[ch.ID] = ch
			if ch.ArtifactID != "" {
				artPaths[ch.ID] = ch.ArtifactID
			}
		}
		if iq, qErr := s.store.ListIntegrationQueue(ctx, parent.ID); qErr == nil {
			for _, it := range iq {
				if it.State == domain.IntegrationAccepted && it.ArtifactPath != "" {
					artPaths[it.ChildTaskID] = it.ArtifactPath
				}
			}
		}

		for _, child := range ready {
			ok, why := s.ValidateNodeCompatibility(node, child, globalActive, nodeActive, req.FreeSlots)
			if !ok {
				lastReason = why
				continue
			}

			candRepo, candBaseSHA, _, cr, depErr := s.candMgr.EnsureDependencyBaseCommit(
				ctx, proj.RepoPath, parent.ID, child, child.CurrentAttempt+1, byChildID, artPaths,
			)
			if depErr != nil {
				lastReason = redact.String(depErr.Error())
				if cr != nil {
					crBytes, _ := json.Marshal(cr)
					_, _ = s.store.TransitionChildUnfenced(ctx, child.ID, domain.ChildEscalated, "workspace_lineage", "dependency base conflict", func(c *domain.ChildTask) {
						c.ConflictReportJSON = string(crBytes)
						c.MASTFailureCode = string(mast.CodeMissingOrStaleArtifact)
						c.ErrorMessage = lastReason
					})
				}
				continue
			}

			tmpBundle := filepath.Join(s.dataDir, "bundles", fmt.Sprintf("tmp-%s-%s.bundle", child.ID, req.RequestID))
			bundleHash, bundleBytes, bErr := s.candMgr.CreateSourceBundle(ctx, candRepo, parent.ID, candBaseSHA, tmpBundle, s.maxSourceBytes)
			if bErr != nil {
				_ = os.Remove(tmpBundle)
				lastReason = redact.String(bErr.Error())
				continue
			}

			assignStart := time.Now()
			asg, _, aErr := s.store.CreateNodeAssignmentFenced(
				ctx, child.ID, nodeID, req.RequestID, s.leaseTTL, candBaseSHA, "", bundleHash, bundleBytes,
			)
			if aErr != nil {
				_ = os.Remove(tmpBundle)
				lastReason = redact.String(aErr.Error())
				continue
			}
			assignMs := float64(time.Since(assignStart).Microseconds()) / 1000.0
			schedMs := float64(time.Since(schedStart).Microseconds()) / 1000.0

			finalBundle := s.bundlePathForAssignment(asg.ID)
			if err := os.MkdirAll(filepath.Dir(finalBundle), 0o700); err == nil {
				_ = os.Rename(tmpBundle, finalBundle)
			}

			_ = s.store.RecordP4Latencies(ctx, schedMs, assignMs, 0, 0)
			work, wErr := s.buildWorkAssignmentPayload(ctx, asg)
			if wErr != nil {
				return nodeproto.PollWorkResponse{}, wErr
			}
			return nodeproto.PollWorkResponse{
				ProtocolVersion: nodeproto.ProtocolVersion,
				WorkAvailable:   true,
				Assignment:      work,
			}, nil
		}
	}

	return nodeproto.PollWorkResponse{
		ProtocolVersion: nodeproto.ProtocolVersion,
		WorkAvailable:   false,
		RetryAfterMs:    250,
		Reason:          lastReason,
	}, nil
}

func (s *ClusterScheduler) bundlePathForAssignment(assignmentID string) string {
	return filepath.Join(s.dataDir, "bundles", assignmentID+".bundle")
}

func (s *ClusterScheduler) artifactFinalPath(assignmentID, format string) string {
	ext := ".patch"
	if format == "tar.gz" {
		ext = ".tar.gz"
	}
	return filepath.Join(s.dataDir, "artifacts", "remote", assignmentID+ext)
}

func (s *ClusterScheduler) artifactPartPath(assignmentID string) string {
	return filepath.Join(s.dataDir, "artifacts", "remote", assignmentID+".part")
}

func (s *ClusterScheduler) buildWorkAssignmentPayload(ctx context.Context, asg domain.NodeAssignment) (*nodeproto.WorkAssignment, error) {
	child, err := s.store.GetChildTask(ctx, asg.ChildTaskID)
	if err != nil {
		return nil, err
	}
	parent, err := s.store.GetTask(ctx, asg.ParentTaskID)
	if err != nil {
		return nil, err
	}
	var lineage []domain.DependencyArtifactRef
	allChildren, _ := s.store.ListChildTasks(ctx, asg.ParentTaskID, 0)
	byID := make(map[string]domain.ChildTask, len(allChildren))
	for _, c := range allChildren {
		byID[c.ID] = c
	}
	if chain, cErr := topoDependencyChain(child.ID, byID); cErr == nil {
		for _, depID := range chain {
			d := byID[depID]
			lineage = append(lineage, domain.DependencyArtifactRef{
				ChildTaskID:      d.ID,
				PlanTaskID:       d.PlanTaskID,
				ArtifactHash:     d.ArtifactHash,
				DiffHash:         d.DiffHash,
				IntegratedCommit: d.IntegratedCommit,
			})
		}
	}

	return &nodeproto.WorkAssignment{
		AssignmentID:            asg.ID,
		ParentTaskID:            asg.ParentTaskID,
		ChildTaskID:             asg.ChildTaskID,
		PlanTaskID:              asg.PlanTaskID,
		AttemptNumber:           asg.AttemptNumber,
		Title:                   child.Title,
		Description:             parent.Description,
		ProviderID:              child.ProviderID,
		AccountID:               child.AccountID,
		SpecPayload:             parent.SpecPayload,
		AuthorizedScope:         child.AuthorizedScope,
		VerifyCommand:           child.VerifyCommand,
		ResourceRequest:         child.ResourceRequest,
		ExecutionPermissions:    child.ExecutionPermissions,
		PlanHash:                asg.PlanHash,
		BaselineCommit:          asg.BaselineCommit,
		DependencyCandidateHash: asg.DependencyCandidateHash,
		DependencyLineage:       lineage,
		SourceBundleHash:        asg.SourceBundleHash,
		SourceBundleBytes:       asg.SourceBundleBytes,
		LeaseToken:              asg.LeaseToken,
		LeaseExpiresAt:          asg.LeaseExpiresAt,
		WorkspaceID:             asg.WorkspaceID,
		BudgetSeconds:           child.BudgetSeconds,
		ReworkFeedback:          child.ReworkFeedback,
		MaxArtifactBytes:        s.maxArtifactBytes,
	}, nil
}

// OpenSourceBundleForNode validates assignment ownership and active lease before streaming the private git bundle.
func (s *ClusterScheduler) OpenSourceBundleForNode(ctx context.Context, assignmentID, nodeID string, leaseToken int64) (string, domain.NodeAssignment, error) {
	asg, err := s.store.GetNodeAssignment(ctx, assignmentID)
	if err != nil {
		return "", domain.NodeAssignment{}, err
	}
	if asg.NodeID != nodeID {
		return "", domain.NodeAssignment{}, store.ErrInvalidAuth
	}
	if (leaseToken > 0 && asg.LeaseToken != leaseToken) || !domain.IsAssignmentActive(asg.State) {
		return "", domain.NodeAssignment{}, store.ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(s.store.Now()) {
		return "", domain.NodeAssignment{}, store.ErrLeaseExpired
	}
	bundlePath := s.bundlePathForAssignment(assignmentID)
	if _, err := os.Stat(bundlePath); err != nil {
		// Rebuild deterministically if CP restarted between assignment and bundle download.
		parent, pErr := s.store.GetTask(ctx, asg.ParentTaskID)
		if pErr != nil {
			return "", domain.NodeAssignment{}, err
		}
		proj, prErr := s.store.GetProject(ctx, parent.ProjectID)
		if prErr != nil {
			return "", domain.NodeAssignment{}, err
		}
		candRepo, repoErr := s.candMgr.EnsureCandidateRepo(ctx, proj.RepoPath, parent.ID, asg.BaselineCommit)
		if repoErr != nil {
			return "", domain.NodeAssignment{}, repoErr
		}
		if _, _, bErr := s.candMgr.CreateSourceBundle(ctx, candRepo, parent.ID, asg.DependencyCandidateHash, bundlePath, s.maxSourceBytes); bErr != nil {
			return "", domain.NodeAssignment{}, bErr
		}
	}
	return bundlePath, asg, nil
}

// ReceiveArtifactChunk handles resumable chunked artifact upload with strict offset checking, size ceilings, and SHA-256 verification.
func (s *ClusterScheduler) ReceiveArtifactChunk(
	ctx context.Context,
	assignmentID, nodeID string,
	leaseToken, offset int64,
	final bool,
	expectedSHA256, format string,
	body io.Reader,
) (nodeproto.ArtifactUploadResponse, error) {
	tStart := time.Now()
	if offset < 0 {
		return nodeproto.ArtifactUploadResponse{}, fmt.Errorf("%w: negative upload offset %d", nodeproto.ErrMalformedRequest, offset)
	}
	if format == "" {
		format = "patch"
	}
	if format != "patch" && format != "tar.gz" {
		return nodeproto.ArtifactUploadResponse{}, fmt.Errorf("%w: unsupported artifact format %q", nodeproto.ErrMalformedRequest, format)
	}
	if final {
		if err := nodeproto.ValidateSHA256("artifact_sha256", expectedSHA256); err != nil {
			return nodeproto.ArtifactUploadResponse{}, err
		}
	}

	asg, err := s.store.GetNodeAssignment(ctx, assignmentID)
	if err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	if asg.NodeID != nodeID {
		return nodeproto.ArtifactUploadResponse{}, store.ErrInvalidAuth
	}
	if asg.LeaseToken != leaseToken || !domain.IsAssignmentActive(asg.State) {
		return nodeproto.ArtifactUploadResponse{}, store.ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(s.store.Now()) {
		return nodeproto.ArtifactUploadResponse{}, store.ErrLeaseExpired
	}

	data, err := io.ReadAll(io.LimitReader(body, s.maxArtifactBytes+1))
	if err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	if int64(len(data)) > s.maxArtifactBytes {
		return nodeproto.ArtifactUploadResponse{}, fmt.Errorf("%w: upload chunk exceeds %d bytes", nodeproto.ErrArtifactTooLarge, s.maxArtifactBytes)
	}

	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()

	partPath := s.artifactPartPath(assignmentID)
	if err := os.MkdirAll(filepath.Dir(partPath), 0o700); err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}

	var curSize int64
	if info, statErr := os.Stat(partPath); statErr == nil {
		curSize = info.Size()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nodeproto.ArtifactUploadResponse{}, statErr
	}

	if offset == 0 && curSize > 0 {
		_ = os.Remove(partPath)
		curSize = 0
	}
	if offset != curSize {
		return nodeproto.ArtifactUploadResponse{}, fmt.Errorf("%w: upload offset mismatch got=%d expected=%d", nodeproto.ErrMalformedRequest, offset, curSize)
	}
	if curSize+int64(len(data)) > s.maxArtifactBytes {
		return nodeproto.ArtifactUploadResponse{}, fmt.Errorf("%w: total artifact exceeds %d bytes", nodeproto.ErrArtifactTooLarge, s.maxArtifactBytes)
	}

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	if len(data) > 0 {
		if _, wErr := f.Write(data); wErr != nil {
			_ = f.Close()
			return nodeproto.ArtifactUploadResponse{}, wErr
		}
	}
	if err := f.Close(); err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	newSize := curSize + int64(len(data))

	if !final {
		_, _ = s.store.UpdateNodeAssignmentTransferFenced(ctx, assignmentID, nodeID, leaseToken, "", "", newSize, false)
		return nodeproto.ArtifactUploadResponse{
			ProtocolVersion: nodeproto.ProtocolVersion,
			AssignmentID:    assignmentID,
			ReceivedBytes:   newSize,
			Finalized:       false,
		}, nil
	}

	fullBytes, err := os.ReadFile(partPath)
	if err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	sum := sha256.Sum256(fullBytes)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != expectedSHA256 {
		_ = os.Remove(partPath)
		return nodeproto.ArtifactUploadResponse{}, fmt.Errorf("%w: uploaded artifact SHA-256 mismatch (got=%s want=%s)", store.ErrInvalidArtifact, actualSHA, expectedSHA256)
	}

	finalPath := s.artifactFinalPath(assignmentID, format)
	if _, err := os.Lstat(finalPath); err == nil {
		_ = os.Chmod(finalPath, 0o600)
		_ = os.Remove(finalPath)
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	_ = os.Chmod(finalPath, 0o444)

	if _, err := s.store.UpdateNodeAssignmentTransferFenced(ctx, assignmentID, nodeID, leaseToken, finalPath, actualSHA, int64(len(fullBytes)), true); err != nil {
		return nodeproto.ArtifactUploadResponse{}, err
	}
	artMs := float64(time.Since(tStart).Microseconds()) / 1000.0
	_ = s.store.RecordP4Latencies(ctx, 0, 0, artMs, 0)

	return nodeproto.ArtifactUploadResponse{
		ProtocolVersion: nodeproto.ProtocolVersion,
		AssignmentID:    assignmentID,
		ReceivedBytes:   int64(len(fullBytes)),
		Finalized:       true,
		ArtifactHash:    actualSHA,
	}, nil
}

// AcceptRemoteResult validates lease fencing, manifest integrity, artifact hash, patch safety/scope/tampering,
// and commits successful worker results into the serialized integration queue.
func (s *ClusterScheduler) AcceptRemoteResult(ctx context.Context, assignmentID, nodeID string, req nodeproto.AssignmentResultRequest) (nodeproto.AssignmentResultResponse, error) {
	if err := req.Validate(); err != nil {
		return nodeproto.AssignmentResultResponse{}, err
	}
	if req.NodeID != nodeID {
		return nodeproto.AssignmentResultResponse{}, store.ErrInvalidAuth
	}

	asg, err := s.store.GetNodeAssignment(ctx, assignmentID)
	if err != nil {
		return nodeproto.AssignmentResultResponse{}, err
	}
	if asg.NodeID != nodeID {
		return nodeproto.AssignmentResultResponse{}, store.ErrInvalidAuth
	}
	if asg.LeaseToken != req.LeaseToken || asg.AttemptNumber != req.AttemptNumber || !domain.IsAssignmentActive(asg.State) {
		return nodeproto.AssignmentResultResponse{}, store.ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(s.store.Now()) {
		return nodeproto.AssignmentResultResponse{}, store.ErrLeaseExpired
	}

	statusUpper := strings.ToUpper(strings.TrimSpace(req.Status))
	if statusUpper == "FAILED" {
		_, _, fErr := s.store.AcceptRemoteAssignmentResultFenced(ctx, req, assignmentID, "", "", req.ChangedFiles)
		if fErr != nil {
			return nodeproto.AssignmentResultResponse{}, fErr
		}
		s.notifyParent(asg.ParentTaskID)
		return nodeproto.AssignmentResultResponse{
			ProtocolVersion: nodeproto.ProtocolVersion,
			Accepted:        true,
			ServerTime:      s.store.Now(),
		}, nil
	}

	// SUCCEEDED path: enforce complete manifest binding + artifact SHA-256 + patch/archive security validation.
	m := req.Manifest
	if m.ProducingNodeID != nodeID ||
		m.AssignmentID != assignmentID ||
		m.ChildTaskID != asg.ChildTaskID ||
		m.ParentTaskID != asg.ParentTaskID ||
		m.AttemptNumber != asg.AttemptNumber ||
		m.LeaseToken != req.LeaseToken ||
		m.PlanHash != asg.PlanHash ||
		m.BaselineCommit != asg.BaselineCommit ||
		m.DependencyCandidateHash != asg.DependencyCandidateHash ||
		m.ArtifactHash != req.ArtifactHash ||
		m.DiffHash != req.DiffHash {
		return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: artifact manifest binding mismatch", store.ErrInvalidArtifact)
	}

	if asg.ArtifactPath == "" {
		return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: artifact must be uploaded and finalized before submitting result", store.ErrInvalidArtifact)
	}
	data, err := readAndVerifyRegularFile(asg.ArtifactPath, req.ArtifactHash)
	if err != nil {
		return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArtifact, err)
	}

	child, err := s.store.GetChildTask(ctx, asg.ChildTaskID)
	if err != nil {
		return nodeproto.AssignmentResultResponse{}, err
	}

	var changedFiles []string
	var computedDiffHash string
	if m.ArtifactFormat == "tar.gz" {
		extractDir, mErr := os.MkdirTemp("", "haise-art-chk-*")
		if mErr != nil {
			return nodeproto.AssignmentResultResponse{}, mErr
		}
		defer func() { _ = os.RemoveAll(extractDir) }()
		files, eErr := nodeproto.ExtractSafeTarGz(bytes.NewReader(data), extractDir, nodeproto.DefaultMaxArchiveBytes, nodeproto.DefaultMaxArchiveFiles)
		if eErr != nil {
			return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArtifact, eErr)
		}
		if child.ExecutionPermissions.ReadOnly && len(files) > 0 {
			return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: read-only child produced files", store.ErrUnauthorizedScope)
		}
		for _, f := range files {
			if !isPathAuthorized(f, child.AuthorizedScope) {
				return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: archive path %q outside authorized scope", store.ErrUnauthorizedScope, f)
			}
		}
		changedFiles = files
		computedDiffHash = req.ArtifactHash
	} else {
		files, _, diffHex, _, vErr := ValidatePatchBytesForChild(child, data)
		if vErr != nil {
			return nodeproto.AssignmentResultResponse{}, vErr
		}
		if diffHex != req.DiffHash {
			return nodeproto.AssignmentResultResponse{}, fmt.Errorf("%w: diff_hash mismatch (got=%s computed=%s)", store.ErrInvalidArtifact, req.DiffHash, diffHex)
		}
		changedFiles = files
		computedDiffHash = diffHex
	}

	_, item, cErr := s.store.AcceptRemoteAssignmentResultFenced(ctx, req, assignmentID, asg.ArtifactPath, computedDiffHash, changedFiles)
	if cErr != nil {
		return nodeproto.AssignmentResultResponse{}, cErr
	}
	s.notifyParent(asg.ParentTaskID)
	intState := ""
	if item != nil {
		intState = string(item.State)
	}
	return nodeproto.AssignmentResultResponse{
		ProtocolVersion:  nodeproto.ProtocolVersion,
		Accepted:         true,
		IntegrationState: intState,
		ServerTime:       s.store.Now(),
	}, nil
}

// Snapshot builds an authoritative point-in-time ClusterSnapshot for HTTP API, CLI, and Dashboard.
func (s *ClusterScheduler) Snapshot(ctx context.Context) (domain.ClusterSnapshot, error) {
	nodes, err := s.store.ListNodes(ctx)
	if err != nil {
		return domain.ClusterSnapshot{}, err
	}
	activeAsgs, err := s.store.ListNodeAssignments(ctx, "", true, 100)
	if err != nil {
		return domain.ClusterSnapshot{}, err
	}
	recentAsgs, err := s.store.ListNodeAssignments(ctx, "", false, 25)
	if err != nil {
		return domain.ClusterSnapshot{}, err
	}
	localActive, remoteActive, err := s.store.CountGlobalActiveWorkers(ctx)
	if err != nil {
		return domain.ClusterSnapshot{}, err
	}
	metrics, _ := s.store.GetP4Metrics(ctx)

	var onlineCount int
	for _, n := range nodes {
		if n.Status == string(domain.NodeStatusOnline) {
			onlineCount++
		}
	}
	if nodes == nil {
		nodes = []domain.NodeInfo{}
	}
	if activeAsgs == nil {
		activeAsgs = []domain.NodeAssignment{}
	}
	if recentAsgs == nil {
		recentAsgs = []domain.NodeAssignment{}
	}

	return domain.ClusterSnapshot{
		ControlPlaneNodeID:      s.controlPlaneNodeID,
		GlobalMaxWorkers:        s.globalMaxWorkers,
		GlobalActiveWorkers:     localActive + remoteActive,
		LocalWorkersCap:         s.localWorkersCap,
		TotalNodes:              len(nodes),
		OnlineNodes:             onlineCount,
		AggregateLimitsRequired: s.requireAggregateLimits,
		Nodes:                   nodes,
		ActiveAssignments:       activeAsgs,
		RecentAssignments:       recentAsgs,
		Metrics:                 metrics,
		CapturedAt:              s.store.Now(),
	}, nil
}
