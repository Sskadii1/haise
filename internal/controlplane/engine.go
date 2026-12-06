package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// Config configures the deterministic HAISE control plane engine.
type Config struct {
	DataDir                 string
	NodeID                  string
	NodeName                string
	NodeRole                domain.NodeRole
	MaxWorkers              int
	RequestedWorkers        int
	GovernorExplicitZero    bool
	DisableLocalWorkers     bool
	HeartbeatTimeout        time.Duration
	RequireAggregateLimits  bool
	MaxSourceBytes          int64
	MaxArtifactBytes        int64
	SystemResources         SystemResourcesProvider
	ProviderConcurrencyCaps map[string]int
	UnknownQuotaProviders   map[string]bool
	AccountConcurrencyCap   int
	LeaseTTL                time.Duration
	PollInterval            time.Duration
	DefaultQuota            int // max runs per provider/account per day window (0 = unlimited)
}

// Engine is the single authoritative scheduler and lifecycle coordinator for HAISE.
type Engine struct {
	cfg         Config
	store       *store.SQLiteStore
	compute     provider.ComputeProvider
	providers   map[string]provider.IntelligenceProvider
	coordinator *debate.Coordinator
	localNode   domain.NodeInfo

	governor   *ResourceGovernor
	pool       *WorkerPool
	candMgr    *CandidateManager
	integrator *Integrator
	cluster    *ClusterScheduler

	sem    chan struct{}
	wakeCh chan struct{}

	mu            sync.Mutex
	activeCancels map[string]context.CancelFunc
	p3Wakes       map[string]func()
	wg            sync.WaitGroup
}

// NewEngine constructs a deterministic control-plane Engine backed by store and providers.
func NewEngine(cfg Config, st *store.SQLiteStore, compute provider.ComputeProvider, provs []provider.IntelligenceProvider) (*Engine, error) {
	if st == nil || compute == nil {
		return nil, errors.New("store and compute provider are required")
	}
	if cfg.MaxWorkers <= 0 {
		cfg.MaxWorkers = 2
	}
	reqWorkers := cfg.RequestedWorkers
	if !cfg.GovernorExplicitZero && reqWorkers == 0 {
		reqWorkers = cfg.MaxWorkers
	}
	if reqWorkers < 0 {
		reqWorkers = 0
	}
	if reqWorkers > 4 {
		reqWorkers = 4
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 30 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 250 * time.Millisecond
	}
	if cfg.NodeID == "" {
		cfg.NodeID = "node-local"
	}
	if cfg.NodeName == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "local"
		}
		cfg.NodeName = host
	}
	if cfg.NodeRole == "" {
		cfg.NodeRole = domain.NodeRoleControlPlane
	}

	provMap := make(map[string]provider.IntelligenceProvider)
	for _, p := range provs {
		provMap[p.ID()] = p
	}

	sysRes := cfg.SystemResources
	if sysRes == nil {
		sysRes = NewLinuxSystemResourcesProvider(
			filepath.Join(cfg.DataDir, "workspaces"),
			filepath.Join(cfg.DataDir, "candidates"),
			filepath.Join(cfg.DataDir, "artifacts"),
		)
	}
	unknownQuota := cfg.UnknownQuotaProviders
	if unknownQuota == nil {
		unknownQuota = map[string]bool{
			"cli-codex":       true,
			"cli-antigravity": true,
			"cli-copilot":     true,
		}
	}

	candMgr := NewCandidateManager(cfg.DataDir)
	pool := NewWorkerPool(cfg.NodeID)
	gov := NewResourceGovernor(GovernorConfig{
		RequestedConcurrency:    reqWorkers,
		Sys:                     sysRes,
		Store:                   st,
		DefaultQuota:            cfg.DefaultQuota,
		ProviderConcurrencyCaps: cfg.ProviderConcurrencyCaps,
		UnknownQuotaProviders:   unknownQuota,
		AccountConcurrencyCap:   cfg.AccountConcurrencyCap,
	})
	integrator := NewIntegrator(st, compute, candMgr)

	e := &Engine{
		cfg:           cfg,
		store:         st,
		compute:       compute,
		providers:     provMap,
		coordinator:   debate.NewCoordinator(st, compute, provMap, cfg.NodeID, provider.ReadSelfRSSBytes),
		governor:      gov,
		pool:          pool,
		candMgr:       candMgr,
		integrator:    integrator,
		sem:           make(chan struct{}, cfg.MaxWorkers),
		wakeCh:        make(chan struct{}, 16),
		activeCancels: make(map[string]context.CancelFunc),
		p3Wakes:       make(map[string]func()),
		localNode: domain.NodeInfo{
			ID:   cfg.NodeID,
			Name: cfg.NodeName,
			Role: cfg.NodeRole,
		},
	}

	localCap := reqWorkers
	if cfg.DisableLocalWorkers {
		localCap = 0
	}
	e.cluster = NewClusterScheduler(st, candMgr, cfg, localCap, e.Wake, e.wakeP3Parent)

	_ = os.MkdirAll(filepath.Join(cfg.DataDir, "artifacts"), 0o755)
	return e, nil
}

