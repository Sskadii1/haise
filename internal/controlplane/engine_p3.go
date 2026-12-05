package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/policy"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/store"
)

type p3ChildConfig struct {
	Priority               *int              `json:"priority,omitempty"`
	MemoryMB               int64             `json:"memory_mb,omitempty"`
	CPUMilli               int64             `json:"cpu_milli,omitempty"`
	DiskMB                 int64             `json:"disk_mb,omitempty"`
	WorkloadClass          string            `json:"workload_class,omitempty"`
	ProviderID             string            `json:"provider_id,omitempty"`
	AccountID              string            `json:"account_id,omitempty"`
	TargetNodeID           string            `json:"target_node_id,omitempty"`
	ReadOnly               *bool             `json:"read_only,omitempty"`
	AllowNetwork           *bool             `json:"allow_network,omitempty"`
	RequireAggregateLimits *bool             `json:"require_aggregate_limits,omitempty"`
	MaxRetries             *int              `json:"max_retries,omitempty"`
	MaxReworkCycles        *int              `json:"max_rework_cycles,omitempty"`
	BudgetSeconds          int               `json:"budget_seconds,omitempty"`
	WorkerRole             domain.WorkerRole `json:"worker_role,omitempty"`
}

type p3SpecDirectives struct {
	ChildConfigs     map[string]p3ChildConfig `json:"p3_child_configs,omitempty"`
	DefaultResources *domain.ResourceRequest  `json:"p3_default_resources,omitempty"`
	StarvationAgeMs  int64                    `json:"p3_starvation_age_ms,omitempty"`
}

type childExecOutcome struct {
	ChildID       string
	PlanTaskID    string
	ProviderCalls int
	QueueWaitMs   int64
	DurationMs    int64
	HasTokens     bool
	InputTokens   int64
	OutputTokens  int64
	FatalErr      error
}

func parseP3SpecDirectives(specPayload string) p3SpecDirectives {
	var dirs p3SpecDirectives
	if strings.TrimSpace(specPayload) != "" {
		_ = json.Unmarshal([]byte(specPayload), &dirs)
	}
	return dirs
}

func buildChildTasksFromPlan(task domain.Task, plan *debate.SynthesizedEngineeringPlan, parentAttempt int) []domain.ChildTask {
	dirs := parseP3SpecDirectives(task.SpecPayload)
	planHash := plan.PlanSHA256
	if planHash == "" {
		planHash = task.SynthesizedPlanHash
	}
	baseProvider := task.ProviderID
	if baseProvider == "" {
		baseProvider = "mock"
	}
	defaultRetries := task.MaxRetries
	if defaultRetries <= 0 {
		defaultRetries = 2
	}
	defaultRework := task.MaxReworkCycles
	if defaultRework <= 0 {
		defaultRework = 2
	}
	defaultBudget := task.BudgetSeconds
	if defaultBudget <= 0 {
		defaultBudget = 300
	}

	out := make([]domain.ChildTask, 0, len(plan.ImplementationTasks))
	total := len(plan.ImplementationTasks)
	for i, pt := range plan.ImplementationTasks {
		prio := total - i
		readOnly := false
		allowNet := false
		provID := baseProvider
		acctID := ""
		maxRetries := defaultRetries
		maxRework := defaultRework
		budgetSec := defaultBudget
		var role domain.WorkerRole

		resReq := domain.ResourceRequest{
			WorkloadClass: "cpu",
			CPUMilli:      1000,
			DiskMB:        64,
		}
		if dirs.DefaultResources != nil {
			if dirs.DefaultResources.WorkloadClass != "" {
				resReq.WorkloadClass = dirs.DefaultResources.WorkloadClass
			}
			if dirs.DefaultResources.MemoryMB > 0 {
				resReq.MemoryMB = dirs.DefaultResources.MemoryMB
			}
			if dirs.DefaultResources.CPUMilli > 0 {
				resReq.CPUMilli = dirs.DefaultResources.CPUMilli
			}
			if dirs.DefaultResources.DiskMB > 0 {
				resReq.DiskMB = dirs.DefaultResources.DiskMB
			}
		}

		var targetNodeID string
		var reqAggLimits bool
		if cc, ok := dirs.ChildConfigs[pt.ID]; ok {
			if cc.Priority != nil {
				prio = *cc.Priority
			}
			if cc.ReadOnly != nil {
				readOnly = *cc.ReadOnly
			}
			if cc.AllowNetwork != nil {
				allowNet = *cc.AllowNetwork
			}
			if cc.RequireAggregateLimits != nil {
				reqAggLimits = *cc.RequireAggregateLimits
			}
			if cc.TargetNodeID != "" {
				targetNodeID = cc.TargetNodeID
			}
			if cc.ProviderID != "" {
				provID = cc.ProviderID
			}
			if cc.AccountID != "" {
				acctID = cc.AccountID
			}
			if cc.MaxRetries != nil {
				maxRetries = *cc.MaxRetries
			}
			if cc.MaxReworkCycles != nil {
				maxRework = *cc.MaxReworkCycles
			}
			if cc.BudgetSeconds > 0 {
				budgetSec = cc.BudgetSeconds
			}
			if cc.WorkloadClass != "" {
				resReq.WorkloadClass = cc.WorkloadClass
			}
			if cc.MemoryMB > 0 {
				resReq.MemoryMB = cc.MemoryMB
			}
			if cc.CPUMilli > 0 {
				resReq.CPUMilli = cc.CPUMilli
			}
			if cc.DiskMB > 0 {
				resReq.DiskMB = cc.DiskMB
			}
			if cc.WorkerRole != "" {
				role = cc.WorkerRole
			}
		}

		if readOnly && resReq.WorkloadClass == "cpu" {
			resReq.WorkloadClass = "io"
		}
		if resReq.MemoryMB <= 0 {
			if strings.EqualFold(resReq.WorkloadClass, "io") {
				resReq.MemoryMB = 512
			} else {
				resReq.MemoryMB = 1024
			}
		}

		child := domain.ChildTask{
			ParentTaskID:       task.ID,
			ParentAttempt:      parentAttempt,
			PlanTaskID:         pt.ID,
			Title:              pt.Title,
			Module:             pt.Module,
			ApprovedPlanHash:   planHash,
			BaselineCommit:     task.BaselineCommit,
			Dependencies:       append([]string{}, pt.DependsOn...),
			AcceptanceCriteria: append([]string{}, pt.AcceptanceTests...),
			AuthorizedScope:    append([]string{}, pt.OwnedFiles...),
			VerifyCommand:      pt.VerificationCmd,
			ResourceRequest:    resReq,
			ExecutionPermissions: domain.ExecutionPermissions{
				ReadOnly:               readOnly,
				AllowNetwork:           allowNet,
				RequireContainment:     true,
				RequireSandbox:         true,
				RequireAggregateLimits: reqAggLimits,
			},
			TargetNodeID:       targetNodeID,
			ProviderID:         provID,
			AccountID:          acctID,
			AssignedWorkerRole: role,
			Priority:           prio,
			MaxRetries:         maxRetries,
			MaxReworkCycles:    maxRework,
			BudgetSeconds:      budgetSec,
		}
		if child.AssignedWorkerRole == "" {
			child.AssignedWorkerRole = DetermineWorkerRole(child)
		}
		out = append(out, child)
	}
	return out
}

