package debate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/store"
)

// Coordinator orchestrates blinded independent Sublead analyses, bounded cross-review debate,
// deterministic evidence validation, plan synthesis, and P2 telemetry capture.
type Coordinator struct {
	store       *store.SQLiteStore
	compute     provider.ComputeProvider
	providers   map[string]provider.IntelligenceProvider
	nodeID      string
	rssReaderFn func() uint64
}

// NewCoordinator constructs a Dual-Sublead debate coordinator.
func NewCoordinator(
	st *store.SQLiteStore,
	compute provider.ComputeProvider,
	provs map[string]provider.IntelligenceProvider,
	nodeID string,
	rssReaderFn func() uint64,
) *Coordinator {
	if rssReaderFn == nil {
		rssReaderFn = provider.ReadSelfRSSBytes
	}
	return &Coordinator{
		store:       st,
		compute:     compute,
		providers:   provs,
		nodeID:      nodeID,
		rssReaderFn: rssReaderFn,
	}
}

// RunResult summarizes the outcome of Dual-Sublead coordination for a task attempt.
type RunResult struct {
	Decision  ResolutionDecision
	Telemetry DebateTelemetry
	Rounds    []DebateRound
}

// ResolveSubleadProviderIDs returns the configured provider IDs for Sublead A and Sublead B.
func ResolveSubleadProviderIDs(task domain.Task) (subA, subB string) {
	subA = strings.TrimSpace(task.SubleadAProviderID)
	subB = strings.TrimSpace(task.SubleadBProviderID)
	if subA == "" {
		if task.ProviderID != "" {
			subA = task.ProviderID
		} else {
			subA = "cli-codex"
		}
	}
	if subB == "" {
		if task.ProviderID != "" {
			subB = task.ProviderID
		} else {
			subB = "cli-antigravity"
		}
	}
	return subA, subB
}