// Start registers the local node, recovers any interrupted in-flight tasks from previous runs,
// and starts the bounded scheduling loop until ctx is cancelled.
func (e *Engine) Start(ctx context.Context) error {
	hw, _ := e.compute.DiscoverHardware(ctx)
	caps := map[string]string{
		"os":        "linux",
		"providers": strings.Join(e.ProviderIDs(), ","),
	}
	if hw != nil {
		caps["cpu_cores"] = fmt.Sprintf("%d", hw.CPUCores)
		caps["ram_mb"] = fmt.Sprintf("%d", hw.TotalRAMBytes/(1024*1024))
		if hw.GPUName != "" {
			caps["gpu"] = hw.GPUName
		}
	}
	regNode, err := e.store.RegisterNode(ctx, domain.NodeInfo{
		ID:           e.cfg.NodeID,
		Name:         e.cfg.NodeName,
		Role:         e.cfg.NodeRole,
		Capabilities: caps,
		Status:       "online",
	}, "local-control-plane-token")
	if err == nil {
		e.localNode = regNode
	}

	if _, err := e.store.RecoverInFlightTasks(ctx, e.cfg.NodeID); err != nil {
		return fmt.Errorf("recover in-flight tasks: %w", err)
	}

	e.wg.Add(1)
	go e.loop(ctx)
	return nil
}

// Stop waits for all running worker goroutines to exit after ctx cancellation.
func (e *Engine) Stop() {
	e.wg.Wait()
}

// Wake signals the scheduler to check submitted/ready tasks immediately.
func (e *Engine) Wake() {
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

func (e *Engine) ProviderIDs() []string {
	ids := make([]string, 0, len(e.providers))
	for id := range e.providers {
		ids = append(ids, id)
	}
	return ids
}

func (e *Engine) Providers() []provider.IntelligenceProvider {
	out := make([]provider.IntelligenceProvider, 0, len(e.providers))
	for _, p := range e.providers {
		out = append(out, p)
	}
	return out
}

func (e *Engine) Store() *store.SQLiteStore {
	return e.store
}

func (e *Engine) Compute() provider.ComputeProvider {
	return e.compute
}

// Cluster returns the distributed cluster scheduler attached to this control-plane Engine.
func (e *Engine) Cluster() *ClusterScheduler {
	return e.cluster
}

func (e *Engine) registerP3Wake(parentTaskID string, fn func()) {
	e.mu.Lock()
	e.p3Wakes[parentTaskID] = fn
	e.mu.Unlock()
}

func (e *Engine) unregisterP3Wake(parentTaskID string) {
	e.mu.Lock()
	delete(e.p3Wakes, parentTaskID)
	e.mu.Unlock()
}

func (e *Engine) wakeP3Parent(parentTaskID string) {
	e.mu.Lock()
	fn := e.p3Wakes[parentTaskID]
	e.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (e *Engine) loop(ctx context.Context) {
	defer e.wg.Done()
	ticker := time.NewTicker(e.cfg.PollInterval)
	defer ticker.Stop()

	e.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wakeCh:
			e.tick(ctx)
		case <-ticker.C:
			e.tick(ctx)
		}
	}
}

func (e *Engine) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if e.cluster != nil {
		_ = e.cluster.SweepLiveness(ctx)
	}
	e.validateSubmitted(ctx)
	e.dispatchReady(ctx)
}

