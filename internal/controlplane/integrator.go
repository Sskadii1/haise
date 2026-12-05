package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/debate"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/store"
)

// Integrator serializes candidate integration, provenance checks, conflict detection,
// rollback, approval invalidation, and independent sandboxed verification per parent task.
type Integrator struct {
	store   *store.SQLiteStore
	compute provider.ComputeProvider
	candMgr *CandidateManager
}

// NewIntegrator builds a serialized candidate Integrator.
func NewIntegrator(st *store.SQLiteStore, compute provider.ComputeProvider, candMgr *CandidateManager) *Integrator {
	return &Integrator{
		store:   st,
		compute: compute,
		candMgr: candMgr,
	}
}

// EnsureCheckpoint returns or initializes the durable IntegrationCheckpoint and candidate repo for (parentTask, parentAttempt).
func (ig *Integrator) EnsureCheckpoint(ctx context.Context, proj domain.Project, parentTask domain.Task, parentAttempt int) (*domain.IntegrationCheckpoint, error) {
	cp, err := ig.store.GetIntegrationCheckpoint(ctx, parentTask.ID, parentAttempt)
	if err == nil && cp != nil {
		candRepo, repoErr := ig.candMgr.EnsureCandidateRepo(ctx, proj.RepoPath, parentTask.ID, parentTask.BaselineCommit)
		if repoErr != nil {
			return nil, repoErr
		}
		lk := ig.candMgr.parentMutex(parentTask.ID)
		lk.Lock()
		_ = resetCandidateClean(ctx, candRepo, cp.CandidateCommit)
		lk.Unlock()
		return cp, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	candRepo, err := ig.candMgr.EnsureCandidateRepo(ctx, proj.RepoPath, parentTask.ID, parentTask.BaselineCommit)
	if err != nil {
		return nil, err
	}
	newCP := domain.IntegrationCheckpoint{
		ParentTaskID:          parentTask.ID,
		ParentAttempt:         parentAttempt,
		BaselineCommit:        parentTask.BaselineCommit,
		CandidateCommit:       parentTask.BaselineCommit,
		CandidateWorkspace:    candRepo,
		IntegratedChildIDs:    []string{},
		IntegratedArtifactMap: make(map[string]string),
	}
	if err := ig.store.UpsertIntegrationCheckpoint(ctx, newCP); err != nil {
		return nil, err
	}
	return &newCP, nil
}

// ProcessQueue drains all ready QUEUED integration items for parentTask in deterministic dependency/FIFO order.
func (ig *Integrator) ProcessQueue(
	ctx context.Context,
	proj domain.Project,
	parentTask domain.Task,
	parentAttempt int,
	plan *debate.SynthesizedEngineeringPlan,
	children []domain.ChildTask,
) (progressed bool, integrationDurMs int64, verifyDurMs int64, fatalErr error) {
	cp, err := ig.EnsureCheckpoint(ctx, proj, parentTask, parentAttempt)
	if err != nil {
		return false, 0, 0, err
	}

	childrenByID := make(map[string]domain.ChildTask, len(children))
	for _, c := range children {
		childrenByID[c.ID] = c
	}

	for {
		if ctx.Err() != nil {
			return progressed, integrationDurMs, verifyDurMs, ctx.Err()
		}
		item, err := ig.store.ClaimNextIntegrationItem(ctx, parentTask.ID)
		if err != nil {
			return progressed, integrationDurMs, verifyDurMs, err
		}
		if item == nil {
			return progressed, integrationDurMs, verifyDurMs, nil
		}
		progressed = true
		iDur, vDur, stepErr := ig.integrateItem(ctx, proj, parentTask, parentAttempt, plan, cp, item, childrenByID)
		integrationDurMs += iDur
		verifyDurMs += vDur
		if stepErr != nil {
			return progressed, integrationDurMs, verifyDurMs, stepErr
		}
	}
}

func (ig *Integrator) integrateItem(
	ctx context.Context,
	proj domain.Project,
	parentTask domain.Task,
	parentAttempt int,
	plan *debate.SynthesizedEngineeringPlan,
	cp *domain.IntegrationCheckpoint,
	item *domain.IntegrationItem,
	childrenByID map[string]domain.ChildTask,
) (iDurMs int64, vDurMs int64, err error) {
	intStart := time.Now()
	defer func() {
		iDurMs += time.Since(intStart).Milliseconds() - vDurMs
		if iDurMs < 0 {
			iDurMs = 0
		}
	}()

	// 1. Validate active parent and child leases before modifying candidate.
	currParent, pErr := ig.store.GetTask(ctx, parentTask.ID)
	if pErr != nil || currParent.LeaseToken != parentTask.LeaseToken || domain.IsTerminal(currParent.State) {
		item.State = domain.IntegrationRejectedStale
		_ = ig.store.UpdateIntegrationItemFenced(ctx, 0, *item)
		return 0, 0, store.ErrStaleLease
	}

	child, cErr := ig.store.GetChildTask(ctx, item.ChildTaskID)
	if cErr != nil {
		item.State = domain.IntegrationRejectedStale
		_ = ig.store.UpdateIntegrationItemFenced(ctx, 0, *item)
		return 0, 0, cErr
	}
	if child.LeaseToken != item.LeaseToken || domain.IsChildTerminal(child.State) {
		item.State = domain.IntegrationRejectedStale
		_ = ig.store.UpdateIntegrationItemFenced(ctx, 0, *item)
		return 0, 0, nil
	}

	if plan != nil && item.ApprovedPlanHash != "" && item.ApprovedPlanHash != plan.PlanSHA256 {
		item.State = domain.IntegrationRejectedStale
		_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
		_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildFailed, "integrator", func(c *domain.ChildTask) {
			c.MASTFailureCode = string(mast.CodeMissingOrStaleArtifact)
			c.ErrorMessage = "plan hash mismatch during integration"
		})
		return 0, 0, nil
	}

	child, cErr = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildIntegrating, "integrator", nil)
	if cErr != nil {
		if errors.Is(cErr, store.ErrStaleLease) {
			item.State = domain.IntegrationRejectedStale
			_ = ig.store.UpdateIntegrationItemFenced(ctx, 0, *item)
			return 0, 0, nil
		}
		return 0, 0, cErr
	}
	childrenByID[child.ID] = child

	// 2. Read & cryptographically verify immutable patch artifact integrity.
	patchBytes, artErr := readAndVerifyRegularFile(item.ArtifactPath, item.ArtifactHash)
	if artErr != nil {
		item.State = domain.IntegrationRejectedStale
		_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
		_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildFailed, "integrator", func(c *domain.ChildTask) {
			c.MASTFailureCode = string(mast.CodeMissingOrStaleArtifact)
			c.ErrorMessage = redact.String(artErr.Error())
		})
		return 0, 0, nil
	}

	touchedFiles := parsePatchTouchedFiles(patchBytes)
	for _, f := range touchedFiles {
		if f == ".git" || strings.HasPrefix(f, ".git/") || strings.HasPrefix(f, "/") || strings.Contains(f, "..") || !isPathAuthorized(f, child.AuthorizedScope) {
			cr := &domain.ConflictReport{
				ChildTaskID:      child.ID,
				PlanTaskID:       child.PlanTaskID,
				AttemptNumber:    item.AttemptNumber,
				Reason:           "unauthorized_scope_in_patch",
				ConflictingFiles: []string{f},
				Details:          fmt.Sprintf("patch touches unauthorized path %q (scope=%v)", f, child.AuthorizedScope),
				DetectedAt:       time.Now().UTC(),
			}
			item.State = domain.IntegrationConflict
			item.ConflictReport = cr
			_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
			_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildEscalated, "integrator", func(c *domain.ChildTask) {
				b, _ := json.Marshal(cr)
				c.ConflictReportJSON = string(b)
				c.MASTFailureCode = string(mast.CodeUnauthorizedScopeChange)
				c.ErrorMessage = cr.Details
			})
			return 0, 0, nil
		}
	}

	// 3. Detect non-dependency concurrent file ownership overlap (do not silently overwrite peer changes).
	lk := ig.candMgr.parentMutex(parentTask.ID)
	lk.Lock()
	candRepo := cp.CandidateWorkspace
	prevCandCommit := cp.CandidateCommit

	if err := resetCandidateClean(ctx, candRepo, prevCandCommit); err != nil {
		lk.Unlock()
		return 0, 0, err
	}

	transDeps, _ := topoDependencyChain(child.ID, childrenByID)
	depSet := make(map[string]bool, len(transDeps))
	for _, d := range transDeps {
		depSet[d] = true
	}

	// Check which files previous integrated non-dependency siblings modified inside candidate history.
	if len(touchedFiles) > 0 && len(cp.IntegratedChildIDs) > 0 {
		if overlaps, peers := ig.detectSiblingFileOverlaps(ctx, cp, child.ID, depSet, touchedFiles); len(overlaps) > 0 {
			lk.Unlock()
			cr := &domain.ConflictReport{
				ChildTaskID:       child.ID,
				PlanTaskID:        child.PlanTaskID,
				AttemptNumber:     item.AttemptNumber,
				Reason:            "concurrent_file_ownership_overlap",
				ConflictingFiles:  overlaps,
				CompetingChildIDs: peers,
				Details:           fmt.Sprintf("independent child %s modified file(s) %v already modified by non-dependency peer(s) %v", child.PlanTaskID, overlaps, peers),
				DetectedAt:        time.Now().UTC(),
			}
			ig.handleConflictReworkOrEscalate(ctx, child, item, cr, true)
			return 0, 0, nil
		}
	}

	// 4. Check & apply patch onto controlled integration candidate.
	newCandCommit := prevCandCommit
	if len(patchBytes) > 0 {
		if out, chkErr := provider.NewHardenedGitCmd(ctx, candRepo, "apply", "--check", "--whitespace=nowarn", item.ArtifactPath).CombinedOutput(); chkErr != nil {
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			cr := &domain.ConflictReport{
				ChildTaskID:      child.ID,
				PlanTaskID:       child.PlanTaskID,
				AttemptNumber:    item.AttemptNumber,
				Reason:           "patch_merge_conflict",
				ConflictingFiles: touchedFiles,
				Details:          fmt.Sprintf("patch failed git apply --check: %v (%s)", chkErr, strings.TrimSpace(string(out))),
				DetectedAt:       time.Now().UTC(),
			}
			ig.handleConflictReworkOrEscalate(ctx, child, item, cr, false)
			return 0, 0, nil
		}
		if out, apErr := provider.NewHardenedGitCmd(ctx, candRepo, "apply", "--index", "--whitespace=nowarn", item.ArtifactPath).CombinedOutput(); apErr != nil {
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			cr := &domain.ConflictReport{
				ChildTaskID:      child.ID,
				PlanTaskID:       child.PlanTaskID,
				AttemptNumber:    item.AttemptNumber,
				Reason:           "patch_apply_error",
				ConflictingFiles: touchedFiles,
				Details:          fmt.Sprintf("git apply failed: %v (%s)", apErr, strings.TrimSpace(string(out))),
				DetectedAt:       time.Now().UTC(),
			}
			ig.handleConflictReworkOrEscalate(ctx, child, item, cr, false)
			return 0, 0, nil
		}
		if statusOut, _ := provider.NewHardenedGitCmd(ctx, candRepo, "status", "--porcelain").CombinedOutput(); strings.TrimSpace(string(statusOut)) != "" {
			if out, cmErr := provider.NewHardenedGitCmd(ctx, candRepo, "commit", "-m", fmt.Sprintf("p3: integrate %s (%s)", child.PlanTaskID, child.ID)).CombinedOutput(); cmErr != nil {
				_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
				lk.Unlock()
				return 0, 0, fmt.Errorf("commit integrated candidate: %v (%s)", cmErr, strings.TrimSpace(string(out)))
			}
			headOut, hErr := provider.NewHardenedGitCmd(ctx, candRepo, "rev-parse", "HEAD").CombinedOutput()
			if hErr != nil {
				_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
				lk.Unlock()
				return 0, 0, fmt.Errorf("read candidate HEAD: %v", hErr)
			}
			newCandCommit = strings.TrimSpace(string(headOut))
		}
	}

	// Verify integrated commit did not introduce test tampering relative to previous candidate state.
	if newCandCommit != prevCandCommit {
		commitDiff, _ := provider.NewHardenedGitCmd(ctx, candRepo, "diff", prevCandCommit, newCandCommit).CombinedOutput()
		allowTestWrites := child.AssignedWorkerRole == domain.WorkerRoleTestEngineering || hasTestScope(child.AuthorizedScope)
		if tamper := mast.DetectTestTampering(string(commitDiff), nil, allowTestWrites); tamper.Halted {
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			item.State = domain.IntegrationFailedVerification
			_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
			_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildEscalated, "integrator", func(c *domain.ChildTask) {
				c.MASTFailureCode = string(tamper.Code)
				c.ErrorMessage = tamper.Message
			})
			return 0, 0, nil
		}
	}
	lk.Unlock()

	// 5. Invalidate any pending parent approval whenever candidate changes.
	if newCandCommit != prevCandCommit {
		_, _ = ig.store.InvalidatePendingApprovals(ctx, parentTask.ID, "integrated candidate changed by "+child.PlanTaskID)
	}

	// 6. Run independent verification against integrated candidate in read-only haise.exec.v1 sandbox.
	verifyCmd := strings.TrimSpace(child.VerifyCommand)
	if verifyCmd == "" && plan != nil && len(plan.ImplementationTasks) > 1 {
		verifyCmd = strings.TrimSpace(parentTask.VerifyCommand)
		if verifyCmd == "" {
			verifyCmd = strings.TrimSpace(proj.VerifyCommand)
		}
	}

	var evID string
	if verifyCmd != "" {
		item.State = domain.IntegrationVerifying
		_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)

		vStart := time.Now()
		op, opArgs, parseErr := execsec.ParseLegacyVerificationCommand(verifyCmd)
		if parseErr != nil {
			lk.Lock()
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			vDurMs = time.Since(vStart).Milliseconds()
			_, _ = ig.store.SaveEvidenceFenced(ctx, parentTask.LeaseToken, domain.EvidenceRecord{
				TaskID:           parentTask.ID,
				Attempt:          parentAttempt,
				LeaseToken:       parentTask.LeaseToken,
				PlanHash:         child.ApprovedPlanHash,
				ExecutionBackend: "policy_denied",
				Blocked:          true,
				Step:             "p3_integrate:" + child.PlanTaskID,
				CommitSHA:        newCandCommit,
				ArtifactHash:     item.ArtifactHash,
				Command:          redact.String(verifyCmd),
				ExitCode:         -1,
				StderrExcerpt:    redact.String(parseErr.Error()),
				Verified:         false,
			})
			item.State = domain.IntegrationFailedVerification
			_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
			_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildFailed, "exec_policy", func(c *domain.ChildTask) {
				c.MASTFailureCode = execsec.ErrPolicyDenied.Error()
				c.ErrorMessage = redact.String(parseErr.Error())
			})
			return 0, vDurMs, fmt.Errorf("%w: %v", execsec.ErrPolicyDenied, parseErr)
		}

		res, runErr := ig.compute.RunSandboxed(ctx, execsec.ExecutionRequest{
			Version:           execsec.ContractVersion,
			OperationID:       op,
			Args:              opArgs,
			WorkDir:           candRepo,
			WorkspaceRoot:     candRepo,
			TrustClass:        execsec.TrustUntrustedRepo,
			NetworkPolicy:     execsec.NetworkNone,
			ReadOnlyWorkspace: true,
			Timeout:           time.Duration(child.BudgetSeconds) * time.Second,
			AllowNonZero:      true,
		})
		vDurMs = time.Since(vStart).Milliseconds()

		isBlocked := errors.Is(runErr, execsec.ErrSandboxBlocker) ||
			errors.Is(runErr, execsec.ErrPolicyDenied) ||
			errors.Is(runErr, execsec.ErrPathTraversal) ||
			(res != nil && res.Blocked)

		if isBlocked {
			lk.Lock()
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			reason := ""
			if runErr != nil {
				reason = runErr.Error()
			}
			backendStr := string(execsec.BackendUnavailable)
			specHash := ""
			if res != nil {
				if res.Backend != "" {
					backendStr = string(res.Backend)
				}
				specHash = res.SpecSHA256
				if res.DenialReason != "" && reason == "" {
					reason = res.DenialReason
				}
			}
			_, _ = ig.store.SaveEvidenceFenced(ctx, parentTask.LeaseToken, domain.EvidenceRecord{
				TaskID:           parentTask.ID,
				Attempt:          parentAttempt,
				LeaseToken:       parentTask.LeaseToken,
				PlanHash:         child.ApprovedPlanHash,
				OperationID:      string(op),
				SpecSHA256:       specHash,
				ExecutionBackend: backendStr,
				Blocked:          true,
				Step:             "p3_integrate:" + child.PlanTaskID,
				CommitSHA:        newCandCommit,
				ArtifactHash:     item.ArtifactHash,
				Command:          redact.String(verifyCmd),
				ExitCode:         -1,
				StderrExcerpt:    redact.String(reason),
				DurationMs:       vDurMs,
				Verified:         false,
			})
			item.State = domain.IntegrationFailedVerification
			_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
			code := execsec.ErrPolicyDenied.Error()
			if errors.Is(runErr, execsec.ErrSandboxBlocker) {
				code = execsec.ErrSandboxBlocker.Error()
			}
			_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildFailed, "sandbox", func(c *domain.ChildTask) {
				c.MASTFailureCode = code
				c.ErrorMessage = redact.String(reason)
			})
			if errors.Is(runErr, execsec.ErrSandboxBlocker) {
				return 0, vDurMs, fmt.Errorf("%w: %s", execsec.ErrSandboxBlocker, reason)
			}
			return 0, vDurMs, fmt.Errorf("%w: %s", execsec.ErrPolicyDenied, reason)
		}

		exitCode := -1
		var stdoutStr, stderrStr, specSHA, backendStr, displayCmd string
		verified := false
		if res != nil {
			exitCode = res.ExitCode
			stdoutStr = res.Stdout
			stderrStr = res.Stderr
			specSHA = res.SpecSHA256
			backendStr = string(res.Backend)
			displayCmd = res.DisplayCommand
			verified = res.ExitCode == 0 && !res.TimedOut && !res.Blocked
		} else if runErr != nil {
			stderrStr = runErr.Error()
		}
		if displayCmd == "" {
			displayCmd = verifyCmd
		}
		evRec, saveErr := ig.store.SaveEvidenceFenced(ctx, parentTask.LeaseToken, domain.EvidenceRecord{
			TaskID:           parentTask.ID,
			Attempt:          parentAttempt,
			LeaseToken:       parentTask.LeaseToken,
			PlanHash:         child.ApprovedPlanHash,
			OperationID:      string(op),
			SpecSHA256:       specSHA,
			ExecutionBackend: backendStr,
			Blocked:          false,
			Step:             "p3_integrate:" + child.PlanTaskID,
			CommitSHA:        newCandCommit,
			ArtifactHash:     item.ArtifactHash,
			Command:          redact.String(displayCmd),
			ExitCode:         exitCode,
			StdoutExcerpt:    redact.String(stdoutStr),
			StderrExcerpt:    redact.String(stderrStr),
			DurationMs:       vDurMs,
			Verified:         verified,
		})
		if saveErr != nil {
			lk.Lock()
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			return 0, vDurMs, saveErr
		}
		evID = evRec.ID

		if !verified {
			lk.Lock()
			_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
			lk.Unlock()
			item.State = domain.IntegrationFailedVerification
			item.VerificationEvID = evID
			_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)
			ig.handleVerificationReworkOrFail(ctx, child, fmt.Sprintf("integration verification failed (exit=%d): %s", exitCode, strings.TrimSpace(stderrStr)))
			return 0, vDurMs, nil
		}
	}

	// 7. Accept integration, update checkpoint, complete child, and clean up ephemeral workspace.
	item.State = domain.IntegrationAccepted
	item.IntegratedCommit = newCandCommit
	item.VerificationEvID = evID
	if err := ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item); err != nil {
		lk.Lock()
		_ = resetCandidateClean(ctx, candRepo, prevCandCommit)
		lk.Unlock()
		if errors.Is(err, store.ErrDuplicateResult) {
			_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildCompleted, "integrator", nil)
			return 0, vDurMs, nil
		}
		return 0, vDurMs, err
	}

	cp.CandidateCommit = newCandCommit
	cp.IntegratedChildIDs = append(cp.IntegratedChildIDs, child.ID)
	if cp.IntegratedArtifactMap == nil {
		cp.IntegratedArtifactMap = make(map[string]string)
	}
	cp.IntegratedArtifactMap[child.ID] = item.ArtifactHash
	if err := ig.store.UpsertIntegrationCheckpoint(ctx, *cp); err != nil {
		return 0, vDurMs, err
	}

	completedChild, err := ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildCompleted, "integrator", func(c *domain.ChildTask) {
		c.ArtifactID = item.ArtifactPath
		c.ArtifactHash = item.ArtifactHash
		c.DiffHash = item.DiffHash
		c.IntegratedCommit = newCandCommit
	})
	if err == nil {
		childrenByID[completedChild.ID] = completedChild
		ig.candMgr.CleanupChildWorkspace(context.Background(), parentTask.ID, child.WorkspacePath)
		payload, _ := json.Marshal(map[string]any{
			"child_id":          child.ID,
			"plan_task_id":      child.PlanTaskID,
			"integrated_commit": newCandCommit,
			"artifact_hash":     item.ArtifactHash,
		})
		_, _ = ig.store.AppendEvent(ctx, domain.Event{
			TaskID:      parentTask.ID,
			ProjectID:   parentTask.ProjectID,
			Type:        "p3.child_integrated",
			Actor:       "integrator",
			PayloadJSON: string(payload),
		})
	}
	return 0, vDurMs, nil
}