// Run executes the Dual-Sublead pipeline for non-trivial tasks, or records SKIPPED_TRIVIAL telemetry.
func (c *Coordinator) Run(ctx context.Context, proj domain.Project, task domain.Task, attempt int) (*RunResult, error) {
	totalStart := time.Now()
	pol := PolicyForTask(task)
	subAProvID, subBProvID := ResolveSubleadProviderIDs(task)

	telemetry := DebateTelemetry{
		Version:              ContractVersion,
		TaskID:               task.ID,
		Attempt:              attempt,
		Complexity:           string(task.Complexity),
		SubleadAProviderID:   subAProvID,
		SubleadBProviderID:   subBProvID,
		ObservableTokenUsage: "UNKNOWN",
		RecordedAt:           time.Now().UTC(),
	}

	if pol.SkipDebate {
		dec := ResolutionDecision{
			Version:   ContractVersion,
			TaskID:    task.ID,
			Attempt:   attempt,
			Outcome:   "SKIPPED_TRIVIAL",
			Accepted:  true,
			Reason:    "trivial task complexity uses direct fast-path without dual-sublead overhead",
			DecidedAt: time.Now().UTC(),
		}
		telemetry.PlanAcceptanceOutcome = dec.Outcome
		telemetry.TotalDurationMs = time.Since(totalStart).Milliseconds()
		telemetry.PeakRSSBytes = c.rssReaderFn()
		if tb, err := json.Marshal(telemetry); err == nil {
			_ = c.store.UpsertDebateTelemetry(ctx, task.ID, attempt, string(tb))
		}
		return &RunResult{Decision: dec, Telemetry: telemetry}, nil
	}

	provA, okA := c.providers[subAProvID]
	if !okA {
		return nil, fmt.Errorf("sublead_a provider %q is not registered", subAProvID)
	}
	provB, okB := c.providers[subBProvID]
	if !okB {
		return nil, fmt.Errorf("sublead_b provider %q is not registered", subBProvID)
	}

	repoContext := c.buildCompactRepoContext(ctx, proj.RepoPath, task.BaselineCommit)

	debateCtx := ctx
	var cancel context.CancelFunc
	if pol.MaxWallClock > 0 {
		debateCtx, cancel = context.WithTimeout(ctx, pol.MaxWallClock)
		defer cancel()
	}

	var rounds []DebateRound
	var allSubs []*EngineeringHypothesis
	reqOutcomes := make(map[string]VerificationOutcome)
	seenClaimSigs := make(map[string]bool)
	seenChallengeSigs := make(map[string]bool)
	noProgressRounds := 0
	var providerCalls int
	var totalInTok, totalOutTok int64
	hasTokenCounts := false

	// Round 0: Blind independent analysis and atomic commit-reveal.
	indStart := time.Now()
	round0Subs, calls0, inTok0, outTok0, hasTok0, err := c.executeBlindedRound(
		debateCtx, proj, task, attempt, 0,
		provA, provB, repoContext, nil,
	)
	telemetry.IndependentAnalysisMs = time.Since(indStart).Milliseconds()
	providerCalls += calls0
	if hasTok0 {
		hasTokenCounts = true
		totalInTok += inTok0
		totalOutTok += outTok0
	}
	if err != nil {
		telemetry.ProviderCalls = providerCalls
		telemetry.PlanAcceptanceOutcome = "ERROR_INDEPENDENT_ANALYSIS"
		telemetry.TotalDurationMs = time.Since(totalStart).Milliseconds()
		telemetry.PeakRSSBytes = c.rssReaderFn()
		c.saveTelemetry(ctx, task.ID, attempt, telemetry)
		return nil, err
	}

	// Validate Round 0 claims against repository baseline and prior task evidence.
	priorEv, _ := c.store.ListEvidence(ctx, task.ID)
	for _, s := range round0Subs {
		ValidateHypothesisEvidence(debateCtx, proj.RepoPath, task.BaselineCommit, task.ID, s, priorEv)
		allSubs = append(allSubs, s)
	}
	r0Verifs, r0Outcomes, err := c.runTargetedVerifications(debateCtx, proj, task, attempt, 0, round0Subs)
	if err != nil {
		return nil, err
	}
	for k, v := range r0Outcomes {
		reqOutcomes[k] = v
	}
	telemetry.VerificationActions += len(r0Verifs)

	r0Summary := ReconcileCrossRoundClaims(round0Subs, r0Verifs, reqOutcomes)
	r0 := buildDebateRound(task, attempt, 0, round0Subs, r0Verifs, r0Summary, 0, "")
	if rb, err := json.Marshal(r0); err == nil {
		_ = c.store.SaveDebateRoundFenced(ctx, task.LeaseToken, task.ID, attempt, 0, string(rb))
	}
	rounds = append(rounds, r0)
	trackRoundSignatures(round0Subs, seenClaimSigs, seenChallengeSigs)

	// Transition fenced ANALYZING -> DEBATING (skip if already DEBATING after crash recovery).
	if task.State == domain.StateAnalyzing {
		task, err = c.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StateDebating, "subleads", nil)
		if err != nil {
			return nil, err
		}
	}

	debateStart := time.Now()
	latestSubs := round0Subs
	latestSummary := r0Summary
	haltReason := ""

	for r := 1; r <= pol.MaxDebateRounds; r++ {
		if debateCtx.Err() != nil {
			haltReason = "debate_timeout_or_cancelled"
			break
		}
		if providerCalls+2 > pol.MaxProviderCalls {
			haltReason = "max_provider_calls_reached"
			break
		}

		// Early convergence check: only stop early if zero blocking issues, zero inconclusive claims,
		// >0 supported claims, and both Subleads already agree.
		if latestSummary.InconclusiveCount == 0 && latestSummary.SupportedCount > 0 && rounds[len(rounds)-1].ActiveBlockingIssues == 0 && bothAgreed(latestSubs) {
			break
		}

		deltaCtx := map[string]any{
			"previous_round":        rounds[len(rounds)-1],
			"verification_outcomes": reqOutcomes,
			"repo_manifest_summary": repoContext,
		}
		deltaBytes, _ := json.Marshal(deltaCtx)

		roundSubs, callsR, inTokR, outTokR, hasTokR, err := c.executeBlindedRound(
			debateCtx, proj, task, attempt, r,
			provA, provB, string(deltaBytes), latestSubs,
		)
		providerCalls += callsR
		if hasTokR {
			hasTokenCounts = true
			totalInTok += inTokR
			totalOutTok += outTokR
		}
		if err != nil {
			telemetry.ProviderCalls = providerCalls
			telemetry.DebateDurationMs = time.Since(debateStart).Milliseconds()
			telemetry.TotalDurationMs = time.Since(totalStart).Milliseconds()
			telemetry.DebateRounds = len(rounds) - 1
			telemetry.PlanAcceptanceOutcome = "ERROR_DEBATE_ROUND"
			telemetry.PeakRSSBytes = c.rssReaderFn()
			c.saveTelemetry(ctx, task.ID, attempt, telemetry)
			return nil, err
		}

		priorEv, _ = c.store.ListEvidence(ctx, task.ID)
		for _, s := range roundSubs {
			ValidateHypothesisEvidence(debateCtx, proj.RepoPath, task.BaselineCommit, task.ID, s, priorEv)
			allSubs = append(allSubs, s)
		}

		rVerifs, rOutcomes, err := c.runTargetedVerifications(debateCtx, proj, task, attempt, r, roundSubs)
		if err != nil {
			return nil, err
		}
		for k, v := range rOutcomes {
			reqOutcomes[k] = v
		}
		telemetry.VerificationActions += len(rVerifs)

		// Merge active claims and challenges across rounds so unresolved Round 0 challenges cannot be silently dropped.
		mergedSubs := mergeActiveState(latestSubs, roundSubs)
		rSummary := ReconcileCrossRoundClaims(mergedSubs, rVerifs, reqOutcomes)
		repeated := trackRoundSignatures(roundSubs, seenClaimSigs, seenChallengeSigs)
		telemetry.RepeatedArguments += repeated

		if repeated > 0 && len(rVerifs) == 0 && rSummary.SupportedCount == latestSummary.SupportedCount && rSummary.InconclusiveCount == latestSummary.InconclusiveCount {
			noProgressRounds++
		} else {
			noProgressRounds = 0
		}

		roundHalt := ""
		if telemetry.RepeatedArguments >= pol.MaxRepeatedArguments && noProgressRounds > 0 {
			roundHalt = "repeated_arguments_no_progress"
		} else if noProgressRounds >= pol.MaxNoProgressRounds {
			roundHalt = "max_no_progress_rounds_reached"
		}

		dr := buildDebateRound(task, attempt, r, roundSubs, rVerifs, rSummary, repeated, roundHalt)
		if rb, err := json.Marshal(dr); err == nil {
			_ = c.store.SaveDebateRoundFenced(ctx, task.LeaseToken, task.ID, attempt, r, string(rb))
		}
		rounds = append(rounds, dr)
		latestSubs = mergedSubs
		latestSummary = rSummary

		if roundHalt != "" {
			haltReason = roundHalt
			break
		}
	}

	telemetry.DebateDurationMs = time.Since(debateStart).Milliseconds()
	telemetry.DebateRounds = len(rounds) - 1
	telemetry.ProviderCalls = providerCalls
	if hasTokenCounts {
		telemetry.ObservableTokenUsage = "REPORTED_BY_PROVIDER"
		telemetry.InputTokens = &totalInTok
		telemetry.OutputTokens = &totalOutTok
	}

	// Transition fenced DEBATING -> PLANNING (skip if already PLANNING after crash recovery).
	if task.State == domain.StateDebating {
		task, err = c.store.TransitionTaskFenced(ctx, task.ID, task.LeaseToken, domain.StatePlanning, "subleads", nil)
		if err != nil {
			return nil, err
		}
	}

	var decision ResolutionDecision
	if haltReason == "repeated_arguments_no_progress" || haltReason == "max_no_progress_rounds_reached" {
		decision = ResolutionDecision{
			Version:             ContractVersion,
			TaskID:              task.ID,
			Attempt:             attempt,
			Outcome:             "ESCALATED_NO_PROGRESS",
			Accepted:            false,
			Escalate:            true,
			Reason:              "debate halted deterministically: " + haltReason,
			SupportedClaimCount: latestSummary.SupportedCount,
			RefutedClaimCount:   latestSummary.RefutedCount,
			UnresolvedCount:     latestSummary.InconclusiveCount + latestSummary.UnverifiedCount,
			DecidedAt:           time.Now().UTC(),
		}
	} else {
		decision, _ = SynthesizeAndValidatePlan(task, attempt, latestSubs, latestSummary, time.Now())
	}

	telemetry.ClaimsTotal = latestSummary.SupportedCount + latestSummary.RefutedCount + latestSummary.InconclusiveCount + latestSummary.UnverifiedCount
	telemetry.ClaimsSupported = latestSummary.SupportedCount
	telemetry.ClaimsRefuted = latestSummary.RefutedCount
	telemetry.ClaimsUnresolved = latestSummary.InconclusiveCount + latestSummary.UnverifiedCount
	telemetry.PlanAcceptanceOutcome = decision.Outcome
	telemetry.HumanInterventionRequired = decision.Escalate
	telemetry.TotalDurationMs = time.Since(totalStart).Milliseconds()
	telemetry.PeakRSSBytes = c.rssReaderFn()
	telemetry.RecordedAt = time.Now().UTC()
	c.saveTelemetry(ctx, task.ID, attempt, telemetry)

	planID := ""
	planSHA := ""
	planJSON := "{}"
	if decision.SynthesizedPlan != nil {
		planID = decision.SynthesizedPlan.PlanID
		planSHA = decision.SynthesizedPlan.PlanSHA256
		if pb, err := json.Marshal(decision.SynthesizedPlan); err == nil {
			planJSON = string(pb)
		}
	}
	decBytes, _ := json.Marshal(decision)
	if err := c.store.SaveSynthesizedPlanFenced(
		ctx, task.LeaseToken, task.ID, attempt,
		planID, task.BaselineCommit, planSHA, planJSON, string(decBytes), decision.Accepted,
	); err != nil {
		return nil, err
	}

	evPayload, _ := json.Marshal(map[string]any{
		"attempt":   attempt,
		"outcome":   decision.Outcome,
		"accepted":  decision.Accepted,
		"escalate":  decision.Escalate,
		"plan_hash": planSHA,
		"reason":    decision.Reason,
	})
	_, _ = c.store.AppendEvent(ctx, domain.Event{
		TaskID:      task.ID,
		ProjectID:   task.ProjectID,
		Type:        "debate.resolved",
		Actor:       "control_plane",
		PayloadJSON: string(evPayload),
	})

	return &RunResult{
		Decision:  decision,
		Telemetry: telemetry,
		Rounds:    rounds,
	}, nil
}