func (e *Engine) validateSubmitted(ctx context.Context) {
	tasks, err := e.store.ListTasks(ctx, string(domain.StateSubmitted), "", 20)
	if err != nil {
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		_, err := e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateValidating, "control_plane", "begin validation", nil)
		if err != nil {
			continue
		}
		proj, err := e.store.GetProject(ctx, task.ProjectID)
		if err != nil {
			_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "control_plane", "project missing", func(t *domain.Task) {
				t.ErrorMessage = err.Error()
			})
			continue
		}

		assess := mast.ValidateSpecification(proj, task)
		if assess.Halted {
			_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "mast", assess.Message, func(t *domain.Task) {
				t.MASTFailureCode = string(assess.Code)
				t.ErrorMessage = assess.Message
			})
			continue
		}

		verifyCmd := strings.TrimSpace(task.VerifyCommand)
		if verifyCmd == "" {
			verifyCmd = strings.TrimSpace(proj.VerifyCommand)
		}
		if verifyCmd != "" {
			if _, _, err := execsec.ParseLegacyVerificationCommand(verifyCmd); err != nil {
				payload, _ := json.Marshal(map[string]any{
					"reason":  redact.String(err.Error()),
					"backend": "policy_denied",
				})
				_, _ = e.store.AppendEvent(ctx, domain.Event{
					TaskID:      task.ID,
					ProjectID:   task.ProjectID,
					Type:        "execution.policy_denied",
					Actor:       "exec_policy",
					PayloadJSON: string(payload),
				})
				_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "policy", "execution policy denied", func(t *domain.Task) {
					t.MASTFailureCode = execsec.ErrPolicyDenied.Error()
					t.ErrorMessage = redact.String(err.Error())
				})
				continue
			}
		}

		baseline, err := provider.ResolveBaselineCommit(ctx, proj.RepoPath)
		if err != nil {
			_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "control_plane", "baseline resolution failed", func(t *domain.Task) {
				t.MASTFailureCode = string(mast.CodeSpecViolation)
				t.ErrorMessage = err.Error()
			})
			continue
		}

		if _, ok := e.providers[task.ProviderID]; !ok {
			_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "control_plane", "unknown provider", func(t *domain.Task) {
				t.ErrorMessage = fmt.Sprintf("unknown provider %q", task.ProviderID)
			})
			continue
		}
		if task.Complexity.UsesDualSublead() {
			subA, subB := debate.ResolveSubleadProviderIDs(task)
			if _, ok := e.providers[subA]; !ok {
				_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "control_plane", "unknown sublead_a provider", func(t *domain.Task) {
					t.ErrorMessage = fmt.Sprintf("unknown sublead_a provider %q", subA)
				})
				continue
			}
			if _, ok := e.providers[subB]; !ok {
				_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateFailed, "control_plane", "unknown sublead_b provider", func(t *domain.Task) {
					t.ErrorMessage = fmt.Sprintf("unknown sublead_b provider %q", subB)
				})
				continue
			}
		}

		_, _ = e.store.TransitionTaskUnfenced(ctx, task.ID, domain.StateQueued, "control_plane", "validated and queued", func(t *domain.Task) {
			t.BaselineCommit = baseline
		})
		tl, pl, lErr := e.store.GetLedgers(ctx, task.ID)
		if lErr == nil {
			tl.BaselineSHA = baseline
			tl.KnownFacts = append(tl.KnownFacts, "Baseline commit: "+baseline)
			pl.CurrentStep = string(domain.StateQueued)
			pl.NextAction = "await_worker_lease"
			_ = e.store.UpsertLedgers(ctx, tl, pl)
		}
	}
}

func (e *Engine) dispatchReady(ctx context.Context) {
	avail := cap(e.sem) - len(e.sem)
	if avail <= 0 {
		return
	}
	ready, err := e.store.ListReadyTasks(ctx, avail)
	if err != nil {
		return
	}
	for _, task := range ready {
		select {
		case e.sem <- struct{}{}:
		default:
			return
		}

		nextState := domain.StateExecuting
		if task.Complexity.UsesDualSublead() {
			nextState = domain.StateAnalyzing
		}
		ownerID := fmt.Sprintf("%s:%s", e.cfg.NodeID, task.ID)
		leased, err := e.store.AcquireTaskLease(ctx, task.ID, ownerID, e.cfg.LeaseTTL, nextState)
		if err != nil {
			<-e.sem
			continue
		}

		if e.cfg.DefaultQuota > 0 {
			window := time.Now().UTC().Format("2006-01-02")
			if qErr := e.store.CheckAndReserveQuota(ctx, leased.ProviderID, "default", window, 1, e.cfg.DefaultQuota); qErr != nil {
				_, _ = e.store.TransitionTaskFenced(ctx, leased.ID, leased.LeaseToken, domain.StateEscalated, "quota", func(t *domain.Task) {
					t.ErrorMessage = qErr.Error()
				})
				<-e.sem
				continue
			}
		}

		taskCtx, cancel := context.WithCancel(ctx)
		e.mu.Lock()
		e.activeCancels[leased.ID] = cancel
		e.mu.Unlock()

		e.wg.Add(1)
		go func(t domain.Task) {
			defer func() {
				cancel()
				e.mu.Lock()
				delete(e.activeCancels, t.ID)
				e.mu.Unlock()
				<-e.sem
				e.wg.Done()
				e.Wake()
			}()
			e.runWorkerTask(taskCtx, t)
		}(leased)
	}
}