// PoolSnapshot returns the current worker pool, active reservations, recent admission decisions, and cgroup state.
func (e *Engine) PoolSnapshot() domain.PoolSnapshot {
	ps := domain.PoolSnapshot{
		Slots: e.pool.Slots(),
	}
	if e.governor != nil {
		e.governor.PopulateSnapshot(&ps)
	}
	return ps
}

func (e *Engine) primarySandboxBackendName(ctx context.Context) string {
	for _, st := range e.compute.SandboxStatus(ctx) {
		if st.Available {
			return string(st.Kind)
		}
	}
	return string(execsec.BackendUnavailable)
}

func (e *Engine) cancelParentChildren(ctx context.Context, parentTaskID, actor, reason string) {
	_ = e.store.CancelAssignmentsForParent(ctx, parentTaskID, reason)
	children, err := e.store.ListChildTasks(ctx, parentTaskID, 0)
	if err != nil {
		return
	}
	for _, c := range children {
		if domain.IsChildTerminal(c.State) {
			continue
		}
		updated, tErr := e.store.TransitionChildUnfenced(ctx, c.ID, domain.ChildCancelled, actor, reason, nil)
		if tErr == nil && updated.WorkspacePath != "" {
			e.candMgr.CleanupChildWorkspace(context.Background(), parentTaskID, updated.WorkspacePath)
		} else if c.WorkspacePath != "" {
			e.candMgr.CleanupChildWorkspace(context.Background(), parentTaskID, c.WorkspacePath)
		}
	}
}

func (e *Engine) cleanupParentP3Artifacts(parentTaskID string) {
	if parentTaskID == "" || e.cfg.DataDir == "" {
		return
	}
	candRoot := filepath.Join(e.cfg.DataDir, "candidates", parentTaskID)
	_ = os.RemoveAll(candRoot)
	wsRoot := filepath.Join(e.cfg.DataDir, "workspaces", parentTaskID)
	_ = os.RemoveAll(wsRoot)
}