func (c *Coordinator) executeBlindedRound(
	ctx context.Context,
	proj domain.Project,
	task domain.Task,
	attempt, round int,
	provA, provB provider.IntelligenceProvider,
	contextJSON string,
	peerHistory []*EngineeringHypothesis,
) ([]*EngineeringHypothesis, int, int64, int64, bool, error) {
	// Crash-restart replay check: see which roles have already committed for (task.ID, attempt, round).
	existingRows, err := c.store.ListRoundSubmissions(ctx, task.ID, attempt, round)
	if err != nil {
		return nil, 0, 0, 0, false, err
	}
	existingByRole := make(map[domain.AgentRole]store.SubleadSubmissionRow)
	for _, r := range existingRows {
		existingByRole[r.AgentRole] = r
	}

	needA := existingByRole[domain.RoleSubleadA].ID == ""
	needB := existingByRole[domain.RoleSubleadB].ID == ""

	var calls int
	var inTok, outTok int64
	var hasTok bool

	if needA || needB {
		phase := "sublead_analysis"
		if round > 0 {
			phase = "sublead_debate"
		}

		type roleJob struct {
			role      domain.AgentRole
			prov      provider.IntelligenceProvider
			accountID string
			wsSuffix  string
		}
		var jobs []roleJob
		if needA {
			jobs = append(jobs, roleJob{role: domain.RoleSubleadA, prov: provA, accountID: task.SubleadAAccountID, wsSuffix: "subA"})
		}
		if needB {
			jobs = append(jobs, roleJob{role: domain.RoleSubleadB, prov: provB, accountID: task.SubleadBAccountID, wsSuffix: "subB"})
		}

		var mu sync.Mutex
		var wg sync.WaitGroup
		var firstErr error

		for _, j := range jobs {
			wg.Add(1)
			go func(job roleJob) {
				defer wg.Done()
				ws, wsErr := c.compute.CreateWorkspace(ctx, provider.WorkspaceSpec{
					TaskID:      fmt.Sprintf("%s-att%d-r%d-%s", task.ID, attempt, round, job.wsSuffix),
					LeaseToken:  task.LeaseToken,
					RepoPath:    proj.RepoPath,
					BaselineSHA: task.BaselineCommit,
				})
				if wsErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = wsErr
					}
					mu.Unlock()
					return
				}
				defer func() { _ = c.compute.CleanupWorkspace(context.Background(), ws) }()

				turnOut, turnErr := job.prov.ExecuteTurn(ctx, provider.TurnInput{
					TaskID:                task.ID,
					AgentRole:             string(job.role),
					Phase:                 phase,
					ReadOnly:              true,
					SessionID:             fmt.Sprintf("%s-att%d-r%d-%s", task.ID, attempt, round, job.wsSuffix),
					AccountID:             job.accountID,
					NodeID:                c.nodeID,
					Title:                 task.Title,
					Description:           task.Description,
					SpecPayload:           task.SpecPayload,
					StructuredContextJSON: contextJSON,
					WorkspacePath:         ws.Path,
					BaselineSHA:           task.BaselineCommit,
					Round:                 round,
				})
				mu.Lock()
				calls++
				if turnOut != nil {
					if turnOut.InputTokens != nil {
						hasTok = true
						inTok += *turnOut.InputTokens
					}
					if turnOut.OutputTokens != nil {
						hasTok = true
						outTok += *turnOut.OutputTokens
					}
				}
				mu.Unlock()

				if turnErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("%s failed: %w", job.role, turnErr)
					}
					mu.Unlock()
					return
				}

				// Enforce read-only invariant during analysis/debate: Subleads must not mutate repo files.
				diffText, _, _, diffErr := c.compute.DiffWorkspace(ctx, ws)
				if diffErr == nil && strings.TrimSpace(diffText) != "" {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("%s violated read-only analysis invariant by modifying files", job.role)
					}
					mu.Unlock()
					return
				}

				hyp, parseErr := parseAndBindHypothesis(turnOut.StructuredJSON, task, attempt, round, job.role, job.prov.ID())
				if parseErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("%s invalid structured hypothesis: %w", job.role, parseErr)
					}
					mu.Unlock()
					return
				}

				canonBytes, canonHash, mErr := CanonicalMarshal(hyp)
				if mErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = mErr
					}
					mu.Unlock()
					return
				}

				if _, commitErr := c.store.CommitSubmissionFenced(ctx, task.LeaseToken, store.SubleadSubmissionRow{
					TaskID:          task.ID,
					Attempt:         attempt,
					Round:           round,
					AgentRole:       job.role,
					ProviderID:      job.prov.ID(),
					BaselineCommit:  task.BaselineCommit,
					CanonicalSHA256: canonHash,
					PayloadJSON:     string(canonBytes),
				}); commitErr != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = commitErr
					}
					mu.Unlock()
					return
				}
			}(j)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, calls, inTok, outTok, hasTok, firstErr
		}
	}

	// Atomically reveal both submissions ONLY after both peers have committed for (task, attempt, round).
	revealedRows, err := c.store.RevealRoundFenced(ctx, task.ID, attempt, round, task.LeaseToken)
	if err != nil {
		return nil, calls, inTok, outTok, hasTok, err
	}

	var parsed []*EngineeringHypothesis
	for _, r := range revealedRows {
		var h EngineeringHypothesis
		if err := json.Unmarshal([]byte(r.PayloadJSON), &h); err != nil {
			return nil, calls, inTok, outTok, hasTok, fmt.Errorf("decode revealed submission %s: %w", r.AgentRole, err)
		}
		parsed = append(parsed, &h)
	}
	return parsed, calls, inTok, outTok, hasTok, nil
}