func (ig *Integrator) detectSiblingFileOverlaps(ctx context.Context, cp *domain.IntegrationCheckpoint, curChildID string, transDeps map[string]bool, curTouched []string) ([]string, []string) {
	items, err := ig.store.ListIntegrationQueue(ctx, cp.ParentTaskID)
	if err != nil {
		return nil, nil
	}
	curSet := make(map[string]bool, len(curTouched))
	for _, f := range curTouched {
		curSet[f] = true
	}
	overlapSet := make(map[string]bool)
	peerSet := make(map[string]bool)
	for _, prev := range items {
		if prev.State != domain.IntegrationAccepted || prev.ChildTaskID == curChildID || transDeps[prev.ChildTaskID] {
			continue
		}
		pb, rErr := readAndVerifyRegularFile(prev.ArtifactPath, prev.ArtifactHash)
		if rErr != nil {
			continue
		}
		for _, pf := range parsePatchTouchedFiles(pb) {
			if curSet[pf] {
				overlapSet[pf] = true
				peerSet[prev.ChildTaskID] = true
			}
		}
	}
	var files, peers []string
	for f := range overlapSet {
		files = append(files, f)
	}
	sort.Strings(files)
	for p := range peerSet {
		peers = append(peers, p)
	}
	sort.Strings(peers)
	return files, peers
}