func (e *Engine) runWorkerTask(ctx context.Context, task domain.Task) {
	proj, err := e.store.GetProject(ctx, task.ProjectID)
	if err != nil {
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "worker", func(t *domain.Task) {
			t.ErrorMessage = err.Error()
		})
		return
	}

	if err := policy.AuthorizeTaskExecution(proj, task, e.localNode); err != nil {
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "policy", func(t *domain.Task) {
			t.ErrorMessage = err.Error()
		})
		return
	}

	// Renew lease periodically while active; capture immutable lease identifiers by value.
	hbStop := make(chan struct{})
	defer close(hbStop)
	go func(taskID string, leaseToken int64) {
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
				if err := e.store.RenewTaskLease(ctx, taskID, leaseToken, e.cfg.LeaseTTL); errors.Is(err, store.ErrStaleLease) {
					return
				}
			}
		}
	}(task.ID, task.LeaseToken)

	tl, pl, err := e.store.GetLedgers(ctx, task.ID)
	if err != nil {
		tl = domain.TaskLedger{TaskID: task.ID, BaselineSHA: task.BaselineCommit}
		pl = domain.ProgressLedger{TaskID: task.ID}
	}

	if task.State == domain.StateAnalyzing {
		var synthPlan *debate.SynthesizedEngineeringPlan
		var planAttempt int
		task, synthPlan, planAttempt, err = e.runComplexAnalysisPhase(ctx, proj, task, &tl, &pl)
		if err != nil {
			if errors.Is(err, execsec.ErrSandboxBlocker) && !errors.Is(err, store.ErrStaleLease) && !domain.IsTerminal(task.State) {
				_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "sandbox", func(t *domain.Task) {
					t.MASTFailureCode = execsec.ErrSandboxBlocker.Error()
					t.ErrorMessage = redact.String(err.Error())
				})
				return
			}
			if ctx.Err() == nil && !errors.Is(err, store.ErrStaleLease) && !domain.IsTerminal(task.State) {
				e.handleExecutionFailure(ctx, task, &tl, &pl, "complex_analysis", redact.String(err.Error()), "")
			}
			return
		}
		if task.Complexity.UsesDualSublead() && synthPlan != nil && len(synthPlan.ImplementationTasks) > 0 {
			e.executeP3Workflow(ctx, proj, task, synthPlan, planAttempt, &tl, &pl)
			return
		}
	} else if task.Complexity == domain.ComplexityTrivial {
		attempt := task.ReworkCount + task.RetryCount + 1
		_, _ = e.coordinator.Run(ctx, proj, task, attempt)
	}

	ws, err := e.compute.CreateWorkspace(ctx, provider.WorkspaceSpec{
		TaskID:      task.ID,
		LeaseToken:  task.LeaseToken,
		RepoPath:    proj.RepoPath,
		BaselineSHA: task.BaselineCommit,
	})
	if err != nil {
		e.handleExecutionFailure(ctx, task, &tl, &pl, "create_workspace", err.Error(), "")
		return
	}

	_, _ = e.store.SaveCheckpoint(ctx, domain.Checkpoint{
		TaskID:      task.ID,
		State:       task.State,
		Step:        "workspace_ready",
		BaselineSHA: task.BaselineCommit,
		Workspace:   ws.Path,
	})

	prov := e.providers[task.ProviderID]
	turnCtx, turnCancel := context.WithTimeout(ctx, time.Duration(task.BudgetSeconds)*time.Second)
	defer turnCancel()

	turnOut, err := prov.ExecuteTurn(turnCtx, provider.TurnInput{
		TaskID:         task.ID,
		AgentRole:      string(domain.RoleWorker1),
		Phase:          "worker_execution",
		ReadOnly:       false,
		SessionID:      fmt.Sprintf("%s-att%d-worker", task.ID, task.ReworkCount+task.RetryCount+1),
		NodeID:         e.cfg.NodeID,
		Title:          task.Title,
		Description:    task.Description,
		SpecPayload:    task.SpecPayload,
		WorkspacePath:  ws.Path,
		BaselineSHA:    task.BaselineCommit,
		ReworkFeedback: tl.ReworkFeedback,
		Round:          task.ReworkCount + task.RetryCount + 1,
	})
	if ctx.Err() != nil {
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
		return
	}
	if err != nil {
		e.handleExecutionFailure(ctx, task, &tl, &pl, "execute_turn", redact.String(err.Error()), "")
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
		return
	}

	task, err = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateVerifying, "worker", func(t *domain.Task) {
		t.WorkspacePath = ws.Path
	})
	if err != nil {
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
		return
	}

	diffText, headSHA, diffHash, err := e.compute.DiffWorkspace(ctx, ws)
	if err != nil {
		e.handleExecutionFailure(ctx, task, &tl, &pl, "diff_workspace", err.Error(), "")
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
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
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
			return
		}

		res, runErr := e.compute.RunSandboxed(ctx, execsec.ExecutionRequest{
			Version:           execsec.ContractVersion,
			OperationID:       op,
			Args:              opArgs,
			WorkDir:           ws.Path,
			WorkspaceRoot:     ws.Path,
			TrustClass:        execsec.TrustUntrustedRepo,
			NetworkPolicy:     execsec.NetworkNone,
			ReadOnlyWorkspace: true,
			Timeout:           time.Duration(task.BudgetSeconds) * time.Second,
			AllowNonZero:      true,
		})
		if ctx.Err() != nil {
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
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
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
			return
		}
		if runErr != nil && !errors.Is(runErr, execsec.ErrExecTimeout) && (res == nil || res.ExitCode == -1) {
			e.handleExecutionFailure(ctx, task, &tl, &pl, "verify", redact.String(runErr.Error()), diffHash)
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
			return
		}
		if res == nil {
			e.handleExecutionFailure(ctx, task, &tl, &pl, "verify", "empty sandbox result", diffHash)
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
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
			StdoutExcerpt:    redact.String(turnOut.Summary),
			DurationMs:       turnOut.DurationMs,
			Verified:         true,
		}
	}

	if _, err := e.store.SaveEvidenceFenced(ctx, task.LeaseToken, ev); err != nil {
		return
	}

	mastCheck := mast.CheckCompletionEvidence(verifyCmd, []domain.EvidenceRecord{ev}, turnOut.ClaimedComplete)
	if mastCheck.Code != mast.CodeNone {
		sig := mast.ComputeAttemptSignature(verifyCmd, ev.ExitCode, ev.StderrExcerpt, diffHash)
		loopCheck := mast.RecordAndCheckLoop(&pl, task, sig, 2)
		_ = e.store.UpsertLedgers(ctx, tl, pl)
		if loopCheck.Halted {
			_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "mast", func(t *domain.Task) {
				t.MASTFailureCode = string(loopCheck.Code)
				t.ErrorMessage = loopCheck.Message
			})
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
			return
		}
		if task.RetryCount < task.MaxRetries {
			retrying, rErr := e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateRetrying, "worker", func(t *domain.Task) {
				t.RetryCount++
				t.MASTFailureCode = string(mastCheck.Code)
				t.ErrorMessage = mastCheck.Message
			})
			if rErr == nil {
				_, _ = e.store.TransitionTaskFenced(ctx, retrying.ID, retrying.LeaseToken, domain.StateQueued, "worker", nil)
			}
			_ = e.compute.CleanupWorkspace(context.Background(), ws)
			return
		}
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "mast", func(t *domain.Task) {
			t.MASTFailureCode = string(mastCheck.Code)
			t.ErrorMessage = mastCheck.Message
		})
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
		return
	}

	task, err = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateReviewing, "worker", nil)
	if err != nil {
		return
	}

	// Shadow-mode supervisor record (deterministic baseline in P1/P2).
	shadowRec := "approve"
	snap := CaptureResourceSnapshot()
	shadowPayload, _ := json.Marshal(map[string]any{
		"mode":           "shadow_deterministic",
		"recommendation": shadowRec,
		"artifact_hash":  diffHash,
		"rss_mb":         snap.ProcessRSSMB,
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
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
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
	}, tl, pl)
	if err != nil {
		return
	}
	if !gate.RequireApproval {
		_ = e.compute.CleanupWorkspace(context.Background(), ws)
	}
}