func parseAndBindHypothesis(raw string, task domain.Task, attempt, round int, role domain.AgentRole, providerID string) (*EngineeringHypothesis, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("empty structured_json payload")
	}
	var h EngineeringHypothesis
	if err := json.Unmarshal([]byte(raw), &h); err != nil {
		return nil, err
	}
	if h.Version == "" {
		h.Version = ContractVersion
	}
	if h.Version != ContractVersion {
		return nil, fmt.Errorf("unsupported contract version %q", h.Version)
	}
	if h.TaskID != "" && h.TaskID != task.ID {
		return nil, fmt.Errorf("mismatched task_id %q != %q", h.TaskID, task.ID)
	}
	if h.BaselineCommit != "" && h.BaselineCommit != task.BaselineCommit {
		return nil, fmt.Errorf("mismatched baseline_commit %q != %q", h.BaselineCommit, task.BaselineCommit)
	}
	h.TaskID = task.ID
	h.Attempt = attempt
	h.Round = round
	h.AgentRole = role
	h.ProviderID = providerID
	h.BaselineCommit = task.BaselineCommit

	// Ensure claim statuses cannot be forged by agents prior to control-plane validation.
	for i := range h.Claims {
		h.Claims[i].AuthorRole = role
		h.Claims[i].Status = ClaimUnverified
		h.Claims[i].ValidatedBy = ""
		for j := range h.Claims[i].References {
			h.Claims[i].References[j].VerifiedStatus = ProvenanceUnchecked
		}
	}
	return &h, nil
}