func (ig *Integrator) handleConflictReworkOrEscalate(ctx context.Context, child domain.ChildTask, item *domain.IntegrationItem, cr *domain.ConflictReport, emitConflictEvent bool) {
	crBytes, _ := json.Marshal(cr)
	item.State = domain.IntegrationConflict
	item.ConflictReport = cr
	_ = ig.store.UpdateIntegrationItemFenced(ctx, child.LeaseToken, *item)

	if emitConflictEvent {
		_, _ = ig.store.AppendEvent(ctx, domain.Event{
			TaskID:      child.ParentTaskID,
			Type:        "p3.integration_conflict",
			Actor:       "integrator",
			PayloadJSON: string(crBytes),
		})
	}

	if child.ReworkCount < child.MaxReworkCycles {
		req, err := ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildReworkRequired, "integrator", func(c *domain.ChildTask) {
			c.ReworkCount++
			c.ConflictReportJSON = string(crBytes)
			c.ReworkFeedback = append(c.ReworkFeedback, cr.Details)
			c.MASTFailureCode = string(mast.CodeRepeatedIntegrationConflict)
			c.ErrorMessage = cr.Details
		})
		if err == nil {
			_, _ = ig.store.TransitionChildUnfenced(ctx, req.ID, domain.ChildQueued, "integrator", "requeue after integration conflict", nil)
		}
		return
	}
	_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildEscalated, "integrator", func(c *domain.ChildTask) {
		c.ConflictReportJSON = string(crBytes)
		c.MASTFailureCode = string(mast.CodeRepeatedIntegrationConflict)
		c.ErrorMessage = fmt.Sprintf("integration conflict rework limit exceeded (%d/%d): %s", c.ReworkCount, c.MaxReworkCycles, cr.Details)
	})
}

