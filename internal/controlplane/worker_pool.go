package controlplane

import (
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

// WorkerPool manages 4 logical worker identities dynamically assigned roles per child task.
type WorkerPool struct {
	mu     sync.Mutex
	nodeID string
	slots  [4]domain.WorkerSlotStatus
}

// NewWorkerPool initializes the 4 logical worker slots (worker_1..worker_4).
func NewWorkerPool(nodeID string) *WorkerPool {
	return &WorkerPool{
		nodeID: nodeID,
		slots: [4]domain.WorkerSlotStatus{
			{WorkerID: domain.RoleWorker1, NodeID: nodeID},
			{WorkerID: domain.RoleWorker2, NodeID: nodeID},
			{WorkerID: domain.RoleWorker3, NodeID: nodeID},
			{WorkerID: domain.RoleWorker4, NodeID: nodeID},
		},
	}
}

// DetermineWorkerRole dynamically selects a fitting logical role for child without permanently hardcoding slots.
func DetermineWorkerRole(child domain.ChildTask) domain.WorkerRole {
	if child.RetryCount > 0 || child.ReworkCount > 0 {
		return domain.WorkerRoleDebugging
	}
	lowTitle := strings.ToLower(child.Title + " " + child.Module)
	if strings.Contains(lowTitle, "review") || strings.Contains(lowTitle, "audit") {
		return domain.WorkerRoleIndependentReview
	}
	if child.ExecutionPermissions.ReadOnly {
		return domain.WorkerRoleExploration
	}
	if strings.Contains(lowTitle, "integrat") {
		return domain.WorkerRoleIntegrationSupport
	}
	allTests := len(child.AuthorizedScope) > 0
	for _, s := range child.AuthorizedScope {
		base := strings.ToLower(filepath.Base(strings.TrimSpace(s)))
		if !strings.HasSuffix(base, "_test.go") && !strings.HasSuffix(base, "_test.py") &&
			!strings.HasPrefix(base, "test_") && !strings.Contains(base, ".test.") {
			allTests = false
			break
		}
	}
	if allTests || strings.Contains(lowTitle, "test") {
		return domain.WorkerRoleTestEngineering
	}
	return domain.WorkerRoleImplementation
}

// AcquireSlot reserves an available logical worker slot and assigns role + execution bindings cleanly.
func (p *WorkerPool) AcquireSlot(child domain.ChildTask, role domain.WorkerRole, wsID, wsPath string) (domain.AgentRole, domain.WorkerRole, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if role == "" {
		role = DetermineWorkerRole(child)
	}
	now := time.Now().UTC()
	for i := range p.slots {
		if !p.slots[i].Busy {
			p.slots[i].Busy = true
			p.slots[i].AssignedRole = role
			p.slots[i].ParentTaskID = child.ParentTaskID
			p.slots[i].ChildTaskID = child.ID
			p.slots[i].ProviderID = child.ProviderID
			p.slots[i].AccountID = child.AccountID
			p.slots[i].AttemptNumber = child.CurrentAttempt + 1
			p.slots[i].WorkspaceID = wsID
			p.slots[i].WorkspacePath = wsPath
			p.slots[i].NodeID = p.nodeID
			p.slots[i].StartedAt = &now
			return p.slots[i].WorkerID, role, true
		}
	}
	return "", "", false
}

// UpdateSlotWorkspace updates slot metadata once workspace creation completes.
func (p *WorkerPool) UpdateSlotWorkspace(workerID domain.AgentRole, wsID, wsPath string, attemptNum int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.slots {
		if p.slots[i].WorkerID == workerID {
			p.slots[i].WorkspaceID = wsID
			p.slots[i].WorkspacePath = wsPath
			if attemptNum > 0 {
				p.slots[i].AttemptNumber = attemptNum
			}
			return
		}
	}
}

// ReleaseSlot frees a logical worker slot after child execution finishes or fails.
func (p *WorkerPool) ReleaseSlot(workerID domain.AgentRole) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.slots {
		if p.slots[i].WorkerID == workerID {
			p.slots[i] = domain.WorkerSlotStatus{
				WorkerID: workerID,
				NodeID:   p.nodeID,
			}
			return
		}
	}
}

// Slots returns a snapshot copy of all 4 logical worker slots.
func (p *WorkerPool) Slots() []domain.WorkerSlotStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]domain.WorkerSlotStatus, len(p.slots))
	copy(out, p.slots[:])
	return out
}