func (c *Coordinator) runTargetedVerifications(
	ctx context.Context,
	proj domain.Project,
	task domain.Task,
	attempt, round int,
	subs []*EngineeringHypothesis,
) ([]domain.EvidenceRecord, map[string]VerificationOutcome, error) {
	var requests []VerificationRequest
	seenCmd := make(map[string]bool)
	for _, s := range subs {
		if s == nil {
			continue
		}
		for _, req := range s.VerificationRequests {
			trimmedCmd := strings.TrimSpace(req.Command)
			trimmedOp := strings.TrimSpace(req.OperationID)
			if trimmedOp == "" && trimmedCmd == "" {
				continue
			}
			key := req.TargetClaimID + "::" + trimmedOp + "::" + strings.Join(req.Args, "\x1f") + "::" + trimmedCmd
			if seenCmd[key] {
				continue
			}
			seenCmd[key] = true
			requests = append(requests, req)
			if len(requests) >= 4 {
				break
			}
		}
	}
	if len(requests) == 0 {
		return nil, nil, nil
	}

	ws, err := c.compute.CreateWorkspace(ctx, provider.WorkspaceSpec{
		TaskID:      fmt.Sprintf("%s-att%d-r%d-verify", task.ID, attempt, round),
		LeaseToken:  task.LeaseToken,
		RepoPath:    proj.RepoPath,
		BaselineSHA: task.BaselineCommit,
	})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = c.compute.CleanupWorkspace(context.Background(), ws) }()

	var records []domain.EvidenceRecord
	outcomes := make(map[string]VerificationOutcome)

	for idx, req := range requests {
		reqID := strings.TrimSpace(req.RequestID)
		if reqID == "" {
			reqID = fmt.Sprintf("req-%d", idx)
		}

		var op execsec.OperationID
		var opArgs []string
		var parseErr error
		if strings.TrimSpace(req.OperationID) != "" {
			op = execsec.OperationID(strings.TrimSpace(req.OperationID))
			opArgs = append([]string{}, req.Args...)
		} else {
			op, opArgs, parseErr = execsec.ParseLegacyVerificationCommand(req.Command)
		}

		if parseErr != nil {
			rawDisplay := strings.TrimSpace(req.Command)
			sum := sha256.Sum256([]byte(fmt.Sprintf("%s|blocked|%s", rawDisplay, parseErr.Error())))
			artHash := hex.EncodeToString(sum[:])

			ev, saveErr := c.store.SaveEvidenceFenced(ctx, task.LeaseToken, domain.EvidenceRecord{
				TaskID:           task.ID,
				Attempt:          attempt,
				LeaseToken:       task.LeaseToken,
				OperationID:      string(op),
				ExecutionBackend: "policy_denied",
				Blocked:          true,
				Step:             fmt.Sprintf("debate_verify_r%d", round),
				CommitSHA:        task.BaselineCommit,
				ArtifactHash:     artHash,
				Command:          redact.String(rawDisplay),
				ExitCode:         -1,
				StderrExcerpt:    redact.String(parseErr.Error()),
				Verified:         false,
			})
			if saveErr != nil {
				return records, outcomes, saveErr
			}
			payload, _ := json.Marshal(map[string]any{
				"attempt":    attempt,
				"round":      round,
				"request_id": reqID,
				"reason":     redact.String(parseErr.Error()),
				"backend":    "policy_denied",
			})
			_, _ = c.store.AppendEvent(ctx, domain.Event{
				TaskID:      task.ID,
				ProjectID:   task.ProjectID,
				Type:        "execution.blocked",
				Actor:       "exec_policy",
				PayloadJSON: string(payload),
			})
			records = append(records, ev)
			outcomes[reqID] = VerificationOutcome{
				RequestID:       reqID,
				TargetClaimID:   req.TargetClaimID,
				EvidenceID:      ev.ID,
				MatchedExpected: false,
				Blocked:         true,
			}
			continue
		}

		res, runErr := c.compute.RunSandboxed(ctx, execsec.ExecutionRequest{
			Version:           execsec.ContractVersion,
			OperationID:       op,
			Args:              opArgs,
			WorkDir:           ws.Path,
			WorkspaceRoot:     ws.Path,
			TrustClass:        execsec.TrustUntrustedModel,
			NetworkPolicy:     execsec.NetworkNone,
			ReadOnlyWorkspace: true,
			Timeout:           30 * time.Second,
			AllowNonZero:      true,
		})

		isBlocked := errors.Is(runErr, execsec.ErrPolicyDenied) ||
			errors.Is(runErr, execsec.ErrPathTraversal) ||
			errors.Is(runErr, execsec.ErrSandboxBlocker) ||
			(res != nil && res.Blocked)

		if isBlocked {
			backendStr := "policy_denied"
			if errors.Is(runErr, execsec.ErrSandboxBlocker) {
				backendStr = string(execsec.BackendUnavailable)
			}
			specHash := ""
			displayCmd := strings.TrimSpace(req.Command)
			if displayCmd == "" {
				displayCmd = string(op)
			}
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

			sum := sha256.Sum256([]byte(fmt.Sprintf("%s|blocked|%s|%s", displayCmd, specHash, reason)))
			artHash := hex.EncodeToString(sum[:])

			ev, saveErr := c.store.SaveEvidenceFenced(ctx, task.LeaseToken, domain.EvidenceRecord{
				TaskID:           task.ID,
				Attempt:          attempt,
				LeaseToken:       task.LeaseToken,
				OperationID:      string(op),
				SpecSHA256:       specHash,
				ExecutionBackend: backendStr,
				Blocked:          true,
				Step:             fmt.Sprintf("debate_verify_r%d", round),
				CommitSHA:        task.BaselineCommit,
				ArtifactHash:     artHash,
				Command:          redact.String(displayCmd),
				ExitCode:         -1,
				StderrExcerpt:    redact.String(reason),
				Verified:         false,
			})
			if saveErr != nil {
				return records, outcomes, saveErr
			}
			payload, _ := json.Marshal(map[string]any{
				"attempt":      attempt,
				"round":        round,
				"request_id":   reqID,
				"operation_id": string(op),
				"spec_sha256":  specHash,
				"backend":      backendStr,
				"reason":       redact.String(reason),
			})
			_, _ = c.store.AppendEvent(ctx, domain.Event{
				TaskID:      task.ID,
				ProjectID:   task.ProjectID,
				Type:        "execution.blocked",
				Actor:       "exec_policy",
				PayloadJSON: string(payload),
			})
			records = append(records, ev)
			outcomes[reqID] = VerificationOutcome{
				RequestID:       reqID,
				TargetClaimID:   req.TargetClaimID,
				EvidenceID:      ev.ID,
				MatchedExpected: false,
				Blocked:         true,
			}
			if errors.Is(runErr, execsec.ErrSandboxBlocker) {
				return records, outcomes, runErr
			}
			continue
		}

		if runErr != nil && res == nil {
			return records, outcomes, runErr
		}
		if res == nil {
			return records, outcomes, errors.New("sandbox execution returned empty result")
		}

		displayCmd := res.DisplayCommand
		if displayCmd == "" {
			displayCmd = strings.TrimSpace(req.Command)
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%s|%s", displayCmd, res.SpecSHA256, res.ExitCode, res.Stdout, res.Stderr)))
		artHash := hex.EncodeToString(sum[:])

		matched := false
		if !res.Blocked && !res.TimedOut {
			switch strings.ToLower(strings.TrimSpace(req.ExpectedOutcome)) {
			case "exit_nonzero":
				matched = res.ExitCode != 0
			default: // exit_zero
				matched = res.ExitCode == 0
			}
		}

		ev, saveErr := c.store.SaveEvidenceFenced(ctx, task.LeaseToken, domain.EvidenceRecord{
			TaskID:           task.ID,
			Attempt:          attempt,
			LeaseToken:       task.LeaseToken,
			OperationID:      string(res.OperationID),
			SpecSHA256:       res.SpecSHA256,
			ExecutionBackend: string(res.Backend),
			Blocked:          false,
			Step:             fmt.Sprintf("debate_verify_r%d", round),
			CommitSHA:        task.BaselineCommit,
			ArtifactHash:     artHash,
			Command:          displayCmd,
			ExitCode:         res.ExitCode,
			StdoutExcerpt:    redact.String(res.Stdout),
			StderrExcerpt:    redact.String(res.Stderr),
			DurationMs:       res.Duration.Milliseconds(),
			Verified:         matched,
		})
		if saveErr != nil {
			return records, outcomes, saveErr
		}
		records = append(records, ev)
		outcomes[reqID] = VerificationOutcome{
			RequestID:       reqID,
			TargetClaimID:   req.TargetClaimID,
			EvidenceID:      ev.ID,
			MatchedExpected: matched,
			Blocked:         false,
		}
	}

	return records, outcomes, nil
}