func (ig *Integrator) handleVerificationReworkOrFail(ctx context.Context, child domain.ChildTask, reason string) {
	redReason := redact.String(reason)
	for _, prev := range child.ReworkFeedback {
		if prev == redReason {
			_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildEscalated, "mast", func(c *domain.ChildTask) {
				c.MASTFailureCode = string(mast.CodeStepRepetition)
				c.ErrorMessage = fmt.Sprintf("repeated identical integration verification failure: %s", redReason)
			})
			return
		}
	}
	if child.ReworkCount < child.MaxReworkCycles {
		req, err := ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildReworkRequired, "integrator", func(c *domain.ChildTask) {
			c.ReworkCount++
			c.ReworkFeedback = append(c.ReworkFeedback, redact.String(reason))
			c.MASTFailureCode = string(mast.CodeVerificationFailure)
			c.ErrorMessage = redact.String(reason)
		})
		if err == nil {
			_, _ = ig.store.TransitionChildUnfenced(ctx, req.ID, domain.ChildQueued, "integrator", "requeue after integration verification failure", nil)
		}
		return
	}
	_, _ = ig.store.TransitionChildFenced(ctx, child.ID, child.LeaseToken, domain.ChildEscalated, "integrator", func(c *domain.ChildTask) {
		c.MASTFailureCode = string(mast.CodeUnproductiveRework)
		c.ErrorMessage = fmt.Sprintf("rework budget exhausted (%d/%d): %s", c.ReworkCount, c.MaxReworkCycles, redact.String(reason))
	})
}

func resetCandidateClean(ctx context.Context, candRepo, commitSHA string) error {
	if commitSHA != "" {
		if out, err := provider.NewHardenedGitCmd(ctx, candRepo, "reset", "--hard", commitSHA).CombinedOutput(); err != nil {
			return fmt.Errorf("git reset candidate %s: %v (%s)", commitSHA, err, strings.TrimSpace(string(out)))
		}
	}
	_ = provider.NewHardenedGitCmd(ctx, candRepo, "clean", "-fd").Run()
	return nil
}

func parsePatchTouchedFiles(patchBytes []byte) []string {
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(string(patchBytes), "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				b := path.Clean(strings.TrimPrefix(parts[3], "b/"))
				b = filepath.ToSlash(b)
				if b != "" && b != "." && !seen[b] {
					seen[b] = true
					out = append(out, b)
				}
			}
		} else if strings.HasPrefix(line, "+++ ") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p != "/dev/null" && strings.HasPrefix(p, "b/") {
				b := path.Clean(strings.TrimPrefix(p, "b/"))
				b = filepath.ToSlash(b)
				if b != "" && b != "." && !seen[b] {
					seen[b] = true
					out = append(out, b)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}