func (e *Engine) runComplexAnalysisPhase(ctx context.Context, proj domain.Project, task domain.Task, tl *domain.TaskLedger, pl *domain.ProgressLedger) (domain.Task, *debate.SynthesizedEngineeringPlan, int, error) {
	if task.SynthesizedPlanHash != "" {
		if planAttempt, planJSON, gErr := e.store.GetValidatedSynthesizedPlanByHash(ctx, task.ID, task.SynthesizedPlanHash); gErr == nil {
			var cachedPlan debate.SynthesizedEngineeringPlan
			if json.Unmarshal([]byte(planJSON), &cachedPlan) == nil && len(cachedPlan.ImplementationTasks) > 0 {
				if cachedPlan.PlanSHA256 == "" {
					cachedPlan.PlanSHA256 = task.SynthesizedPlanHash
				}
				if task.State == domain.StateAnalyzing {
					planTask, pErr := e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StatePlanning, "control_plane", nil)
					if pErr != nil {
						return task, nil, planAttempt, pErr
					}
					task = planTask
				}
				pl.CurrentStep = string(domain.StatePlanning)
				pl.NextAction = "execute_worker"
				_ = e.store.UpsertLedgers(ctx, *tl, *pl)
				_, _ = e.store.SaveCheckpoint(ctx, domain.Checkpoint{
					TaskID:      task.ID,
					State:       domain.StatePlanning,
					Step:        "execution_plan_ready",
					BaselineSHA: task.BaselineCommit,
				})
				nextTask, err := e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateExecuting, "control_plane", nil)
				if err != nil {
					return task, nil, planAttempt, err
				}
				return nextTask, &cachedPlan, planAttempt, nil
			}
		}
	}

	attempt := task.ReworkCount + task.RetryCount + 1
	res, err := e.coordinator.Run(ctx, proj, task, attempt)
	if refreshed, gErr := e.store.GetTask(ctx, task.ID); gErr == nil {
		task = refreshed
	}
	if err != nil {
		return task, nil, attempt, err
	}

	if res.Decision.Escalate {
		esc, escErr := e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "debate", func(t *domain.Task) {
			t.MASTFailureCode = res.Decision.Outcome
			t.ErrorMessage = res.Decision.Reason
		})
		if escErr == nil {
			task = esc
		}
		return task, nil, attempt, errors.New(res.Decision.Reason)
	}

	if res.Decision.SynthesizedPlan != nil {
		for _, step := range res.Decision.SynthesizedPlan.ImplementationTasks {
			tl.PlanSteps = append(tl.PlanSteps, fmt.Sprintf("%s: %s", step.ID, step.Title))
		}
		tl.KnownFacts = append(tl.KnownFacts, fmt.Sprintf("Synthesized plan %s (sha256=%s, supported=%d)",
			res.Decision.SynthesizedPlan.PlanID, res.Decision.SynthesizedPlan.PlanSHA256, res.Decision.SupportedClaimCount))
	}
	pl.CurrentStep = string(domain.StatePlanning)
	pl.NextAction = "execute_worker"
	_ = e.store.UpsertLedgers(ctx, *tl, *pl)
	_, _ = e.store.SaveCheckpoint(ctx, domain.Checkpoint{
		TaskID:      task.ID,
		State:       domain.StatePlanning,
		Step:        "execution_plan_ready",
		BaselineSHA: task.BaselineCommit,
	})

	nextTask, err := e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateExecuting, "control_plane", nil)
	if err != nil {
		return task, nil, attempt, err
	}
	return nextTask, res.Decision.SynthesizedPlan, attempt, nil
}

