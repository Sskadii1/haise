package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/google/uuid"
)

// SubleadSubmissionRow represents an immutable, lease-fenced Sublead commit-reveal record.
type SubleadSubmissionRow struct {
	ID              string           `json:"id"`
	TaskID          string           `json:"task_id"`
	Attempt         int              `json:"attempt"`
	Round           int              `json:"round"`
	AgentRole       domain.AgentRole `json:"agent_role"`
	ProviderID      string           `json:"provider_id"`
	BaselineCommit  string           `json:"baseline_commit"`
	CanonicalSHA256 string           `json:"canonical_sha256"`
	PayloadJSON     string           `json:"payload_json"`
	Revealed        bool             `json:"revealed"`
	LeaseToken      int64            `json:"lease_token"`
	CreatedAt       time.Time        `json:"created_at"`
	RevealedAt      *time.Time       `json:"revealed_at,omitempty"`
}

// CommitSubmissionFenced atomically records an immutable blinded Sublead commitment bound to
// (task_id, attempt, round, agent_role), baseline_commit, and canonical SHA-256.
// Re-submitting an identical canonical_sha256 is idempotent; overwriting with a different hash fails.
func (s *SQLiteStore) CommitSubmissionFenced(ctx context.Context, leaseToken int64, sub SubleadSubmissionRow) (SubleadSubmissionRow, error) {
	if sub.TaskID == "" || sub.AgentRole == "" || sub.PayloadJSON == "" {
		return SubleadSubmissionRow{}, ErrInvalidCommitment
	}
	sum := sha256.Sum256([]byte(sub.PayloadJSON))
	computedHash := hex.EncodeToString(sum[:])
	if sub.CanonicalSHA256 == "" {
		sub.CanonicalSHA256 = computedHash
	} else if sub.CanonicalSHA256 != computedHash {
		return SubleadSubmissionRow{}, fmt.Errorf("%w: supplied sha256 %s does not match payload digest %s", ErrInvalidCommitment, sub.CanonicalSHA256, computedHash)
	}
	if sub.ID == "" {
		sub.ID = "sub-" + uuid.NewString()[:8]
	}

	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SubleadSubmissionRow{}, err
	}
	defer func() { _ = tx.Rollback() }()

	task, err := getTaskTx(ctx, tx, sub.TaskID)
	if err != nil {
		return SubleadSubmissionRow{}, err
	}
	if task.LeaseToken != leaseToken || leaseToken <= 0 || domain.IsTerminal(task.State) {
		return SubleadSubmissionRow{}, ErrStaleLease
	}
	if sub.BaselineCommit == "" || (task.BaselineCommit != "" && sub.BaselineCommit != task.BaselineCommit) {
		return SubleadSubmissionRow{}, fmt.Errorf("%w: baseline %q != task baseline %q", ErrInvalidCommitment, sub.BaselineCommit, task.BaselineCommit)
	}

	var existingID, existingHash, existingCreated string
	var existingRev int
	var existingRevAt sql.NullString
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, canonical_sha256, revealed, created_at, revealed_at
		 FROM sublead_submissions
		 WHERE task_id = ? AND attempt = ? AND round = ? AND agent_role = ?`,
		sub.TaskID, sub.Attempt, sub.Round, string(sub.AgentRole),
	).Scan(&existingID, &existingHash, &existingRev, &existingCreated, &existingRevAt)
	if err == nil {
		if existingHash == sub.CanonicalSHA256 {
			sub.ID = existingID
			sub.Revealed = existingRev != 0
			sub.LeaseToken = leaseToken
			sub.CreatedAt, _ = parseTime(existingCreated)
			sub.RevealedAt, _ = parseNullTime(existingRevAt)
			return sub, nil
		}
		return SubleadSubmissionRow{}, fmt.Errorf("%w: role %s attempt %d round %d already committed hash %s", ErrImmutableSubmission, sub.AgentRole, sub.Attempt, sub.Round, existingHash)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return SubleadSubmissionRow{}, err
	}

	sub.Revealed = false
	sub.LeaseToken = leaseToken
	sub.CreatedAt = now
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO sublead_submissions (
			id, task_id, attempt, round, agent_role, provider_id, baseline_commit,
			canonical_sha256, payload_json, revealed, lease_token, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		sub.ID, sub.TaskID, sub.Attempt, sub.Round, string(sub.AgentRole), sub.ProviderID, sub.BaselineCommit,
		sub.CanonicalSHA256, sub.PayloadJSON, leaseToken, formatTime(now),
	); err != nil {
		return SubleadSubmissionRow{}, err
	}

	// Emit commitment metadata ONLY — never leak payload_json before peer reveal.
	payload, _ := json.Marshal(map[string]any{
		"attempt":          sub.Attempt,
		"round":            sub.Round,
		"agent_role":       sub.AgentRole,
		"provider_id":      sub.ProviderID,
		"baseline_commit":  sub.BaselineCommit,
		"canonical_sha256": sub.CanonicalSHA256,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      sub.TaskID,
		ProjectID:   task.ProjectID,
		Type:        "hypothesis.committed",
		Actor:       string(sub.AgentRole),
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return SubleadSubmissionRow{}, err
	}
	if err := tx.Commit(); err != nil {
		return SubleadSubmissionRow{}, err
	}
	s.broadcast(ev)
	return sub, nil
}

// RevealRoundFenced atomically reveals Sublead A and Sublead B submissions for (taskID, attempt, round)
// ONLY when both peers have committed and leaseToken still matches the task fence.
func (s *SQLiteStore) RevealRoundFenced(ctx context.Context, taskID string, attempt, round int, leaseToken int64) ([]SubleadSubmissionRow, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	task, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return nil, err
	}
	if task.LeaseToken != leaseToken || leaseToken <= 0 || domain.IsTerminal(task.State) {
		return nil, ErrStaleLease
	}

	var count int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(DISTINCT agent_role) FROM sublead_submissions
		 WHERE task_id = ? AND attempt = ? AND round = ? AND agent_role IN (?, ?)`,
		taskID, attempt, round, string(domain.RoleSubleadA), string(domain.RoleSubleadB),
	).Scan(&count); err != nil {
		return nil, err
	}
	if count < 2 {
		return nil, ErrBlindedRevealBlocked
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE sublead_submissions
		 SET revealed = 1, revealed_at = COALESCE(revealed_at, ?)
		 WHERE task_id = ? AND attempt = ? AND round = ?`,
		formatTime(now), taskID, attempt, round,
	); err != nil {
		return nil, err
	}

	out, err := querySubmissionsTx(ctx, tx, taskID, attempt, round, false)
	if err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(map[string]any{
		"attempt": attempt,
		"round":   round,
		"count":   len(out),
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      taskID,
		ProjectID:   task.ProjectID,
		Type:        "hypotheses.revealed",
		Actor:       "control_plane",
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.broadcast(ev)
	return out, nil
}

func querySubmissionsTx(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, taskID string, attempt, round int, filterByAttemptRound bool) ([]SubleadSubmissionRow, error) {
	query := `SELECT id, task_id, attempt, round, agent_role, provider_id, baseline_commit, canonical_sha256, payload_json, revealed, lease_token, created_at, revealed_at
	          FROM sublead_submissions WHERE task_id = ?`
	args := []any{taskID}
	if filterByAttemptRound {
		query += ` AND attempt = ? AND round = ?`
		args = append(args, attempt, round)
	} else if attempt >= 0 && round >= 0 {
		query += ` AND attempt = ? AND round = ?`
		args = append(args, attempt, round)
	}
	query += ` ORDER BY attempt ASC, round ASC, agent_role ASC`

	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SubleadSubmissionRow
	for rows.Next() {
		var r SubleadSubmissionRow
		var rev int
		var createdStr string
		var revAt sql.NullString
		if err := rows.Scan(
			&r.ID, &r.TaskID, &r.Attempt, &r.Round, &r.AgentRole, &r.ProviderID,
			&r.BaselineCommit, &r.CanonicalSHA256, &r.PayloadJSON, &rev, &r.LeaseToken, &createdStr, &revAt,
		); err != nil {
			return nil, err
		}
		r.Revealed = rev != 0
		if !r.Revealed {
			r.PayloadJSON = "" // Strict blind barrier before both peers commit.
		}
		r.CreatedAt, _ = parseTime(createdStr)
		r.RevealedAt, _ = parseNullTime(revAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListSubmissions returns all Sublead submissions for a task, strictly redacting unrevealed payloads.
func (s *SQLiteStore) ListSubmissions(ctx context.Context, taskID string) ([]SubleadSubmissionRow, error) {
	return querySubmissionsTx(ctx, s.db, taskID, -1, -1, false)
}

// ListRoundSubmissions returns submissions for a specific (taskID, attempt, round), strictly redacting unrevealed payloads.
func (s *SQLiteStore) ListRoundSubmissions(ctx context.Context, taskID string, attempt, round int) ([]SubleadSubmissionRow, error) {
	return querySubmissionsTx(ctx, s.db, taskID, attempt, round, true)
}

// SaveDebateRoundFenced persists a structured debate round record fenced by leaseToken.
func (s *SQLiteStore) SaveDebateRoundFenced(ctx context.Context, leaseToken int64, taskID string, attempt, round int, roundJSON string) error {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	task, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if task.LeaseToken != leaseToken || leaseToken <= 0 {
		return ErrStaleLease
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO debate_rounds (task_id, attempt, round, round_json, lease_token, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id, attempt, round) DO UPDATE SET
		   round_json = excluded.round_json,
		   lease_token = excluded.lease_token`,
		taskID, attempt, round, roundJSON, leaseToken, formatTime(now),
	); err != nil {
		return err
	}
	return tx.Commit()
}