func (e *Engine) executeP3Workflow(
	ctx context.Context,
	proj domain.Project,
	task domain.Task,
	plan *debate.SynthesizedEngineeringPlan,
	parentAttempt int,
	tl *domain.TaskLedger,
	pl *domain.ProgressLedger,
) {
	if plan == nil || len(plan.ImplementationTasks) == 0 {
		e.handleExecutionFailure(ctx, task, tl, pl, "p3_plan", "missing synthesized implementation tasks", "")
		return
	}

	planIDs := make([]string, 0, len(plan.ImplementationTasks))
	for _, pt := range plan.ImplementationTasks {
		planIDs = append(planIDs, pt.ID)
	}
	if dupCheck := mast.DetectDuplicatePlanTasks(planIDs); dupCheck.Halted {
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "mast", func(t *domain.Task) {
			t.MASTFailureCode = string(dupCheck.Code)
			t.ErrorMessage = dupCheck.Message
		})
		return
	}

	specs := buildChildTasksFromPlan(task, plan, parentAttempt)
	if e.cfg.RequireAggregateLimits {
		for i := range specs {
			specs[i].ExecutionPermissions.RequireAggregateLimits = true
		}
	}
	if _, err := e.store.MaterializeChildGraph(ctx, task.ID, parentAttempt, specs); err != nil {
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "control_plane", func(t *domain.Task) {
			t.MASTFailureCode = string(mast.CodeSpecViolation)
			t.ErrorMessage = redact.String(err.Error())
		})
		return
	}

	if _, err := e.integrator.EnsureCheckpoint(ctx, proj, task, parentAttempt); err != nil {
		e.handleExecutionFailure(ctx, task, tl, pl, "p3_checkpoint", redact.String(err.Error()), "")
		return
	}

	dirs := parseP3SpecDirectives(task.SpecPayload)
	starvationThreshold := 5 * time.Second
	if dirs.StarvationAgeMs > 0 {
		starvationThreshold = time.Duration(dirs.StarvationAgeMs) * time.Millisecond
	}

	var (
		childWg          sync.WaitGroup
		activeMu         sync.Mutex
		activeCount      int
		peakLocal        int
		queueWaitTotalMs int64
		execTotalMs      int64
		integrationTotal int64
		verifyTotal      int64
		providerCalls    int
		fatalSandboxErr  error
	)

	outcomeCh := make(chan childExecOutcome, 16)
	p3WakeCh := make(chan struct{}, 16)
	signalWake := func() {
		select {
		case p3WakeCh <- struct{}{}:
		default:
		}
	}
	e.registerP3Wake(task.ID, signalWake)
	defer e.unregisterP3Wake(task.ID)

	lastDeferEmit := make(map[string]time.Time)
	pollInterval := e.cfg.PollInterval
	if pollInterval <= 0 || pollInterval > 35*time.Millisecond {
		pollInterval = 25 * time.Millisecond
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	drainOutcomes := func() {
		for {
			select {
			case out := <-outcomeCh:
				queueWaitTotalMs += out.QueueWaitMs
				execTotalMs += out.DurationMs
				providerCalls += out.ProviderCalls
				if out.FatalErr != nil && fatalSandboxErr == nil {
					if errors.Is(out.FatalErr, execsec.ErrSandboxBlocker) ||
						errors.Is(out.FatalErr, provider.ErrProviderContainmentBlocked) ||
						errors.Is(out.FatalErr, execsec.ErrPolicyDenied) {
						fatalSandboxErr = out.FatalErr
					}
				}
			default:
				return
			}
		}
	}

	var deadlockAssessment mast.Assessment

	for {
		if ctx.Err() != nil {
			break
		}
		if e.cluster != nil {
			_ = e.cluster.SweepLiveness(ctx)
		}

		// Verify parent task lease & non-terminal status before scheduling more children.
		currParent, pErr := e.store.GetTask(ctx, task.ID)
		if pErr != nil || currParent.LeaseToken != task.LeaseToken || domain.IsTerminal(currParent.State) || currParent.State == domain.StatePaused {
			break
		}

		drainOutcomes()
		if fatalSandboxErr != nil {
			break
		}

		allChildren, err := e.store.ListChildTasks(ctx, task.ID, parentAttempt)
		if err != nil {
			time.Sleep(pollInterval)
			continue
		}

		// Promote any children left in RETRYING / REWORK_REQUIRED back to QUEUED.
		promotedTrans := false
		for _, c := range allChildren {
			if c.State == domain.ChildRetrying || c.State == domain.ChildReworkRequired {
				if _, pErr := e.store.TransitionChildUnfenced(ctx, c.ID, domain.ChildQueued, "control_plane", "promote retry/rework child", nil); pErr == nil {
					promotedTrans = true
				}
			}
		}
		if promotedTrans {
			allChildren, _ = e.store.ListChildTasks(ctx, task.ID, parentAttempt)
		}

		// Drain ready integration queue serially before evaluating dependencies.
		progressed, iMs, vMs, iqErr := e.integrator.ProcessQueue(ctx, proj, task, parentAttempt, plan, allChildren)
		integrationTotal += iMs
		verifyTotal += vMs
		if iqErr != nil {
			if errors.Is(iqErr, execsec.ErrSandboxBlocker) || errors.Is(iqErr, execsec.ErrPolicyDenied) || errors.Is(iqErr, execsec.ErrPathTraversal) {
				fatalSandboxErr = iqErr
				break
			}
			if errors.Is(iqErr, store.ErrStaleLease) {
				break
			}
		}

		if progressed {
			allChildren, _ = e.store.ListChildTasks(ctx, task.ID, parentAttempt)
		}

		// Propagate upstream terminal failures to waiting downstream dependents.
		_, _ = e.store.PropagateDependencyFailure(ctx, task.ID, parentAttempt)
		allChildren, _ = e.store.ListChildTasks(ctx, task.ID, parentAttempt)

		var awaitingInt, inDBActive, pendingCount, runnableCount int
		allTerminal := true
		for _, c := range allChildren {
			if !domain.IsChildTerminal(c.State) {
				allTerminal = false
			}
			switch c.State {
			case domain.ChildAwaitingIntegration, domain.ChildIntegrating:
				awaitingInt++
			case domain.ChildRunning, domain.ChildVerifying, domain.ChildRetrying, domain.ChildReworkRequired:
				inDBActive++
			case domain.ChildPending:
				pendingCount++
			case domain.ChildReady, domain.ChildQueued:
				runnableCount++
			}
		}

		activeMu.Lock()
		curActive := activeCount
		activeMu.Unlock()

		if allTerminal && curActive == 0 {
			break
		}

		// Enforce policy refusal on forbidden network requests on queued children, then list runnable ready tasks.
		ready, _ := e.store.ListReadyChildTasks(ctx, task.ID, parentAttempt)

		if curActive == 0 && len(ready) == 0 && awaitingInt == 0 && inDBActive == 0 && runnableCount == 0 && pendingCount > 0 {
			if dl := mast.DetectDependencyDeadlock(allChildren); dl.Halted {
				deadlockAssessment = dl
				break
			}
		}

		// Determine starvation-protected ordering across ready children.
		var highestStarvedID string
		var oldestWait time.Duration
		now := time.Now().UTC()
		for _, c := range ready {
			refTime := c.CreatedAt
			if c.QueuedAt != nil {
				refTime = *c.QueuedAt
			}
			wait := now.Sub(refTime)
			if wait >= starvationThreshold && wait > oldestWait {
				oldestWait = wait
				highestStarvedID = c.ID
			}
		}

		sort.SliceStable(ready, func(i, j int) bool {
			if ready[i].ID == highestStarvedID && ready[j].ID != highestStarvedID {
				return true
			}
			if ready[j].ID == highestStarvedID && ready[i].ID != highestStarvedID {
				return false
			}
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

		globalCap := e.cfg.MaxWorkers
		if globalCap <= 0 || globalCap > 4 {
			globalCap = 4
		}

		for _, child := range ready {
			if ctx.Err() != nil {
				break
			}
			if child.ExecutionPermissions.AllowNetwork {
				_, _ = e.store.TransitionChildUnfenced(ctx, child.ID, domain.ChildFailed, "exec_policy", "network access denied", func(c *domain.ChildTask) {
					c.MASTFailureCode = execsec.ErrPolicyDenied.Error()
					c.ErrorMessage = "child task network access is forbidden by P3 security policy"
				})
				signalWake()
				continue
			}

			// Remote-only mode (--local-workers=0) or pinned to a non-local registered node: leave QUEUED for pull polling.
			if e.cfg.DisableLocalWorkers {
				continue
			}
			if child.TargetNodeID != "" && child.TargetNodeID != e.cfg.NodeID && child.TargetNodeID != e.cfg.NodeName {
				continue
			}

			localRunning, remoteRunning, _ := e.store.CountGlobalActiveWorkers(ctx)
			if localRunning+remoteRunning >= globalCap {
				break
			}

			role := child.AssignedWorkerRole
			if role == "" {
				role = DetermineWorkerRole(child)
			}
			workerID, assignedRole, acquiredSlot := e.pool.AcquireSlot(child, role, "", "")
			if !acquiredSlot {
				break
			}

			res, dec := e.governor.TryAdmit(ctx, AdmissionRequest{
				Child:            child,
				WorkerID:         workerID,
				HighestStarvedID: highestStarvedID,
			})
			if !dec.Admitted {
				e.pool.ReleaseSlot(workerID)
				key := child.ID + ":" + dec.ReasonCode
				if prev, seen := lastDeferEmit[key]; !seen || now.Sub(prev) > 2*time.Second {
					lastDeferEmit[key] = now
					evPayload, _ := json.Marshal(dec)
					_, _ = e.store.AppendEvent(ctx, domain.Event{
						TaskID:      task.ID,
						ProjectID:   task.ProjectID,
						Type:        "p3.admission_deferred",
						Actor:       "resource_governor",
						PayloadJSON: string(evPayload),
					})
				}

				switch dec.ReasonCode {
				case "ADMISSION_DENIED_QUOTA_EXHAUSTED", "ADMISSION_DENIED_PROVIDER_DISABLED":
					_, _ = e.store.TransitionChildUnfenced(ctx, child.ID, domain.ChildEscalated, "resource_governor", dec.ReasonCode, func(c *domain.ChildTask) {
						c.MASTFailureCode = dec.ReasonCode
						c.ErrorMessage = dec.ReasonDetail
					})
					signalWake()
				case "ADMISSION_DEFERRED_CONCURRENCY_CAP", "ADMISSION_PAUSED_ZERO_CAP", "ADMISSION_DENIED_UNKNOWN_HARDWARE":
					// Pool capacity saturated or paused; stop dispatching further items on this tick.
					goto waitNextTick
				case "ADMISSION_DEFERRED_MEMORY", "ADMISSION_DEFERRED_CGROUP_PIDS", "ADMISSION_DEFERRED_PROVIDER_CAP", "ADMISSION_DEFERRED_ACCOUNT_CAP", "ADMISSION_DEFERRED_UNKNOWN_QUOTA_CAP":
					if child.ID == highestStarvedID {
						// Do not falsely block unrelated smaller/other-provider tasks behind a memory/provider bottleneck.
						highestStarvedID = ""
					}
					continue
				default:
					continue
				}
				continue
			}

			// Reserve succeeded: emit admission event and acquire durable fenced child lease.
			admitPayload, _ := json.Marshal(dec)
			_, _ = e.store.AppendEvent(ctx, domain.Event{
				TaskID:      task.ID,
				ProjectID:   task.ProjectID,
				Type:        "p3.child_admitted",
				Actor:       "resource_governor",
				PayloadJSON: string(admitPayload),
			})

			ownerID := fmt.Sprintf("%s:%s:%s", e.cfg.NodeID, workerID, child.ID)
			leased, lErr := e.store.AcquireChildLease(ctx, child.ID, ownerID, workerID, assignedRole, e.cfg.LeaseTTL, "")
			if lErr != nil {
				e.governor.Release(res.ID, "", 0)
				e.pool.ReleaseSlot(workerID)
				continue
			}

			activeMu.Lock()
			activeCount++
			if activeCount > peakLocal {
				peakLocal = activeCount
			}
			activeMu.Unlock()

			childWg.Add(1)
			go func(ch domain.ChildTask, wID domain.AgentRole, wRole domain.WorkerRole, rsv domain.ResourceReservation) {
				var out childExecOutcome
				defer func() {
					activeMu.Lock()
					activeCount--
					activeMu.Unlock()
					outcomeCh <- out
					signalWake()
					childWg.Done()
				}()
				out = e.runChildWorkerAttempt(ctx, proj, task, parentAttempt, ch, plan, wID, wRole, rsv)
			}(leased, workerID, assignedRole, res)
		}

	waitNextTick:
		select {
		case <-ctx.Done():
		case <-p3WakeCh:
		case <-ticker.C:
		}
	}

	childWg.Wait()
	drainOutcomes()

	if ctx.Err() != nil {
		return
	}

	// Perform one final queue drain if nothing fatally blocked integration.
	if fatalSandboxErr == nil {
		if refreshedChildren, err := e.store.ListChildTasks(ctx, task.ID, parentAttempt); err == nil {
			_, iMs, vMs, iqErr := e.integrator.ProcessQueue(ctx, proj, task, parentAttempt, plan, refreshedChildren)
			integrationTotal += iMs
			verifyTotal += vMs
			if iqErr != nil && (errors.Is(iqErr, execsec.ErrSandboxBlocker) || errors.Is(iqErr, execsec.ErrPolicyDenied) || errors.Is(iqErr, execsec.ErrPathTraversal)) {
				fatalSandboxErr = iqErr
			}
			_, _ = e.store.PropagateDependencyFailure(ctx, task.ID, parentAttempt)
		}
	}

	if fatalSandboxErr != nil {
		e.cancelParentChildren(ctx, task.ID, "exec_policy", redact.String(fatalSandboxErr.Error()))
	}

	finalChildren, _ := e.store.ListChildTasks(ctx, task.ID, parentAttempt)
	var completedCount, failedCount, blockedCount int
	var firstEscalated, firstFailed, firstBlocked *domain.ChildTask
	for i := range finalChildren {
		c := finalChildren[i]
		switch c.State {
		case domain.ChildCompleted:
			completedCount++
		case domain.ChildEscalated:
			failedCount++
			if firstEscalated == nil {
				cp := c
				firstEscalated = &cp
			}
		case domain.ChildFailed:
			failedCount++
			if firstFailed == nil {
				cp := c
				firstFailed = &cp
			}
		case domain.ChildBlockedDependency:
			blockedCount++
			if firstBlocked == nil {
				cp := c
				firstBlocked = &cp
			}
		}
	}

	govPeak, sampledTreePeak, cgPeak := e.governor.PeakMetrics()
	if peakLocal > govPeak {
		govPeak = peakLocal
	}
	snap := e.PoolSnapshot()
	selfRSS := provider.ReadSelfRSSBytes()
	tel := domain.P3Telemetry{
		ParentTaskID:          task.ID,
		ParentAttempt:         parentAttempt,
		TotalChildren:         len(finalChildren),
		CompletedChildren:     completedCount,
		FailedChildren:        failedCount,
		BlockedChildren:       blockedCount,
		RequestedConcurrency:  snap.RequestedConcurrency,
		EffectiveConcurrency:  snap.EffectiveMaxAdmitted,
		PeakConcurrentWorkers: govPeak,
		QueueWaitTotalMs:      queueWaitTotalMs,
		ExecutionTotalMs:      execTotalMs,
		IntegrationTotalMs:    integrationTotal,
		VerificationTotalMs:   verifyTotal,
		ProviderCalls:         providerCalls,
		ObservableTokenUsage:  "UNKNOWN",
		PeakControlPlaneRSS:   selfRSS,
		SampledPeakTreeRSS:    sampledTreePeak,
		CgroupPeakMemoryBytes: cgPeak,
		WorkspaceDiskBytes:    snap.WorkspaceDiskBytes,
		SandboxBackend:        e.primarySandboxBackendName(ctx),
	}
	_ = e.store.UpsertP3Telemetry(ctx, tel)

	// Re-check lease & terminal state (Pause/Cancel may have moved parent cleanly).
	currParent, pErr := e.store.GetTask(ctx, task.ID)
	if pErr != nil || currParent.LeaseToken != task.LeaseToken || domain.IsTerminal(currParent.State) || currParent.State == domain.StatePaused {
		return
	}

	if fatalSandboxErr != nil {
		code := execsec.ErrPolicyDenied.Error()
		if errors.Is(fatalSandboxErr, execsec.ErrSandboxBlocker) || errors.Is(fatalSandboxErr, provider.ErrProviderContainmentBlocked) {
			code = execsec.ErrSandboxBlocker.Error()
		} else if errors.Is(fatalSandboxErr, execsec.ErrPathTraversal) {
			code = execsec.ErrPathTraversal.Error()
		}
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "exec_policy", func(t *domain.Task) {
			t.MASTFailureCode = code
			t.ErrorMessage = redact.String(fatalSandboxErr.Error())
		})
		return
	}

	if deadlockAssessment.Halted {
		pl.CurrentStep = string(domain.StateEscalated)
		pl.NextAction = "none"
		_ = e.store.UpsertLedgers(ctx, *tl, *pl)
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "mast", func(t *domain.Task) {
			t.MASTFailureCode = string(deadlockAssessment.Code)
			t.ErrorMessage = deadlockAssessment.Message
		})
		return
	}

	if firstEscalated != nil {
		pl.CurrentStep = string(domain.StateEscalated)
		pl.NextAction = "none"
		_ = e.store.UpsertLedgers(ctx, *tl, *pl)
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "p3_worker", func(t *domain.Task) {
			t.MASTFailureCode = firstEscalated.MASTFailureCode
			t.ErrorMessage = fmt.Sprintf("child %s escalated: %s", firstEscalated.PlanTaskID, firstEscalated.ErrorMessage)
		})
		return
	}

	if firstFailed != nil {
		code := firstFailed.MASTFailureCode
		msg := fmt.Sprintf("child %s failed: %s", firstFailed.PlanTaskID, firstFailed.ErrorMessage)
		if code == execsec.ErrSandboxBlocker.Error() || code == execsec.ErrPolicyDenied.Error() || code == execsec.ErrPathTraversal.Error() {
			_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "exec_policy", func(t *domain.Task) {
				t.MASTFailureCode = code
				t.ErrorMessage = msg
			})
			return
		}
		pl.CurrentStep = string(domain.StateFailed)
		pl.NextAction = "none"
		_ = e.store.UpsertLedgers(ctx, *tl, *pl)
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "p3_worker", func(t *domain.Task) {
			t.MASTFailureCode = code
			t.ErrorMessage = msg
		})
		return
	}

	if completedCount != len(finalChildren) {
		msg := "incomplete child DAG execution"
		if firstBlocked != nil {
			msg = fmt.Sprintf("child %s blocked by failed dependency: %s", firstBlocked.PlanTaskID, firstBlocked.ErrorMessage)
		}
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "p3_worker", func(t *domain.Task) {
			t.ErrorMessage = msg
		})
		return
	}

	// All children COMPLETED cleanly: verify unified candidate repository and execute final parent verification & bound approval gate.
	cp, err := e.store.GetIntegrationCheckpoint(ctx, task.ID, parentAttempt)
	if err != nil {
		e.handleExecutionFailure(ctx, task, tl, pl, "p3_candidate_checkpoint", err.Error(), "")
		return
	}
	candRepo := cp.CandidateWorkspace

	task, err = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateVerifying, "integrator", func(t *domain.Task) {
		t.WorkspacePath = candRepo
	})
	if err != nil {
		return
	}

	diffText, headSHA, diffHash, err := e.compute.DiffWorkspace(ctx, &provider.Workspace{
		TaskID:      task.ID,
		LeaseToken:  task.LeaseToken,
		Path:        candRepo,
		BaselineSHA: task.BaselineCommit,
	})
	if err != nil {
		e.handleExecutionFailure(ctx, task, tl, pl, "p3_diff_candidate", err.Error(), "")
		return
	}
	_ = e.savePatchArtifact(task.ID, task.LeaseToken, diffText)

	verifyCmd := strings.TrimSpace(task.VerifyCommand)
	if verifyCmd == "" {
		verifyCmd = strings.TrimSpace(proj.VerifyCommand)
	}

	attempt := task.ReworkCount + task.RetryCount + 1
	var ev domain.EvidenceRecord
	if verifyCmd != "" {
		op, opArgs, parseErr := execsec.ParseLegacyVerificationCommand(verifyCmd)
		if parseErr != nil {
			ev = domain.EvidenceRecord{
				TaskID:           task.ID,
				Attempt:          attempt,
				LeaseToken:       task.LeaseToken,
				PlanHash:         task.SynthesizedPlanHash,
				ExecutionBackend: "policy_denied",
				Blocked:          true,
				Step:             "verify",
				CommitSHA:        headSHA,
				ArtifactHash:     diffHash,
				Command:          redact.String(verifyCmd),
				ExitCode:         -1,
				StderrExcerpt:    redact.String(parseErr.Error()),
				Verified:         false,
			}
			_, _ = e.store.SaveEvidenceFenced(ctx, task.LeaseToken, ev)
			payload, _ := json.Marshal(map[string]any{"backend": "policy_denied", "reason": redact.String(parseErr.Error())})
			_, _ = e.store.AppendEvent(ctx, domain.Event{
				TaskID:      task.ID,
				ProjectID:   task.ProjectID,
				Type:        "execution.blocked",
				Actor:       "exec_policy",
				PayloadJSON: string(payload),
			})
			_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "exec_policy", func(t *domain.Task) {
				t.MASTFailureCode = execsec.ErrPolicyDenied.Error()
				t.ErrorMessage = redact.String(parseErr.Error())
			})
			return
		}

		vStart := time.Now()
		res, runErr := e.compute.RunSandboxed(ctx, execsec.ExecutionRequest{
			Version:           execsec.ContractVersion,
			OperationID:       op,
			Args:              opArgs,
			WorkDir:           candRepo,
			WorkspaceRoot:     candRepo,
			TrustClass:        execsec.TrustUntrustedRepo,
			NetworkPolicy:     execsec.NetworkNone,
			ReadOnlyWorkspace: true,
			Timeout:           time.Duration(task.BudgetSeconds) * time.Second,
			AllowNonZero:      true,
		})
		vDur := time.Since(vStart).Milliseconds()
		tel.VerificationTotalMs += vDur
		tel.PeakControlPlaneRSS = provider.ReadSelfRSSBytes()
		_ = e.store.UpsertP3Telemetry(ctx, tel)

		if ctx.Err() != nil {
			return
		}

		isBlocked := errors.Is(runErr, execsec.ErrSandboxBlocker) ||
			errors.Is(runErr, execsec.ErrPolicyDenied) ||
			errors.Is(runErr, execsec.ErrPathTraversal) ||
			(res != nil && res.Blocked)
		if isBlocked {
			code := execsec.ErrPolicyDenied.Error()
			backendStr := "policy_denied"
			if errors.Is(runErr, execsec.ErrSandboxBlocker) {
				code = execsec.ErrSandboxBlocker.Error()
				backendStr = string(execsec.BackendUnavailable)
			}
			specHash := ""
			displayCmd := verifyCmd
			reason := ""
			if runErr != nil {
				reason = runErr.Error()
			}
			if res != nil {
				if res.Backend != "" {
					backendStr = string(res.Backend)
				}
				if res.SpecSHA256 != "" {
					specHash = res.SpecSHA256
				}
				if res.DisplayCommand != "" {
					displayCmd = res.DisplayCommand
				}
				if res.DenialReason != "" && reason == "" {
					reason = res.DenialReason
				}
			}
			ev = domain.EvidenceRecord{
				TaskID:           task.ID,
				Attempt:          attempt,
				LeaseToken:       task.LeaseToken,
				PlanHash:         task.SynthesizedPlanHash,
				OperationID:      string(op),
				SpecSHA256:       specHash,
				ExecutionBackend: backendStr,
				Blocked:          true,
				Step:             "verify",
				CommitSHA:        headSHA,
				ArtifactHash:     diffHash,
				Command:          redact.String(displayCmd),
				ExitCode:         -1,
				StderrExcerpt:    redact.String(reason),
				Verified:         false,
			}
			_, _ = e.store.SaveEvidenceFenced(ctx, task.LeaseToken, ev)
			payload, _ := json.Marshal(map[string]any{
				"operation_id": string(op),
				"spec_sha256":  specHash,
				"backend":      backendStr,
				"reason":       redact.String(reason),
			})
			_, _ = e.store.AppendEvent(ctx, domain.Event{
				TaskID:      task.ID,
				ProjectID:   task.ProjectID,
				Type:        "execution.blocked",
				Actor:       "exec_policy",
				PayloadJSON: string(payload),
			})
			_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "exec_policy", func(t *domain.Task) {
				t.MASTFailureCode = code
				t.ErrorMessage = redact.String(reason)
			})
			return
		}
		if runErr != nil && !errors.Is(runErr, execsec.ErrExecTimeout) && (res == nil || res.ExitCode == -1) {
			e.handleExecutionFailure(ctx, task, tl, pl, "verify", redact.String(runErr.Error()), diffHash)
			return
		}
		if res == nil {
			e.handleExecutionFailure(ctx, task, tl, pl, "verify", "empty sandbox result", diffHash)
			return
		}
		ev = domain.EvidenceRecord{
			TaskID:           task.ID,
			Attempt:          attempt,
			LeaseToken:       task.LeaseToken,
			PlanHash:         task.SynthesizedPlanHash,
			OperationID:      string(res.OperationID),
			SpecSHA256:       res.SpecSHA256,
			ExecutionBackend: string(res.Backend),
			Blocked:          false,
			Step:             "verify",
			CommitSHA:        headSHA,
			ArtifactHash:     diffHash,
			Command:          res.DisplayCommand,
			ExitCode:         res.ExitCode,
			StdoutExcerpt:    redact.String(res.Stdout),
			StderrExcerpt:    redact.String(res.Stderr),
			DurationMs:       res.Duration.Milliseconds(),
			Verified:         res.ExitCode == 0 && !res.TimedOut && !res.Blocked,
		}
	} else {
		ev = domain.EvidenceRecord{
			TaskID:           task.ID,
			Attempt:          attempt,
			LeaseToken:       task.LeaseToken,
			PlanHash:         task.SynthesizedPlanHash,
			ExecutionBackend: "none",
			Step:             "verify",
			CommitSHA:        headSHA,
			ArtifactHash:     diffHash,
			Command:          "(none)",
			ExitCode:         0,
			StdoutExcerpt:    fmt.Sprintf("All %d P3 child task(s) integrated cleanly", completedCount),
			DurationMs:       tel.ExecutionTotalMs,
			Verified:         true,
		}
	}

	if _, err := e.store.SaveEvidenceFenced(ctx, task.LeaseToken, ev); err != nil {
		return
	}

	mastCheck := mast.CheckCompletionEvidence(verifyCmd, []domain.EvidenceRecord{ev}, true)
	if mastCheck.Code != mast.CodeNone {
		sig := mast.ComputeAttemptSignature(verifyCmd, ev.ExitCode, ev.StderrExcerpt, diffHash)
		loopCheck := mast.RecordAndCheckLoop(pl, task, sig, 2)
		_ = e.store.UpsertLedgers(ctx, *tl, *pl)
		if loopCheck.Halted {
			_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "mast", func(t *domain.Task) {
				t.MASTFailureCode = string(loopCheck.Code)
				t.ErrorMessage = loopCheck.Message
			})
			return
		}
		e.handleExecutionFailure(ctx, task, tl, pl, verifyCmd, mastCheck.Message, diffHash)
		return
	}

	task, err = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateReviewing, "integrator", nil)
	if err != nil {
		return
	}

	shadowRec := "approve"
	rssSnap := CaptureResourceSnapshot()
	shadowPayload, _ := json.Marshal(map[string]any{
		"mode":           "shadow_deterministic",
		"recommendation": shadowRec,
		"artifact_hash":  diffHash,
		"rss_mb":         rssSnap.ProcessRSSMB,
		"p3_children":    completedCount,
	})
	_, _ = e.store.AppendEvent(ctx, domain.Event{
		TaskID:      task.ID,
		ProjectID:   task.ProjectID,
		Type:        "supervisor.shadow_evaluated",
		Actor:       string(domain.RoleSupervisor),
		PayloadJSON: string(shadowPayload),
	})

	evidenceList, _ := e.store.ListEvidence(ctx, task.ID)
	gate, gateErr := policy.EvaluateCompletionGate(proj, task, evidenceList, shadowRec)
	if gateErr != nil {
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "policy", func(t *domain.Task) {
			t.ErrorMessage = gateErr.Error()
		})
		return
	}

	if gate.RequireApproval {
		pl.CurrentStep = string(domain.StateAwaitingApproval)
		pl.NextAction = "await_human_approval"
	} else {
		pl.CurrentStep = string(domain.StateCompleted)
		pl.NextAction = "none"
	}

	_, err = e.store.AcceptVerificationAndGateFenced(ctx, task.LeaseToken, task.ID, gate.RequireApproval, domain.ApprovalRecord{
		GateType:       "human_signoff",
		Status:         domain.ApprovalPending,
		BaselineCommit: task.BaselineCommit,
		ArtifactHash:   diffHash,
		PlanHash:       task.SynthesizedPlanHash,
		RequestedBy:    "policy_engine",
		Reason:         gate.Reason,
	}, *tl, *pl)
	if err != nil {
		return
	}
	if !gate.RequireApproval {
		e.cleanupParentP3Artifacts(task.ID)
	}
}