func (c *Coordinator) buildCompactRepoContext(ctx context.Context, repoPath, baselineCommit string) string {
	out, err := provider.NewHardenedGitCmd(ctx, repoPath, "ls-tree", "-r", "--name-only", baselineCommit).Output()
	var files []string
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if line != "" {
				files = append(files, line)
				if len(files) >= 120 {
					break
				}
			}
		}
	}
	manifests := make(map[string]string)
	totalBytes := 0
	for _, candidate := range []string{"README.md", "go.mod", "package.json", "Cargo.toml", "pyproject.toml"} {
		if totalBytes >= 12*1024 {
			break
		}
		data, err := provider.NewHardenedGitCmd(ctx, repoPath, "show", baselineCommit+":"+candidate).Output()
		if err == nil {
			s := string(data)
			if len(s) > 4096 {
				s = s[:4096]
			}
			manifests[candidate] = s
			totalBytes += len(s)
		}
	}
	summary := map[string]any{
		"baseline_commit": baselineCommit,
		"repo_dir":        filepath.Base(repoPath),
		"files":           files,
		"manifests":       manifests,
	}
	b, _ := json.Marshal(summary)
	return string(b)
}

func buildDebateRound(
	task domain.Task,
	attempt, round int,
	subs []*EngineeringHypothesis,
	verifs []domain.EvidenceRecord,
	summary ValidationSummary,
	repeated int,
	haltReason string,
) DebateRound {
	var rawSubs []EngineeringHypothesis
	blocking := 0
	for _, s := range subs {
		if s != nil {
			rawSubs = append(rawSubs, *s)
			for _, ch := range s.Challenges {
				if !ch.Resolved && (ch.Severity == "blocking" || ch.Severity == "major") {
					blocking++
				}
			}
		}
	}
	return DebateRound{
		Version:               ContractVersion,
		TaskID:                task.ID,
		Attempt:               attempt,
		Round:                 round,
		BaselineCommit:        task.BaselineCommit,
		Submissions:           rawSubs,
		ExecutedVerifications: verifs,
		SupportedClaims:       summary.SupportedCount,
		RefutedClaims:         summary.RefutedCount,
		InconclusiveClaims:    summary.InconclusiveCount,
		UnverifiedClaims:      summary.UnverifiedCount,
		ActiveBlockingIssues:  blocking,
		RepeatedArguments:     repeated,
		HaltReason:            haltReason,
		CompletedAt:           time.Now().UTC(),
	}
}