// ListDebateRounds returns raw JSON debate rounds for (taskID, attempt) ordered by round.
func (s *SQLiteStore) ListDebateRounds(ctx context.Context, taskID string, attempt int) ([]string, error) {
	query := `SELECT round_json FROM debate_rounds WHERE task_id = ?`
	args := []any{taskID}
	if attempt >= 0 {
		query += ` AND attempt = ?`
		args = append(args, attempt)
	}
	query += ` ORDER BY attempt ASC, round ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveSynthesizedPlanFenced persists the validated plan, resolution decision, and binds tasks.synthesized_plan_hash.
func (s *SQLiteStore) SaveSynthesizedPlanFenced(ctx context.Context, leaseToken int64, taskID string, attempt int, planID, baselineCommit, planSHA256, planJSON, decisionJSON string, validated bool) error {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	task, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if task.LeaseToken != leaseToken || leaseToken <= 0 {
		return ErrStaleLease
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO synthesized_plans (task_id, attempt, plan_id, baseline_commit, plan_sha256, plan_json, decision_json, validated, lease_token, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id, attempt) DO UPDATE SET
		   plan_id = excluded.plan_id,
		   baseline_commit = excluded.baseline_commit,
		   plan_sha256 = excluded.plan_sha256,
		   plan_json = excluded.plan_json,
		   decision_json = excluded.decision_json,
		   validated = excluded.validated,
		   lease_token = excluded.lease_token`,
		taskID, attempt, planID, baselineCommit, planSHA256, planJSON, decisionJSON, boolToInt(validated), leaseToken, formatTime(now),
	); err != nil {
		return err
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE tasks SET synthesized_plan_hash = ?, updated_at = ? WHERE id = ? AND lease_token = ?`,
		planSHA256, formatTime(now), taskID, leaseToken,
	); err != nil {
		return err
	}

	return tx.Commit()
}

// GetLatestSynthesizedPlan retrieves the latest synthesized plan and resolution decision for a task.
func (s *SQLiteStore) GetLatestSynthesizedPlan(ctx context.Context, taskID string) (planJSON, decisionJSON, planSHA256 string, validated bool, err error) {
	var valInt int
	err = s.db.QueryRowContext(
		ctx,
		`SELECT plan_json, decision_json, plan_sha256, validated
		 FROM synthesized_plans WHERE task_id = ? ORDER BY attempt DESC LIMIT 1`,
		taskID,
	).Scan(&planJSON, &decisionJSON, &planSHA256, &valInt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", "", false, ErrNotFound
		}
		return "", "", "", false, err
	}
	return planJSON, decisionJSON, planSHA256, valInt != 0, nil
}

// GetValidatedSynthesizedPlanByHash retrieves a validated synthesized plan by task ID and plan SHA-256 hash.
func (s *SQLiteStore) GetValidatedSynthesizedPlanByHash(ctx context.Context, taskID, planSHA256 string) (attempt int, planJSON string, err error) {
	if planSHA256 == "" {
		return 0, "", ErrNotFound
	}
	err = s.db.QueryRowContext(
		ctx,
		`SELECT attempt, plan_json
		 FROM synthesized_plans WHERE task_id = ? AND plan_sha256 = ? AND validated = 1 ORDER BY attempt DESC LIMIT 1`,
		taskID, planSHA256,
	).Scan(&attempt, &planJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", ErrNotFound
		}
		return 0, "", err
	}
	return attempt, planJSON, nil
}

// UpsertDebateTelemetry persists structured P2 research telemetry for an attempt.
func (s *SQLiteStore) UpsertDebateTelemetry(ctx context.Context, taskID string, attempt int, telemetryJSON string) error {
	now := s.now()
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO debate_telemetry (task_id, attempt, telemetry_json, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(task_id, attempt) DO UPDATE SET
		   telemetry_json = excluded.telemetry_json,
		   updated_at = excluded.updated_at`,
		taskID, attempt, telemetryJSON, formatTime(now),
	)
	return err
}