func (e *Engine) handleExecutionFailure(ctx context.Context, task domain.Task, tl *domain.TaskLedger, pl *domain.ProgressLedger, step, errMsg, diffHash string) {
	sig := mast.ComputeAttemptSignature(step, 1, errMsg, diffHash)
	loopCheck := mast.RecordAndCheckLoop(pl, task, sig, 2)
	_ = e.store.UpsertLedgers(ctx, *tl, *pl)
	if loopCheck.Halted {
		_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateEscalated, "mast", func(t *domain.Task) {
			t.MASTFailureCode = string(loopCheck.Code)
			t.ErrorMessage = loopCheck.Message + ": " + errMsg
		})
		return
	}
	if task.RetryCount < task.MaxRetries {
		retrying, rErr := e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateRetrying, "worker", func(t *domain.Task) {
			t.RetryCount++
			t.ErrorMessage = errMsg
		})
		if rErr == nil {
			_, _ = e.store.TransitionTaskFenced(ctx, retrying.ID, retrying.LeaseToken, domain.StateQueued, "worker", nil)
		}
		return
	}
	_, _ = e.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateFailed, "worker", func(t *domain.Task) {
		t.ErrorMessage = errMsg
	})
}

func (e *Engine) savePatchArtifact(taskID string, leaseToken int64, diffText string) error {
	path := filepath.Join(e.cfg.DataDir, "artifacts", fmt.Sprintf("%s-lease%d.patch", taskID, leaseToken))
	return os.WriteFile(path, []byte(diffText), 0o644)
}