func (e *Engine) runChildWorkerAttempt(
	ctx context.Context,
	proj domain.Project,
	parentTask domain.Task,
	parentAttempt int,
	leased domain.ChildTask,
	plan *debate.SynthesizedEngineeringPlan,
	workerID domain.AgentRole,
	workerRole domain.WorkerRole,
	res domain.ResourceReservation,
) childExecOutcome {
	var obsMem uint64
	defer e.pool.ReleaseSlot(workerID)
	defer func() {
		e.governor.Release(res.ID, leased.PlanTaskID, obsMem)
	}()

	var queueWaitMs int64
	if leased.QueuedAt != nil {
		queueWaitMs = time.Since(*leased.QueuedAt).Milliseconds()
		if queueWaitMs < 0 {
			queueWaitMs = 0
		}
	}

	// Start child lease heartbeat while active.
	hbStop := make(chan struct{})
	defer close(hbStop)
	go func(childID string, leaseToken int64) {
		interval := e.cfg.LeaseTTL / 3
		if interval < 100*time.Millisecond {
			interval = 100 * time.Millisecond
		}
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-ctx.Done():
				return
			case <-tk.C:
				if err := e.store.RenewChildLease(ctx, childID, leaseToken, e.cfg.LeaseTTL); errors.Is(err, store.ErrStaleLease) {
					return
				}
			}
		}
	}(leased.ID, leased.LeaseToken)

	// Collect completed dependency artifact metadata & build deterministic isolated dependency base worktree.
	allChildren, _ := e.store.ListChildTasks(ctx, parentTask.ID, parentAttempt)
	byChildID := make(map[string]domain.ChildTask, len(allChildren))
	for _, ch := range allChildren {
		byChildID[ch.ID] = ch
	}
	artPaths := make(map[string]string, len(allChildren))
	for _, ch := range allChildren {
		if ch.ArtifactID != "" {
			artPaths[ch.ID] = ch.ArtifactID
		}
	}
	if items, qErr := e.store.ListIntegrationQueue(ctx, parentTask.ID); qErr == nil {
		for _, it := range items {
			if it.State == domain.IntegrationAccepted && it.ArtifactPath != "" {
				artPaths[it.ChildTaskID] = it.ArtifactPath
			}
		}
	}

	wsID, wsPath, candBaseSHA, depRefs, cr, prepErr := e.candMgr.PrepareChildWorkspace(
		ctx, proj.RepoPath, parentTask.ID, leased, leased.CurrentAttempt, leased.LeaseToken, byChildID, artPaths,
	)
	if prepErr != nil {
		if ctx.Err() != nil {
			return childExecOutcome{ChildID: leased.ID, PlanTaskID: leased.PlanTaskID, QueueWaitMs: queueWaitMs}
		}
		if cr != nil {
			crJSON, _ := json.Marshal(cr)
			_, _ = e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildEscalated, "workspace_lineage", func(c *domain.ChildTask) {
				c.ConflictReportJSON = string(crJSON)
				c.MASTFailureCode = string(mast.CodeMissingOrStaleArtifact)
				c.ErrorMessage = redact.String(prepErr.Error())
			})
			return childExecOutcome{ChildID: leased.ID, PlanTaskID: leased.PlanTaskID, QueueWaitMs: queueWaitMs}
		}
		_, _ = e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildFailed, "workspace_lineage", func(c *domain.ChildTask) {
			c.MASTFailureCode = string(mast.CodeMissingOrStaleArtifact)
			c.ErrorMessage = redact.String(prepErr.Error())
		})
		return childExecOutcome{ChildID: leased.ID, PlanTaskID: leased.PlanTaskID, QueueWaitMs: queueWaitMs}
	}

	e.pool.UpdateSlotWorkspace(workerID, wsID, wsPath, leased.CurrentAttempt)
	leased.DependencyCandidateBase = candBaseSHA
	leased.DependencyArtifacts = depRefs
	leased.WorkspaceID = wsID
	leased.WorkspacePath = wsPath

	att, err := e.store.CreateChildAttempt(ctx, domain.ChildAttempt{
		ChildTaskID:         leased.ID,
		ParentTaskID:        parentTask.ID,
		AttemptNumber:       leased.CurrentAttempt,
		WorkerID:            workerID,
		WorkerRole:          workerRole,
		ProviderID:          leased.ProviderID,
		AccountID:           leased.AccountID,
		NodeID:              e.cfg.NodeID,
		LeaseToken:          leased.LeaseToken,
		WorkspaceID:         wsID,
		WorkspacePath:       wsPath,
		BaseCommit:          leased.BaselineCommit,
		CandidateBaseCommit: candBaseSHA,
		Status:              "RUNNING",
		QueueWaitMs:         queueWaitMs,
	})
	if err != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		return childExecOutcome{ChildID: leased.ID, PlanTaskID: leased.PlanTaskID, QueueWaitMs: queueWaitMs}
	}

	prov, hasProv := e.providers[leased.ProviderID]
	if !hasProv {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		errMsg := fmt.Sprintf("unknown intelligence provider %q", leased.ProviderID)
		att.Status = "FAILED"
		att.ExitCode = -1
		att.ErrorMessage = errMsg
		_ = e.store.CompleteChildAttemptFenced(ctx, leased.LeaseToken, att)
		_, _ = e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildFailed, string(workerID), func(c *domain.ChildTask) {
			c.ErrorMessage = errMsg
		})
		return childExecOutcome{ChildID: leased.ID, PlanTaskID: leased.PlanTaskID, QueueWaitMs: queueWaitMs}
	}

	ctxPayload, _ := json.Marshal(map[string]any{
		"parent_task_id":            parentTask.ID,
		"child_task_id":             leased.ID,
		"plan_task_id":              leased.PlanTaskID,
		"module":                    leased.Module,
		"worker_role":               workerRole,
		"authorized_scope":          leased.AuthorizedScope,
		"acceptance_criteria":       leased.AcceptanceCriteria,
		"expected_interfaces":       leased.ExpectedInterfaces,
		"dependency_candidate_base": candBaseSHA,
		"dependency_lineage":        depRefs,
		"approved_plan_hash":        leased.ApprovedPlanHash,
	})

	budget := leased.BudgetSeconds
	if budget <= 0 {
		budget = 300
	}
	turnCtx, turnCancel := context.WithTimeout(ctx, time.Duration(budget)*time.Second)
	defer turnCancel()

	turnStart := time.Now()
	memBefore := SampleProcessTreeRSSBytes(os.Getpid())
	turnOut, turnErr := prov.ExecuteTurn(turnCtx, provider.TurnInput{
		TaskID:                parentTask.ID,
		ChildTaskID:           leased.ID,
		PlanTaskID:            leased.PlanTaskID,
		AgentRole:             string(workerID),
		WorkerRole:            string(workerRole),
		Phase:                 "worker_execution",
		ReadOnly:              leased.ExecutionPermissions.ReadOnly,
		RequireContainment:    leased.ExecutionPermissions.RequireContainment,
		SessionID:             fmt.Sprintf("%s-child-%s-att%d", parentTask.ID, leased.ID, leased.CurrentAttempt),
		AccountID:             leased.AccountID,
		NodeID:                e.cfg.NodeID,
		Title:                 leased.Title,
		Description:           parentTask.Description,
		SpecPayload:           parentTask.SpecPayload,
		StructuredContextJSON: string(ctxPayload),
		WorkspacePath:         wsPath,
		BaselineSHA:           leased.BaselineCommit,
		CandidateBaseSHA:      candBaseSHA,
		AuthorizedScope:       leased.AuthorizedScope,
		ReworkFeedback:        leased.ReworkFeedback,
		Round:                 leased.CurrentAttempt,
	})
	turnDurMs := time.Since(turnStart).Milliseconds()
	memAfter := SampleProcessTreeRSSBytes(os.Getpid())
	obsMem = memAfter
	if memBefore > obsMem {
		obsMem = memBefore
	}

	if ctx.Err() != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		return childExecOutcome{
			ChildID:       leased.ID,
			PlanTaskID:    leased.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	if turnErr != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		redErr := redact.String(turnErr.Error())
		att.Status = "FAILED"
		att.ExitCode = -1
		att.ErrorMessage = redErr
		att.DurationMs = turnDurMs
		att.ObservedMemBytes = obsMem
		_ = e.store.CompleteChildAttemptFenced(ctx, leased.LeaseToken, att)

		if errors.Is(turnErr, execsec.ErrSandboxBlocker) ||
			errors.Is(turnErr, provider.ErrProviderContainmentBlocked) ||
			errors.Is(turnErr, execsec.ErrPolicyDenied) {
			code := execsec.ErrPolicyDenied.Error()
			if errors.Is(turnErr, execsec.ErrSandboxBlocker) || errors.Is(turnErr, provider.ErrProviderContainmentBlocked) {
				code = execsec.ErrSandboxBlocker.Error()
			}
			_, _ = e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildFailed, "exec_policy", func(c *domain.ChildTask) {
				c.MASTFailureCode = code
				c.ErrorMessage = redErr
			})
			return childExecOutcome{
				ChildID:       leased.ID,
				PlanTaskID:    leased.PlanTaskID,
				ProviderCalls: 1,
				QueueWaitMs:   queueWaitMs,
				DurationMs:    turnDurMs,
				FatalErr:      turnErr,
			}
		}

		if leased.RetryCount < leased.MaxRetries {
			retrying, rErr := e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildRetrying, string(workerID), func(c *domain.ChildTask) {
				c.RetryCount++
				c.MASTFailureCode = string(mast.CodeVerificationFailure)
				c.ErrorMessage = redErr
			})
			if rErr == nil {
				_, _ = e.store.TransitionChildUnfenced(ctx, retrying.ID, domain.ChildQueued, "control_plane", "requeue after transient worker failure", nil)
			}
		} else {
			_, _ = e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildFailed, string(workerID), func(c *domain.ChildTask) {
				c.MASTFailureCode = string(mast.CodeVerificationFailure)
				c.ErrorMessage = redErr
			})
		}
		return childExecOutcome{
			ChildID:       leased.ID,
			PlanTaskID:    leased.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	if turnOut != nil && !turnOut.ClaimedComplete {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		msg := "child worker did not claim completion"
		att.Status = "FAILED"
		att.ExitCode = -1
		att.ErrorMessage = msg
		att.DurationMs = turnDurMs
		att.ObservedMemBytes = obsMem
		_ = e.store.CompleteChildAttemptFenced(ctx, leased.LeaseToken, att)

		if leased.RetryCount < leased.MaxRetries {
			retrying, rErr := e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildRetrying, string(workerID), func(c *domain.ChildTask) {
				c.RetryCount++
				c.MASTFailureCode = string(mast.CodePrematureCompletion)
				c.ErrorMessage = msg
			})
			if rErr == nil {
				_, _ = e.store.TransitionChildUnfenced(ctx, retrying.ID, domain.ChildQueued, "control_plane", "requeue incomplete child", nil)
			}
		} else {
			_, _ = e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildFailed, "mast", func(c *domain.ChildTask) {
				c.MASTFailureCode = string(mast.CodePrematureCompletion)
				c.ErrorMessage = msg
			})
		}
		return childExecOutcome{
			ChildID:       leased.ID,
			PlanTaskID:    leased.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	verifying, vErr := e.store.TransitionChildFenced(ctx, leased.ID, leased.LeaseToken, domain.ChildVerifying, string(workerID), func(c *domain.ChildTask) {
		c.WorkspaceID = wsID
		c.WorkspacePath = wsPath
		c.DependencyCandidateBase = candBaseSHA
		c.DependencyArtifacts = depRefs
	})
	if vErr != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		return childExecOutcome{
			ChildID:       leased.ID,
			PlanTaskID:    leased.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	ext, mastCode, extErr := e.candMgr.ExtractAndValidateWorkerArtifacts(ctx, verifying, verifying.CurrentAttempt, wsPath, candBaseSHA)
	if extErr != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		redErr := redact.String(extErr.Error())
		att.Status = "FAILED"
		att.ExitCode = -1
		att.ErrorMessage = redErr
		att.DurationMs = turnDurMs
		att.ObservedMemBytes = obsMem
		_ = e.store.CompleteChildAttemptFenced(ctx, verifying.LeaseToken, att)
		_, _ = e.store.TransitionChildFenced(ctx, verifying.ID, verifying.LeaseToken, domain.ChildEscalated, "artifact_validator", func(c *domain.ChildTask) {
			c.MASTFailureCode = string(mastCode)
			c.ErrorMessage = redErr
		})
		return childExecOutcome{
			ChildID:       verifying.ID,
			PlanTaskID:    verifying.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	var remAssumptions []string
	if turnOut != nil && turnOut.StructuredJSON != "" {
		var parsed struct {
			RemainingAssumptions []string `json:"remaining_assumptions,omitempty"`
		}
		if json.Unmarshal([]byte(turnOut.StructuredJSON), &parsed) == nil {
			remAssumptions = parsed.RemainingAssumptions
		}
	}

	contract := domain.WorkerResultContract{
		Version:                 domain.WorkerResultContractVersion,
		ParentTaskID:            parentTask.ID,
		ChildTaskID:             verifying.ID,
		PlanTaskID:              verifying.PlanTaskID,
		AttemptID:               att.ID,
		AttemptNumber:           verifying.CurrentAttempt,
		WorkerID:                workerID,
		WorkerRole:              workerRole,
		ProviderID:              verifying.ProviderID,
		AccountID:               verifying.AccountID,
		WorkspaceID:             wsID,
		OriginalBaseline:        verifying.BaselineCommit,
		DependencyCandidateBase: candBaseSHA,
		DependencyLineage:       depRefs,
		ApprovedPlanHash:        verifying.ApprovedPlanHash,
		LeaseToken:              verifying.LeaseToken,
		ChangedFiles:            ext.ChangedFiles,
		DiffHash:                ext.DiffHash,
		ArtifactPath:            ext.ArtifactPath,
		ArtifactHash:            ext.ArtifactHash,
		ArtifactHashes:          ext.ArtifactHashes,
		ExecutionBackend:        e.primarySandboxBackendName(ctx),
		ObservedMemBytes:        obsMem,
		QueueWaitMs:             queueWaitMs,
		DurationMs:              turnDurMs,
		RemainingAssumptions:    remAssumptions,
		ClaimedComplete:         true,
		CompletedAt:             time.Now().UTC(),
	}
	resBytes, _ := json.Marshal(contract)
	resultJSON := string(resBytes)

	att.Status = "COMPLETED"
	att.ExitCode = 0
	att.DiffHash = ext.DiffHash
	att.ArtifactPath = ext.ArtifactPath
	att.ArtifactHash = ext.ArtifactHash
	att.ChangedFiles = ext.ChangedFiles
	att.ResultJSON = resultJSON
	att.ObservedMemBytes = obsMem
	att.DurationMs = turnDurMs
	if err := e.store.CompleteChildAttemptFenced(ctx, verifying.LeaseToken, att); err != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		return childExecOutcome{
			ChildID:       verifying.ID,
			PlanTaskID:    verifying.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	if _, err := e.store.EnqueueIntegrationItemFenced(ctx, verifying.LeaseToken, domain.IntegrationItem{
		ParentTaskID:        parentTask.ID,
		ChildTaskID:         verifying.ID,
		AttemptID:           att.ID,
		AttemptNumber:       verifying.CurrentAttempt,
		LeaseToken:          verifying.LeaseToken,
		ApprovedPlanHash:    verifying.ApprovedPlanHash,
		CandidateBaseCommit: candBaseSHA,
		ArtifactPath:        ext.ArtifactPath,
		ArtifactHash:        ext.ArtifactHash,
		DiffHash:            ext.DiffHash,
	}); err != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
		return childExecOutcome{
			ChildID:       verifying.ID,
			PlanTaskID:    verifying.PlanTaskID,
			ProviderCalls: 1,
			QueueWaitMs:   queueWaitMs,
			DurationMs:    turnDurMs,
		}
	}

	if _, err := e.store.TransitionChildFenced(ctx, verifying.ID, verifying.LeaseToken, domain.ChildAwaitingIntegration, string(workerID), func(c *domain.ChildTask) {
		c.ArtifactID = ext.ArtifactPath
		c.ArtifactHash = ext.ArtifactHash
		c.DiffHash = ext.DiffHash
		c.ResultJSON = resultJSON
	}); err != nil {
		e.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, wsPath)
	}

	out := childExecOutcome{
		ChildID:       verifying.ID,
		PlanTaskID:    verifying.PlanTaskID,
		ProviderCalls: 1,
		QueueWaitMs:   queueWaitMs,
		DurationMs:    turnDurMs,
	}
	if turnOut != nil && turnOut.InputTokens != nil && turnOut.OutputTokens != nil {
		out.HasTokens = true
		out.InputTokens = *turnOut.InputTokens
		out.OutputTokens = *turnOut.OutputTokens
	}
	return out
}