func trackRoundSignatures(subs []*EngineeringHypothesis, seenClaims, seenChallenges map[string]bool) int {
	repeated := 0
	for _, s := range subs {
		if s == nil {
			continue
		}
		for _, c := range s.Claims {
			sig := string(c.AuthorRole) + "|" + c.Category + "|" + c.Target + "|" + strings.TrimSpace(c.Statement)
			if seenClaims[sig] {
				repeated++
			}
			seenClaims[sig] = true
		}
		for _, ch := range s.Challenges {
			sig := string(ch.ChallengerRole) + "|" + ch.TargetClaimID + "|" + strings.TrimSpace(ch.Rationale)
			if seenChallenges[sig] {
				repeated++
			}
			seenChallenges[sig] = true
		}
	}
	return repeated
}

func bothAgreed(subs []*EngineeringHypothesis) bool {
	if len(subs) < 2 {
		return false
	}
	for _, s := range subs {
		if s == nil || !s.AgreeWithPeer {
			return false
		}
	}
	return true
}

func (c *Coordinator) saveTelemetry(ctx context.Context, taskID string, attempt int, t DebateTelemetry) {
	if b, err := json.Marshal(t); err == nil {
		_ = c.store.UpsertDebateTelemetry(ctx, taskID, attempt, string(b))
	}
}