// GetLatestDebateTelemetry returns the latest recorded P2 telemetry JSON for a task.
func (s *SQLiteStore) GetLatestDebateTelemetry(ctx context.Context, taskID string) (string, error) {
	var raw string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT telemetry_json FROM debate_telemetry WHERE task_id = ? ORDER BY attempt DESC LIMIT 1`,
		taskID,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return raw, nil
}

// AcceptVerificationAndGateFenced atomically binds ledgers, approval gate record, and completion/awaiting state
// under the worker's monotonic lease_token fence.
func (s *SQLiteStore) AcceptVerificationAndGateFenced(ctx context.Context, leaseToken int64, taskID string, needApproval bool, approval domain.ApprovalRecord, tl domain.TaskLedger, pl domain.ProgressLedger) (domain.Task, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, err
	}
	defer func() { _ = tx.Rollback() }()

	t, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if t.LeaseToken != leaseToken || leaseToken <= 0 {
		return domain.Task{}, ErrStaleLease
	}

	nextState := domain.StateCompleted
	if needApproval {
		nextState = domain.StateAwaitingApproval
	}
	if err := domain.ValidateTransition(t.State, nextState); err != nil {
		return domain.Task{}, err
	}

	if err := upsertLedgersTx(ctx, tx, tl, pl, now); err != nil {
		return domain.Task{}, err
	}

	if needApproval {
		if approval.ID == "" {
			approval.ID = "appr-" + uuid.NewString()[:8]
		}
		if approval.Status == "" {
			approval.Status = domain.ApprovalPending
		}
		approval.TaskID = taskID
		approval.LeaseToken = leaseToken
		approval.CreatedAt = now
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO approvals (id, task_id, gate_type, status, baseline_commit, artifact_hash, plan_hash, lease_token, requested_by, decided_by, reason, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			approval.ID, approval.TaskID, approval.GateType, string(approval.Status),
			approval.BaselineCommit, approval.ArtifactHash, approval.PlanHash, approval.LeaseToken,
			approval.RequestedBy, approval.DecidedBy, approval.Reason, formatTime(now),
		); err != nil {
			return domain.Task{}, err
		}
	}

	prevState := t.State
	t.State = nextState
	t.UpdatedAt = now
	t.LeaseOwner = ""
	t.LeaseExpiresAt = nil
	if nextState == domain.StateCompleted {
		t.CompletedAt = &now
		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return domain.Task{}, err
		}
		t.LeaseToken = nextTok
	}

	rows, err := updateTaskFieldsTx(ctx, tx, t, &leaseToken)
	if err != nil {
		return domain.Task{}, err
	}
	if rows == 0 {
		return domain.Task{}, ErrStaleLease
	}

	payload, _ := json.Marshal(map[string]any{
		"from":        prevState,
		"to":          t.State,
		"lease_token": leaseToken,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      t.ID,
		ProjectID:   t.ProjectID,
		Type:        "task.state_changed",
		Actor:       "policy",
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Task{}, err
	}
	s.broadcast(ev)
	return t, nil
}

// ApproveTaskBound atomically verifies a pending ApprovalRecord, commit baseline, and artifact hash
// before marking the task COMPLETED and bumping its fencing token.
func (s *SQLiteStore) ApproveTaskBound(ctx context.Context, taskID, expectedBaselineCommit, expectedArtifactHash, actor, reason string) (domain.Task, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, err
	}
	defer func() { _ = tx.Rollback() }()

	t, err := getTaskTx(ctx, tx, taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if t.State != domain.StateAwaitingApproval {
		return domain.Task{}, fmt.Errorf("task %s is in state %s, expected AWAITING_APPROVAL", taskID, t.State)
	}

	var appr domain.ApprovalRecord
	var createdStr string
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, task_id, gate_type, status, baseline_commit, artifact_hash, plan_hash, lease_token, requested_by, created_at
		 FROM approvals WHERE task_id = ? AND status = ? ORDER BY created_at DESC LIMIT 1`,
		taskID, string(domain.ApprovalPending),
	).Scan(&appr.ID, &appr.TaskID, &appr.GateType, &appr.Status, &appr.BaselineCommit, &appr.ArtifactHash, &appr.PlanHash, &appr.LeaseToken, &appr.RequestedBy, &createdStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Task{}, fmt.Errorf("%w: no pending approval gate record for task %s", ErrNotFound, taskID)
		}
		return domain.Task{}, err
	}

	if appr.BaselineCommit != "" && t.BaselineCommit != "" && appr.BaselineCommit != t.BaselineCommit {
		return domain.Task{}, fmt.Errorf("%w: approval baseline %s != task baseline %s", ErrApprovalMismatch, appr.BaselineCommit, t.BaselineCommit)
	}
	if expectedBaselineCommit != "" && expectedBaselineCommit != t.BaselineCommit {
		return domain.Task{}, fmt.Errorf("%w: expected commit %s != task baseline %s", ErrApprovalMismatch, expectedBaselineCommit, t.BaselineCommit)
	}
	if expectedArtifactHash != "" && expectedArtifactHash != appr.ArtifactHash {
		return domain.Task{}, fmt.Errorf("%w: expected artifact hash %s != bound approval artifact %s", ErrApprovalMismatch, expectedArtifactHash, appr.ArtifactHash)
	}

	if appr.PlanHash != "" && t.SynthesizedPlanHash != "" && appr.PlanHash != t.SynthesizedPlanHash {
		return domain.Task{}, fmt.Errorf("%w: approval plan hash %s != task plan hash %s", ErrApprovalMismatch, appr.PlanHash, t.SynthesizedPlanHash)
	}

	// Verify latest recorded evidence is unblocked, passing, and matches bound artifact and plan hashes when present.
	if appr.ArtifactHash != "" {
		var latestEvHash, latestPlanHash string
		var verifiedInt, blockedInt int
		evErr := tx.QueryRowContext(
			ctx,
			`SELECT artifact_hash, verified, blocked, plan_hash FROM evidence WHERE task_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`,
			taskID,
		).Scan(&latestEvHash, &verifiedInt, &blockedInt, &latestPlanHash)
		if evErr != nil || blockedInt != 0 || verifiedInt == 0 || latestEvHash != appr.ArtifactHash {
			return domain.Task{}, fmt.Errorf("%w: bound artifact hash %s is not corroborated by latest passing verification evidence", ErrApprovalMismatch, appr.ArtifactHash)
		}
		if appr.PlanHash != "" && latestPlanHash != "" && latestPlanHash != appr.PlanHash {
			return domain.Task{}, fmt.Errorf("%w: latest evidence plan hash %s != approval plan hash %s", ErrApprovalMismatch, latestPlanHash, appr.PlanHash)
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE approvals SET status = ?, decided_by = ?, reason = ?, decided_at = ? WHERE id = ?`,
		string(domain.ApprovalApproved), actor, reason, formatTime(now), appr.ID,
	); err != nil {
		return domain.Task{}, err
	}

	nextTok, err := nextLeaseTokenTx(ctx, tx)
	if err != nil {
		return domain.Task{}, err
	}
	prevState := t.State
	t.State = domain.StateCompleted
	t.LeaseToken = nextTok
	t.LeaseOwner = ""
	t.LeaseExpiresAt = nil
	t.UpdatedAt = now
	t.CompletedAt = &now

	if _, err := updateTaskFieldsTx(ctx, tx, t, nil); err != nil {
		return domain.Task{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"from":            prevState,
		"to":              t.State,
		"baseline_commit": appr.BaselineCommit,
		"artifact_hash":   appr.ArtifactHash,
		"reason":          reason,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      t.ID,
		ProjectID:   t.ProjectID,
		Type:        "task.state_changed",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.Task{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Task{}, err
	}
	s.broadcast(ev)
	return t, nil
}