// GetTaskDiff returns the latest diff text captured for taskID (live worktree or persisted patch artifact).
func (e *Engine) GetTaskDiff(ctx context.Context, taskID string) (string, error) {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	if task.WorkspacePath != "" {
		if _, err := os.Stat(task.WorkspacePath); err == nil {
			diffText, _, _, err := e.compute.DiffWorkspace(ctx, &provider.Workspace{
				TaskID:      task.ID,
				LeaseToken:  task.LeaseToken,
				Path:        task.WorkspacePath,
				BaselineSHA: task.BaselineCommit,
			})
			if err == nil {
				return diffText, nil
			}
		}
	}
	pattern := filepath.Join(e.cfg.DataDir, "artifacts", task.ID+"-lease*.patch")
	matches, _ := filepath.Glob(pattern)
	if len(matches) == 0 {
		return "", nil
	}
	data, err := os.ReadFile(matches[len(matches)-1])
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ApproveTask passes the mandatory human approval gate bound to the task's current baseline & artifact hash.
func (e *Engine) ApproveTask(ctx context.Context, taskID, actor, reason string) (domain.Task, error) {
	return e.ApproveTaskBound(ctx, taskID, "", "", actor, reason)
}

// ApproveTaskBound passes the mandatory human approval gate while enforcing commit & artifact bindings.
func (e *Engine) ApproveTaskBound(ctx context.Context, taskID, expectedCommitSHA, expectedArtifactHash, actor, reason string) (domain.Task, error) {
	if actor == "" {
		actor = "human_operator"
	}
	updated, err := e.store.ApproveTaskBound(ctx, taskID, expectedCommitSHA, expectedArtifactHash, actor, reason)
	if err != nil {
		return domain.Task{}, err
	}
	e.cleanupTaskWorkspace(ctx, updated)
	return updated, nil
}

// RejectTask rejects an awaiting task and moves it to FAILED.
func (e *Engine) RejectTask(ctx context.Context, taskID, actor, reason string) (domain.Task, error) {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if task.State != domain.StateAwaitingApproval {
		return domain.Task{}, fmt.Errorf("task %s is in state %s, expected AWAITING_APPROVAL", taskID, task.State)
	}
	if actor == "" {
		actor = "human_operator"
	}
	_, _ = e.store.ResolveApproval(ctx, taskID, domain.ApprovalRejected, actor, reason)
	updated, err := e.store.TransitionTaskUnfenced(ctx, taskID, domain.StateFailed, actor, reason, func(t *domain.Task) {
		t.ErrorMessage = "rejected by operator: " + reason
	})
	if err != nil {
		return domain.Task{}, err
	}
	e.cleanupTaskWorkspace(ctx, updated)
	return updated, nil
}

// RequestRework sends a task back to the queue with bounded rework cycle enforcement.
func (e *Engine) RequestRework(ctx context.Context, taskID, actor, reason string) (domain.Task, error) {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if actor == "" {
		actor = "human_operator"
	}
	if task.State == domain.StateAwaitingApproval {
		_, _ = e.store.ResolveApproval(ctx, taskID, domain.ApprovalReworkRequested, actor, reason)
	}
	if task.ReworkCount >= task.MaxReworkCycles {
		esc, err := e.store.TransitionTaskUnfenced(ctx, taskID, domain.StateEscalated, actor, "rework limit reached", func(t *domain.Task) {
			t.MASTFailureCode = string(mast.CodeStepRepetition)
			t.ErrorMessage = fmt.Sprintf("rework_count=%d reached max_rework_cycles=%d", t.ReworkCount, t.MaxReworkCycles)
		})
		if err == nil {
			e.cleanupTaskWorkspace(ctx, esc)
		}
		return esc, err
	}

	tl, pl, lErr := e.store.GetLedgers(ctx, taskID)
	if lErr == nil {
		tl.ReworkFeedback = append(tl.ReworkFeedback, reason)
		pl.CurrentStep = string(domain.StateReworkRequested)
		pl.NextAction = "requeue_for_rework"
		_ = e.store.UpsertLedgers(ctx, tl, pl)
	}

	_, err = e.store.TransitionTaskUnfenced(ctx, taskID, domain.StateReworkRequested, actor, reason, func(t *domain.Task) {
		t.ReworkCount++
		t.SynthesizedPlanHash = ""
	})
	if err != nil {
		return domain.Task{}, err
	}
	e.cleanupTaskWorkspace(ctx, task)
	updated, err := e.store.TransitionTaskUnfenced(ctx, taskID, domain.StateQueued, actor, "requeued after rework request", nil)
	if err == nil {
		e.Wake()
	}
	return updated, err
}

// PauseTask pauses a queued or active task cleanly and cancels active worker execution.
func (e *Engine) PauseTask(ctx context.Context, taskID, actor, reason string) (domain.Task, error) {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	e.cancelActive(taskID)
	prev := task.State
	paused, err := e.store.TransitionTaskUnfenced(ctx, taskID, domain.StatePaused, actor, reason, func(t *domain.Task) {
		t.PrePauseState = prev
	})
	if err == nil {
		_ = e.store.ResetParentInFlightChildren(ctx, taskID)
	}
	return paused, err
}

// ResumeTask unpauses a paused task back to QUEUED (or AWAITING_APPROVAL if paused there).
func (e *Engine) ResumeTask(ctx context.Context, taskID, actor string) (domain.Task, error) {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if task.State != domain.StatePaused {
		return domain.Task{}, fmt.Errorf("task %s is not PAUSED (state=%s)", taskID, task.State)
	}
	_ = e.store.ResetParentInFlightChildren(ctx, taskID)
	target := domain.StateQueued
	if task.PrePauseState == domain.StateAwaitingApproval {
		target = domain.StateAwaitingApproval
	}
	updated, err := e.store.TransitionTaskUnfenced(ctx, taskID, target, actor, "resumed by operator", func(t *domain.Task) {
		t.PrePauseState = ""
	})
	if err == nil {
		e.Wake()
	}
	return updated, err
}

// CancelTask cancels an active or queued task and cleans up its workspace and child processes.
func (e *Engine) CancelTask(ctx context.Context, taskID, actor, reason string) (domain.Task, error) {
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if domain.IsTerminal(task.State) {
		return task, nil
	}
	if _, err := e.store.TransitionTaskUnfenced(ctx, taskID, domain.StateCancelling, actor, reason, nil); err != nil {
		return domain.Task{}, err
	}
	e.cancelActive(taskID)
	e.cancelParentChildren(ctx, taskID, actor, reason)
	cancelled, err := e.store.TransitionTaskUnfenced(ctx, taskID, domain.StateCancelled, actor, reason, nil)
	if err == nil {
		e.cleanupTaskWorkspace(ctx, task)
	}
	return cancelled, err
}

func (e *Engine) cancelActive(taskID string) {
	e.mu.Lock()
	cancel, ok := e.activeCancels[taskID]
	e.mu.Unlock()
	if ok {
		cancel()
	}
}

func (e *Engine) cleanupTaskWorkspace(ctx context.Context, task domain.Task) {
	if task.WorkspacePath != "" {
		proj, err := e.store.GetProject(ctx, task.ProjectID)
		repoPath := ""
		if err == nil {
			repoPath = proj.RepoPath
		}
		_ = e.compute.CleanupWorkspace(ctx, &provider.Workspace{
			TaskID:   task.ID,
			RepoPath: repoPath,
			Path:     task.WorkspacePath,
		})
	}
	e.cleanupParentP3Artifacts(task.ID)
}