func mergeActiveState(prevSubs, currSubs []*EngineeringHypothesis) []*EngineeringHypothesis {
	byRole := make(map[domain.AgentRole]*EngineeringHypothesis)
	for _, p := range prevSubs {
		if p == nil {
			continue
		}
		cp := *p
		cp.Claims = append([]TechnicalClaim{}, p.Claims...)
		cp.Challenges = append([]EngineeringChallenge{}, p.Challenges...)
		cp.Counterexamples = append([]Counterexample{}, p.Counterexamples...)
		byRole[p.AgentRole] = &cp
	}
	for _, curr := range currSubs {
		if curr == nil {
			continue
		}
		prev, ok := byRole[curr.AgentRole]
		if !ok {
			cp := *curr
			byRole[curr.AgentRole] = &cp
			continue
		}
		// Merge claims by ClaimID (newer round replaces older version with same ID).
		claimIdx := make(map[string]int, len(prev.Claims))
		for i, cl := range prev.Claims {
			claimIdx[cl.ClaimID] = i
		}
		for _, cl := range curr.Claims {
			if idx, exists := claimIdx[cl.ClaimID]; exists {
				prev.Claims[idx] = cl
			} else {
				claimIdx[cl.ClaimID] = len(prev.Claims)
				prev.Claims = append(prev.Claims, cl)
			}
		}
		// Merge challenges by ChallengeID so unresolved challenges persist unless resolved.
		chIdx := make(map[string]int, len(prev.Challenges))
		for i, ch := range prev.Challenges {
			chIdx[ch.ChallengeID] = i
		}
		for _, ch := range curr.Challenges {
			if idx, exists := chIdx[ch.ChallengeID]; exists {
				prev.Challenges[idx] = ch
			} else {
				chIdx[ch.ChallengeID] = len(prev.Challenges)
				prev.Challenges = append(prev.Challenges, ch)
			}
		}
		if curr.ProposedPlan != nil {
			prev.ProposedPlan = curr.ProposedPlan
		}
		prev.AgreeWithPeer = curr.AgreeWithPeer
		prev.Round = curr.Round
		prev.Summary = curr.Summary
	}

	var out []*EngineeringHypothesis
	for _, role := range []domain.AgentRole{domain.RoleSubleadA, domain.RoleSubleadB} {
		if h, ok := byRole[role]; ok {
			out = append(out, h)
		}
	}
	return out
}

