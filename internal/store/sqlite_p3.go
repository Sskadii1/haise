package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/google/uuid"
)

const childTaskSelectCols = `id, parent_task_id, parent_attempt, plan_task_id, title, module, approved_plan_hash, baseline_commit,
	dependency_candidate_base, expected_interfaces_json, acceptance_criteria_json, authorized_scope_json,
	verify_command, resource_request_json, execution_permissions_json, target_node_id, provider_id, account_id,
	assigned_worker_id, assigned_worker_role, priority, max_retries, retry_count, max_rework_cycles, rework_count,
	budget_seconds, state, current_attempt, lease_owner, lease_token, lease_expires_at,
	workspace_id, workspace_path, artifact_id, artifact_hash, diff_hash, integrated_commit,
	result_json, conflict_report_json, rework_feedback_json, mast_failure_code, error_message,
	queued_at, started_at, completed_at, created_at, updated_at`

func scanChildTask(scanner interface{ Scan(dest ...any) error }) (domain.ChildTask, error) {
	var c domain.ChildTask
	var expIfacesJSON, accCritJSON, scopeJSON, resReqJSON, permsJSON, reworkJSON string
	var leaseExpStr, queuedStr, startedStr, completedStr sql.NullString
	var createdStr, updatedStr string

	err := scanner.Scan(
		&c.ID, &c.ParentTaskID, &c.ParentAttempt, &c.PlanTaskID, &c.Title, &c.Module,
		&c.ApprovedPlanHash, &c.BaselineCommit, &c.DependencyCandidateBase,
		&expIfacesJSON, &accCritJSON, &scopeJSON, &c.VerifyCommand, &resReqJSON, &permsJSON,
		&c.TargetNodeID, &c.ProviderID, &c.AccountID, &c.AssignedWorkerID, &c.AssignedWorkerRole,
		&c.Priority, &c.MaxRetries, &c.RetryCount, &c.MaxReworkCycles, &c.ReworkCount,
		&c.BudgetSeconds, &c.State, &c.CurrentAttempt, &c.LeaseOwner, &c.LeaseToken, &leaseExpStr,
		&c.WorkspaceID, &c.WorkspacePath, &c.ArtifactID, &c.ArtifactHash, &c.DiffHash, &c.IntegratedCommit,
		&c.ResultJSON, &c.ConflictReportJSON, &reworkJSON, &c.MASTFailureCode, &c.ErrorMessage,
		&queuedStr, &startedStr, &completedStr, &createdStr, &updatedStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ChildTask{}, ErrNotFound
		}
		return domain.ChildTask{}, err
	}
	_ = json.Unmarshal([]byte(expIfacesJSON), &c.ExpectedInterfaces)
	_ = json.Unmarshal([]byte(accCritJSON), &c.AcceptanceCriteria)
	_ = json.Unmarshal([]byte(scopeJSON), &c.AuthorizedScope)
	_ = json.Unmarshal([]byte(resReqJSON), &c.ResourceRequest)
	_ = json.Unmarshal([]byte(permsJSON), &c.ExecutionPermissions)
	_ = json.Unmarshal([]byte(reworkJSON), &c.ReworkFeedback)
	if c.LeaseExpiresAt, err = parseNullTime(leaseExpStr); err != nil {
		return domain.ChildTask{}, err
	}
	if c.QueuedAt, err = parseNullTime(queuedStr); err != nil {
		return domain.ChildTask{}, err
	}
	if c.StartedAt, err = parseNullTime(startedStr); err != nil {
		return domain.ChildTask{}, err
	}
	if c.CompletedAt, err = parseNullTime(completedStr); err != nil {
		return domain.ChildTask{}, err
	}
	if c.CreatedAt, err = parseTime(createdStr); err != nil {
		return domain.ChildTask{}, err
	}
	if c.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return domain.ChildTask{}, err
	}
	return c, nil
}

func loadChildDepsTx(ctx context.Context, tx *sql.Tx, childID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT depends_on_child_id FROM child_task_dependencies WHERE child_task_id = ? ORDER BY depends_on_child_id ASC`, childID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deps []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		deps = append(deps, d)
	}
	return deps, rows.Err()
}

func (s *SQLiteStore) attachChildDeps(ctx context.Context, list []domain.ChildTask) ([]domain.ChildTask, error) {
	for i := range list {
		rows, err := s.db.QueryContext(ctx, `SELECT depends_on_child_id FROM child_task_dependencies WHERE child_task_id = ? ORDER BY depends_on_child_id ASC`, list[i].ID)
		if err != nil {
			return nil, err
		}
		var deps []string
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				_ = rows.Close()
				return nil, err
			}
			deps = append(deps, d)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		list[i].Dependencies = deps
	}
	return list, nil
}

func getChildTaskTx(ctx context.Context, tx *sql.Tx, childID string) (domain.ChildTask, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+childTaskSelectCols+` FROM child_tasks WHERE id = ?`, childID)
	c, err := scanChildTask(row)
	if err != nil {
		return domain.ChildTask{}, err
	}
	c.Dependencies, err = loadChildDepsTx(ctx, tx, childID)
	if err != nil {
		return domain.ChildTask{}, err
	}
	return c, nil
}

func updateChildTaskTx(ctx context.Context, tx *sql.Tx, c domain.ChildTask, whereLeaseToken *int64) (int64, error) {
	var leaseExp, queuedAt, startedAt, completedAt any
	if c.LeaseExpiresAt != nil {
		leaseExp = formatTime(*c.LeaseExpiresAt)
	}
	if c.QueuedAt != nil {
		queuedAt = formatTime(*c.QueuedAt)
	}
	if c.StartedAt != nil {
		startedAt = formatTime(*c.StartedAt)
	}
	if c.CompletedAt != nil {
		completedAt = formatTime(*c.CompletedAt)
	}
	reworkJSON, _ := json.Marshal(c.ReworkFeedback)
	scopeJSON, _ := json.Marshal(c.AuthorizedScope)
	resReqJSON, _ := json.Marshal(c.ResourceRequest)
	permsJSON, _ := json.Marshal(c.ExecutionPermissions)

	query := `UPDATE child_tasks SET
		dependency_candidate_base = ?, authorized_scope_json = ?, resource_request_json = ?, execution_permissions_json = ?,
		target_node_id = ?, assigned_worker_id = ?, assigned_worker_role = ?,
		retry_count = ?, rework_count = ?, state = ?, current_attempt = ?,
		lease_owner = ?, lease_token = ?, lease_expires_at = ?,
		workspace_id = ?, workspace_path = ?, artifact_id = ?, artifact_hash = ?, diff_hash = ?, integrated_commit = ?,
		result_json = ?, conflict_report_json = ?, rework_feedback_json = ?, mast_failure_code = ?, error_message = ?,
		queued_at = ?, started_at = ?, completed_at = ?, updated_at = ?
		WHERE id = ?`
	args := []any{
		c.DependencyCandidateBase, string(scopeJSON), string(resReqJSON), string(permsJSON),
		c.TargetNodeID, string(c.AssignedWorkerID), string(c.AssignedWorkerRole),
		c.RetryCount, c.ReworkCount, string(c.State), c.CurrentAttempt,
		c.LeaseOwner, c.LeaseToken, leaseExp,
		c.WorkspaceID, c.WorkspacePath, c.ArtifactID, c.ArtifactHash, c.DiffHash, c.IntegratedCommit,
		c.ResultJSON, c.ConflictReportJSON, string(reworkJSON), c.MASTFailureCode, c.ErrorMessage,
		queuedAt, startedAt, completedAt, formatTime(c.UpdatedAt), c.ID,
	}
	if whereLeaseToken != nil {
		query += ` AND lease_token = ?`
		args = append(args, *whereLeaseToken)
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func validateRelScopeEntries(scope []string) error {
	for _, entry := range scope {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			return fmt.Errorf("%w: empty scope path entry", ErrUnauthorizedScope)
		}
		clean := path.Clean(trimmed)
		if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(trimmed, '\\') {
			return fmt.Errorf("%w: invalid authorized scope path %q", ErrUnauthorizedScope, entry)
		}
		if clean == ".git" || strings.HasPrefix(clean, ".git/") {
			return fmt.Errorf("%w: forbidden .git scope path %q", ErrUnauthorizedScope, entry)
		}
	}
	return nil
}

func validateChildDAGInput(children []domain.ChildTask) error {
	byPlanID := make(map[string]domain.ChildTask, len(children))
	for _, c := range children {
		planID := strings.TrimSpace(c.PlanTaskID)
		if planID == "" {
			return fmt.Errorf("%w: plan_task_id cannot be empty", ErrMissingDependency)
		}
		if _, dup := byPlanID[planID]; dup {
			return fmt.Errorf("%w: duplicate plan_task_id %q", ErrAlreadyExists, planID)
		}
		if err := validateRelScopeEntries(c.AuthorizedScope); err != nil {
			return err
		}
		byPlanID[planID] = c
	}

	// Verify dependency references exist and check for self-dependencies + 3-color DFS cycles.
	for _, c := range children {
		for _, dep := range c.Dependencies {
			if dep == c.PlanTaskID || dep == c.ID {
				return fmt.Errorf("%w: self-dependency on %s", ErrDependencyCycle, c.PlanTaskID)
			}
			if _, ok := byPlanID[dep]; !ok {
				return fmt.Errorf("%w: child %q depends on unknown task %q", ErrMissingDependency, c.PlanTaskID, dep)
			}
		}
	}
	color := make(map[string]int, len(children))
	var visit func(string) error
	visit = func(id string) error {
		switch color[id] {
		case 1:
			return fmt.Errorf("%w: cycle involving %q", ErrDependencyCycle, id)
		case 2:
			return nil
		}
		color[id] = 1
		for _, dep := range byPlanID[id].Dependencies {
			if err := visit(dep); err != nil {
				return err
			}
		}
		color[id] = 2
		return nil
	}
	for _, c := range children {
		if err := visit(c.PlanTaskID); err != nil {
			return err
		}
	}
	return nil
}

// MaterializeChildGraph validates DAG integrity and persists durable child tasks idempotently for (parentTaskID, parentAttempt).
func (s *SQLiteStore) MaterializeChildGraph(ctx context.Context, parentTaskID string, parentAttempt int, children []domain.ChildTask) ([]domain.ChildTask, error) {
	if parentTaskID == "" || parentAttempt <= 0 || len(children) == 0 {
		return nil, errors.New("parent_task_id, positive parent_attempt, and at least one child are required")
	}
	if err := validateChildDAGInput(children); err != nil {
		return nil, err
	}

	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Idempotent check: if children for (parent_task_id, parent_attempt) already exist, return them cleanly.
	var existingCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM child_tasks WHERE parent_task_id = ? AND parent_attempt = ?`, parentTaskID, parentAttempt).Scan(&existingCount); err != nil {
		return nil, err
	}
	if existingCount > 0 {
		_ = tx.Rollback()
		return s.ListChildTasks(ctx, parentTaskID, parentAttempt)
	}

	planToChildID := make(map[string]string, len(children))
	prepared := make([]domain.ChildTask, len(children))
	for i, c := range children {
		if c.ID == "" {
			c.ID = "ch-" + uuid.NewString()[:8]
		}
		c.ParentTaskID = parentTaskID
		c.ParentAttempt = parentAttempt
		if c.BudgetSeconds <= 0 {
			c.BudgetSeconds = 300
		}
		if c.MaxRetries <= 0 {
			c.MaxRetries = 2
		}
		if c.MaxReworkCycles <= 0 {
			c.MaxReworkCycles = 2
		}
		if c.ResourceRequest.WorkloadClass == "" {
			c.ResourceRequest.WorkloadClass = "cpu"
		}
		if len(c.Dependencies) == 0 {
			c.State = domain.ChildQueued
			qNow := now
			c.QueuedAt = &qNow
		} else {
			c.State = domain.ChildPending
		}
		c.CreatedAt = now
		c.UpdatedAt = now
		planToChildID[c.PlanTaskID] = c.ID
		prepared[i] = c
	}

	for _, c := range prepared {
		expIfacesJSON, _ := json.Marshal(c.ExpectedInterfaces)
		accCritJSON, _ := json.Marshal(c.AcceptanceCriteria)
		scopeJSON, _ := json.Marshal(c.AuthorizedScope)
		resReqJSON, _ := json.Marshal(c.ResourceRequest)
		permsJSON, _ := json.Marshal(c.ExecutionPermissions)
		reworkJSON, _ := json.Marshal(c.ReworkFeedback)
		var queuedAt any
		if c.QueuedAt != nil {
			queuedAt = formatTime(*c.QueuedAt)
		}

		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO child_tasks (
				id, parent_task_id, parent_attempt, plan_task_id, title, module, approved_plan_hash, baseline_commit,
				dependency_candidate_base, expected_interfaces_json, acceptance_criteria_json, authorized_scope_json,
				verify_command, resource_request_json, execution_permissions_json, target_node_id, provider_id, account_id,
				assigned_worker_id, assigned_worker_role, priority, max_retries, retry_count, max_rework_cycles, rework_count,
				budget_seconds, state, current_attempt, lease_owner, lease_token,
				workspace_id, workspace_path, artifact_id, artifact_hash, diff_hash, integrated_commit,
				result_json, conflict_report_json, rework_feedback_json, mast_failure_code, error_message,
				queued_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 0, ?, ?, 0, '', 0, '', '', '', '', '', '', '', '', ?, '', '', ?, ?, ?)`,
			c.ID, c.ParentTaskID, c.ParentAttempt, c.PlanTaskID, c.Title, c.Module, c.ApprovedPlanHash, c.BaselineCommit,
			string(expIfacesJSON), string(accCritJSON), string(scopeJSON),
			c.VerifyCommand, string(resReqJSON), string(permsJSON), c.TargetNodeID, c.ProviderID, c.AccountID,
			string(c.AssignedWorkerID), string(c.AssignedWorkerRole), c.Priority, c.MaxRetries, c.MaxReworkCycles,
			c.BudgetSeconds, string(c.State), string(reworkJSON), queuedAt, formatTime(now), formatTime(now),
		)
		if err != nil {
			return nil, fmt.Errorf("insert child task %s: %w", c.PlanTaskID, err)
		}
	}

	for _, c := range prepared {
		for _, depPlanID := range c.Dependencies {
			depChildID := planToChildID[depPlanID]
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO child_task_dependencies (child_task_id, depends_on_child_id) VALUES (?, ?)`,
				c.ID, depChildID,
			); err != nil {
				return nil, fmt.Errorf("insert child dep %s -> %s: %w", c.PlanTaskID, depPlanID, err)
			}
		}
	}

	payload, _ := json.Marshal(map[string]any{
		"parent_attempt": parentAttempt,
		"child_count":    len(prepared),
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      parentTaskID,
		Type:        "p3.child_graph_materialized",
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
	return s.ListChildTasks(ctx, parentTaskID, parentAttempt)
}

// ListChildTasks returns all durable child tasks for a parent task (optionally filtered by parentAttempt if > 0).
func (s *SQLiteStore) ListChildTasks(ctx context.Context, parentTaskID string, parentAttempt int) ([]domain.ChildTask, error) {
	query := `SELECT ` + childTaskSelectCols + ` FROM child_tasks WHERE parent_task_id = ?`
	args := []any{parentTaskID}
	if parentAttempt > 0 {
		query += ` AND parent_attempt = ?`
		args = append(args, parentAttempt)
	}
	query += ` ORDER BY priority DESC, created_at ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.ChildTask
	for rows.Next() {
		c, err := scanChildTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.attachChildDeps(ctx, out)
}

// GetChildTask returns a single durable child task and its direct upstream child IDs.
func (s *SQLiteStore) GetChildTask(ctx context.Context, childID string) (domain.ChildTask, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+childTaskSelectCols+` FROM child_tasks WHERE id = ?`, childID)
	c, err := scanChildTask(row)
	if err != nil {
		return domain.ChildTask{}, err
	}
	attached, err := s.attachChildDeps(ctx, []domain.ChildTask{c})
	if err != nil {
		return domain.ChildTask{}, err
	}
	return attached[0], nil
}

// PromoteReadyChildTasks promotes PENDING child tasks whose dependencies are ALL COMPLETED to QUEUED.
func (s *SQLiteStore) PromoteReadyChildTasks(ctx context.Context, parentTaskID string, parentAttempt int) ([]domain.ChildTask, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	promoQuery := `SELECT ` + childTaskSelectCols + ` FROM child_tasks c
		 WHERE c.parent_task_id = ?`
	promoArgs := []any{parentTaskID}
	if parentAttempt > 0 {
		promoQuery += ` AND c.parent_attempt = ?`
		promoArgs = append(promoArgs, parentAttempt)
	}
	promoQuery += ` AND c.state IN (?, ?)
		   AND NOT EXISTS (
		     SELECT 1 FROM child_task_dependencies d
		     JOIN child_tasks dep ON d.depends_on_child_id = dep.id
		     WHERE d.child_task_id = c.id AND dep.state != ?
		   )`
	promoArgs = append(promoArgs, string(domain.ChildPending), string(domain.ChildReady), string(domain.ChildCompleted))
	rows, err := tx.QueryContext(ctx, promoQuery, promoArgs...)
	if err != nil {
		return nil, err
	}
	var toPromote []domain.ChildTask
	for rows.Next() {
		c, err := scanChildTask(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		toPromote = append(toPromote, c)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var promoted []domain.ChildTask
	for _, c := range toPromote {
		c.State = domain.ChildQueued
		if c.QueuedAt == nil {
			q := now
			c.QueuedAt = &q
		}
		c.UpdatedAt = now
		if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
			return nil, err
		}
		promoted = append(promoted, c)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.attachChildDeps(ctx, promoted)
}

// ListReadyChildTasks returns QUEUED child tasks whose upstream dependencies are ALL COMPLETED (optionally filtered by parentAttempt if > 0).
func (s *SQLiteStore) ListReadyChildTasks(ctx context.Context, parentTaskID string, parentAttempt int) ([]domain.ChildTask, error) {
	if _, err := s.PromoteReadyChildTasks(ctx, parentTaskID, parentAttempt); err != nil {
		return nil, err
	}
	readyQuery := `SELECT ` + childTaskSelectCols + ` FROM child_tasks c
		 WHERE c.parent_task_id = ?`
	readyArgs := []any{parentTaskID}
	if parentAttempt > 0 {
		readyQuery += ` AND c.parent_attempt = ?`
		readyArgs = append(readyArgs, parentAttempt)
	}
	readyQuery += ` AND c.state = ?
		   AND NOT EXISTS (
		     SELECT 1 FROM child_task_dependencies d
		     JOIN child_tasks dep ON d.depends_on_child_id = dep.id
		     WHERE d.child_task_id = c.id AND dep.state != ?
		   )
		 ORDER BY c.priority DESC, c.created_at ASC, c.id ASC`
	readyArgs = append(readyArgs, string(domain.ChildQueued), string(domain.ChildCompleted))
	rows, err := s.db.QueryContext(ctx, readyQuery, readyArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.ChildTask
	for rows.Next() {
		c, err := scanChildTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.attachChildDeps(ctx, out)
}

// AcquireChildLease claims a ready QUEUED child task with a globally monotonic fencing lease token.
func (s *SQLiteStore) AcquireChildLease(
	ctx context.Context,
	childID, ownerID string,
	workerID domain.AgentRole,
	workerRole domain.WorkerRole,
	ttl time.Duration,
	candidateBaseSHA string,
) (domain.ChildTask, error) {
	if ownerID == "" {
		return domain.ChildTask{}, errors.New("ownerID is required")
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ChildTask{}, err
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getChildTaskTx(ctx, tx, childID)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if domain.IsChildTerminal(c.State) {
		return domain.ChildTask{}, fmt.Errorf("cannot acquire lease on terminal child %s (%s)", c.ID, c.State)
	}
	if c.LeaseOwner != "" && c.LeaseExpiresAt != nil && c.LeaseExpiresAt.After(now) {
		return domain.ChildTask{}, fmt.Errorf("%w: child %s held by %s", ErrLeaseHeld, c.ID, c.LeaseOwner)
	}
	// Verify dependencies are all COMPLETED before starting execution.
	var uncompDeps int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM child_task_dependencies d JOIN child_tasks dep ON d.depends_on_child_id = dep.id WHERE d.child_task_id = ? AND dep.state != ?`,
		c.ID, string(domain.ChildCompleted),
	).Scan(&uncompDeps); err != nil {
		return domain.ChildTask{}, err
	}
	if uncompDeps > 0 {
		return domain.ChildTask{}, fmt.Errorf("%w: child %s has %d incomplete dependencies", ErrMissingDependency, c.ID, uncompDeps)
	}
	if err := domain.ValidateChildTransition(c.State, domain.ChildRunning); err != nil {
		return domain.ChildTask{}, err
	}

	newTok, err := nextLeaseTokenTx(ctx, tx)
	if err != nil {
		return domain.ChildTask{}, err
	}
	exp := now.Add(ttl)
	c.State = domain.ChildRunning
	c.CurrentAttempt++
	c.LeaseOwner = ownerID
	c.LeaseToken = newTok
	c.LeaseExpiresAt = &exp
	c.AssignedWorkerID = workerID
	c.AssignedWorkerRole = workerRole
	if candidateBaseSHA != "" {
		c.DependencyCandidateBase = candidateBaseSHA
	} else if c.DependencyCandidateBase == "" {
		c.DependencyCandidateBase = c.BaselineCommit
	}
	if c.StartedAt == nil {
		st := now
		c.StartedAt = &st
	}
	c.UpdatedAt = now

	if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
		return domain.ChildTask{}, err
	}
	payload, _ := json.Marshal(map[string]any{
		"child_id":     c.ID,
		"plan_task_id": c.PlanTaskID,
		"attempt":      c.CurrentAttempt,
		"worker_id":    workerID,
		"worker_role":  workerRole,
		"lease_token":  newTok,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      c.ParentTaskID,
		Type:        "p3.child_started",
		Actor:       string(workerID),
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ChildTask{}, err
	}
	s.broadcast(ev)
	return c, nil
}

// RenewChildLease extends child task lease expiry iff caller holds the active lease token.
func (s *SQLiteStore) RenewChildLease(ctx context.Context, childID string, leaseToken int64, ttl time.Duration) error {
	now := s.now()
	exp := now.Add(ttl)
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE child_tasks SET lease_expires_at = ?, updated_at = ? WHERE id = ? AND lease_token = ? AND lease_owner != ''`,
		formatTime(exp), formatTime(now), childID, leaseToken,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrStaleLease
	}
	return nil
}

// TransitionChildFenced moves a child task cleanly if leaseToken matches the active monotonic fence.
func (s *SQLiteStore) TransitionChildFenced(ctx context.Context, childID string, leaseToken int64, nextState domain.ChildTaskState, actor string, mutate func(*domain.ChildTask)) (domain.ChildTask, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ChildTask{}, err
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getChildTaskTx(ctx, tx, childID)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if c.LeaseToken != leaseToken || leaseToken <= 0 {
		return domain.ChildTask{}, ErrStaleLease
	}
	if err := domain.ValidateChildTransition(c.State, nextState); err != nil {
		return domain.ChildTask{}, err
	}
	prevState := c.State
	c.State = nextState
	c.UpdatedAt = now
	if mutate != nil {
		mutate(&c)
	}
	if domain.IsChildTerminal(nextState) {
		c.CompletedAt = &now
		c.LeaseOwner = ""
		c.LeaseExpiresAt = nil
		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return domain.ChildTask{}, err
		}
		c.LeaseToken = nextTok
	} else if nextState == domain.ChildQueued || nextState == domain.ChildRetrying || nextState == domain.ChildReworkRequired {
		c.LeaseOwner = ""
		c.LeaseExpiresAt = nil
	}

	rows, err := updateChildTaskTx(ctx, tx, c, &leaseToken)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if rows == 0 {
		return domain.ChildTask{}, ErrStaleLease
	}
	payload, _ := json.Marshal(map[string]any{
		"child_id":     c.ID,
		"plan_task_id": c.PlanTaskID,
		"from":         prevState,
		"to":           c.State,
		"lease_token":  leaseToken,
		"mast_code":    c.MASTFailureCode,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      c.ParentTaskID,
		Type:        "p3.child_state_changed",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ChildTask{}, err
	}
	s.broadcast(ev)
	return c, nil
}

// TransitionChildUnfenced transitions a child task administratively (cancel/retry/rework promote/propagate block).
func (s *SQLiteStore) TransitionChildUnfenced(ctx context.Context, childID string, nextState domain.ChildTaskState, actor, reason string, mutate func(*domain.ChildTask)) (domain.ChildTask, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ChildTask{}, err
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getChildTaskTx(ctx, tx, childID)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if err := domain.ValidateChildTransition(c.State, nextState); err != nil {
		return domain.ChildTask{}, err
	}
	prevState := c.State
	c.State = nextState
	c.UpdatedAt = now
	if mutate != nil {
		mutate(&c)
	}
	if nextState == domain.ChildCancelled || nextState == domain.ChildQueued || domain.IsChildTerminal(nextState) {
		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return domain.ChildTask{}, err
		}
		c.LeaseToken = nextTok
		c.LeaseOwner = ""
		c.LeaseExpiresAt = nil
	}
	if domain.IsChildTerminal(nextState) {
		c.CompletedAt = &now
	}
	if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
		return domain.ChildTask{}, err
	}
	payload, _ := json.Marshal(map[string]any{
		"child_id":     c.ID,
		"plan_task_id": c.PlanTaskID,
		"from":         prevState,
		"to":           c.State,
		"reason":       reason,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      c.ParentTaskID,
		Type:        "p3.child_state_changed",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.ChildTask{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ChildTask{}, err
	}
	s.broadcast(ev)
	return c, nil
}

func childTaskSelectColsPrefixed(alias string) string {
	parts := strings.Split(childTaskSelectCols, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		col := strings.TrimSpace(p)
		if col != "" {
			out = append(out, alias+"."+col)
		}
	}
	return strings.Join(out, ", ")
}

// PropagateDependencyFailure marks downstream transitive dependents BLOCKED_DEPENDENCY when an upstream dependency fails/escalates/cancels.
func (s *SQLiteStore) PropagateDependencyFailure(ctx context.Context, parentTaskID string, parentAttempt int) ([]domain.ChildTask, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	cCols := childTaskSelectColsPrefixed("c")
	var blocked []domain.ChildTask
	changed := true
	for changed {
		changed = false
		rows, err := tx.QueryContext(
			ctx,
			`SELECT DISTINCT `+cCols+`
			 FROM child_tasks c
			 JOIN child_task_dependencies d ON d.child_task_id = c.id
			 JOIN child_tasks dep ON d.depends_on_child_id = dep.id
			 WHERE c.parent_task_id = ? AND c.parent_attempt = ?
			   AND c.state IN (?, ?, ?, ?)
			   AND dep.state IN (?, ?, ?, ?)`,
			parentTaskID, parentAttempt,
			string(domain.ChildPending), string(domain.ChildReady), string(domain.ChildQueued), string(domain.ChildRetrying),
			string(domain.ChildFailed), string(domain.ChildBlockedDependency), string(domain.ChildCancelled), string(domain.ChildEscalated),
		)
		if err != nil {
			return nil, err
		}
		var batch []domain.ChildTask
		for rows.Next() {
			c, err := scanChildTask(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			batch = append(batch, c)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, c := range batch {
			nextTok, err := nextLeaseTokenTx(ctx, tx)
			if err != nil {
				return nil, err
			}
			c.State = domain.ChildBlockedDependency
			c.LeaseToken = nextTok
			c.LeaseOwner = ""
			c.LeaseExpiresAt = nil
			c.ErrorMessage = "upstream dependency did not complete"
			c.MASTFailureCode = "DEPENDENCY_FAILED"
			c.CompletedAt = &now
			c.UpdatedAt = now
			if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
				return nil, err
			}
			blocked = append(blocked, c)
			changed = true
		}
	}

	var events []domain.Event
	for _, b := range blocked {
		payload, _ := json.Marshal(map[string]any{
			"child_id":     b.ID,
			"plan_task_id": b.PlanTaskID,
			"to":           b.State,
			"reason":       b.ErrorMessage,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      b.ParentTaskID,
			Type:        "p3.child_blocked",
			Actor:       "control_plane",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, ev := range events {
		s.broadcast(ev)
	}
	return blocked, nil
}

// CreateChildAttempt records the start of an isolated worker execution attempt.
func (s *SQLiteStore) CreateChildAttempt(ctx context.Context, att domain.ChildAttempt) (domain.ChildAttempt, error) {
	if att.ID == "" {
		att.ID = "att-" + uuid.NewString()[:8]
	}
	att.StartedAt = s.now()
	if att.Status == "" {
		att.Status = "RUNNING"
	}
	changedJSON, _ := json.Marshal(att.ChangedFiles)
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO child_attempts (
			id, child_task_id, parent_task_id, attempt_number, worker_id, worker_role, provider_id, account_id, node_id,
			lease_token, workspace_id, workspace_path, base_commit, candidate_base_commit, status, exit_code,
			diff_hash, artifact_path, artifact_hash, changed_files_json, result_json, error_message,
			observed_mem_bytes, queue_wait_ms, duration_ms, started_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		att.ID, att.ChildTaskID, att.ParentTaskID, att.AttemptNumber,
		string(att.WorkerID), string(att.WorkerRole), att.ProviderID, att.AccountID, att.NodeID,
		att.LeaseToken, att.WorkspaceID, att.WorkspacePath, att.BaseCommit, att.CandidateBaseCommit,
		att.Status, att.ExitCode, att.DiffHash, att.ArtifactPath, att.ArtifactHash,
		string(changedJSON), att.ResultJSON, att.ErrorMessage, att.ObservedMemBytes, att.QueueWaitMs, att.DurationMs,
		formatTime(att.StartedAt),
	)
	if err != nil {
		return domain.ChildAttempt{}, err
	}
	return att, nil
}

// CompleteChildAttemptFenced updates a child attempt strictly if the parent child_task lease still matches leaseToken.
func (s *SQLiteStore) CompleteChildAttemptFenced(ctx context.Context, leaseToken int64, att domain.ChildAttempt) error {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getChildTaskTx(ctx, tx, att.ChildTaskID)
	if err != nil {
		return err
	}
	if c.LeaseToken != leaseToken || leaseToken <= 0 {
		return ErrStaleLease
	}

	changedJSON, _ := json.Marshal(att.ChangedFiles)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE child_attempts SET
			status = ?, exit_code = ?, diff_hash = ?, artifact_path = ?, artifact_hash = ?,
			changed_files_json = ?, result_json = ?, error_message = ?,
			observed_mem_bytes = ?, queue_wait_ms = ?, duration_ms = ?, completed_at = ?
		 WHERE id = ? AND child_task_id = ? AND lease_token = ?`,
		att.Status, att.ExitCode, att.DiffHash, att.ArtifactPath, att.ArtifactHash,
		string(changedJSON), att.ResultJSON, att.ErrorMessage,
		att.ObservedMemBytes, att.QueueWaitMs, att.DurationMs, formatTime(now),
		att.ID, att.ChildTaskID, leaseToken,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrStaleLease
	}
	return tx.Commit()
}

// ListChildAttempts returns execution attempt history for a child task.
func (s *SQLiteStore) ListChildAttempts(ctx context.Context, childID string) ([]domain.ChildAttempt, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, child_task_id, parent_task_id, attempt_number, worker_id, worker_role, provider_id, account_id, node_id,
		        lease_token, workspace_id, workspace_path, base_commit, candidate_base_commit, status, exit_code,
		        diff_hash, artifact_path, artifact_hash, changed_files_json, result_json, error_message,
		        observed_mem_bytes, queue_wait_ms, duration_ms, started_at, completed_at
		 FROM child_attempts WHERE child_task_id = ? ORDER BY attempt_number ASC`,
		childID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChildAttempt
	for rows.Next() {
		var a domain.ChildAttempt
		var changedJSON, startedStr string
		var completedStr sql.NullString
		if err := rows.Scan(
			&a.ID, &a.ChildTaskID, &a.ParentTaskID, &a.AttemptNumber,
			&a.WorkerID, &a.WorkerRole, &a.ProviderID, &a.AccountID, &a.NodeID,
			&a.LeaseToken, &a.WorkspaceID, &a.WorkspacePath, &a.BaseCommit, &a.CandidateBaseCommit,
			&a.Status, &a.ExitCode, &a.DiffHash, &a.ArtifactPath, &a.ArtifactHash,
			&changedJSON, &a.ResultJSON, &a.ErrorMessage, &a.ObservedMemBytes, &a.QueueWaitMs, &a.DurationMs,
			&startedStr, &completedStr,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(changedJSON), &a.ChangedFiles)
		a.StartedAt, _ = parseTime(startedStr)
		a.CompletedAt, _ = parseNullTime(completedStr)
		out = append(out, a)
	}
	return out, rows.Err()
}

// EnqueueIntegrationItemFenced enqueues a verified child patch artifact into the serialized integration queue,
// rejecting stale leases or duplicate accepted results for the same child task.
func (s *SQLiteStore) EnqueueIntegrationItemFenced(ctx context.Context, leaseToken int64, item domain.IntegrationItem) (domain.IntegrationItem, error) {
	now := s.now()
	if item.ID == "" {
		item.ID = "int-" + uuid.NewString()[:8]
	}
	item.State = domain.IntegrationQueued
	item.CreatedAt = now
	item.UpdatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.IntegrationItem{}, err
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getChildTaskTx(ctx, tx, item.ChildTaskID)
	if err != nil {
		return domain.IntegrationItem{}, err
	}
	if c.LeaseToken != leaseToken || leaseToken <= 0 || domain.IsChildTerminal(c.State) {
		return domain.IntegrationItem{}, ErrStaleLease
	}

	var acceptedCount int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM integration_queue WHERE child_task_id = ? AND state = ?`,
		item.ChildTaskID, string(domain.IntegrationAccepted),
	).Scan(&acceptedCount); err != nil {
		return domain.IntegrationItem{}, err
	}
	if acceptedCount > 0 {
		return domain.IntegrationItem{}, fmt.Errorf("%w: child task %s already has an ACCEPTED integration item", ErrDuplicateResult, item.ChildTaskID)
	}

	// Also prevent duplicate queued entries for the same child + attempt.
	var sameAttCount int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM integration_queue WHERE child_task_id = ? AND attempt_number = ? AND state IN (?, ?, ?)`,
		item.ChildTaskID, item.AttemptNumber, string(domain.IntegrationQueued), string(domain.IntegrationIntegrating), string(domain.IntegrationVerifying),
	).Scan(&sameAttCount); err != nil {
		return domain.IntegrationItem{}, err
	}
	if sameAttCount > 0 {
		return domain.IntegrationItem{}, fmt.Errorf("%w: attempt %d already queued for integration", ErrDuplicateResult, item.AttemptNumber)
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO integration_queue (
			id, parent_task_id, child_task_id, attempt_id, attempt_number, lease_token, approved_plan_hash,
			candidate_base_commit, integrated_commit, artifact_path, artifact_hash, diff_hash, state,
			conflict_report_json, verification_ev_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, '', '', ?, ?)`,
		item.ID, item.ParentTaskID, item.ChildTaskID, item.AttemptID, item.AttemptNumber, leaseToken,
		item.ApprovedPlanHash, item.CandidateBaseCommit, item.ArtifactPath, item.ArtifactHash, item.DiffHash,
		string(item.State), formatTime(now), formatTime(now),
	); err != nil {
		return domain.IntegrationItem{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"integration_id": item.ID,
		"child_id":       item.ChildTaskID,
		"attempt":        item.AttemptNumber,
		"artifact_hash":  item.ArtifactHash,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      item.ParentTaskID,
		Type:        "p3.integration_queued",
		Actor:       "control_plane",
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.IntegrationItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.IntegrationItem{}, err
	}
	s.broadcast(ev)
	return item, nil
}

// ClaimNextIntegrationItem claims the oldest QUEUED integration item for parentTaskID whose child dependencies are COMPLETED.
func (s *SQLiteStore) ClaimNextIntegrationItem(ctx context.Context, parentTaskID string) (*domain.IntegrationItem, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(
		ctx,
		`SELECT q.id, q.parent_task_id, q.child_task_id, q.attempt_id, q.attempt_number, q.lease_token,
		        q.approved_plan_hash, q.candidate_base_commit, q.integrated_commit, q.artifact_path,
		        q.artifact_hash, q.diff_hash, q.state, q.conflict_report_json, q.verification_ev_id,
		        q.created_at, q.updated_at
		 FROM integration_queue q
		 WHERE q.parent_task_id = ? AND q.state = ?
		   AND NOT EXISTS (
		     SELECT 1 FROM child_task_dependencies d
		     JOIN child_tasks dep ON d.depends_on_child_id = dep.id
		     WHERE d.child_task_id = q.child_task_id AND dep.state != ?
		   )
		 ORDER BY q.created_at ASC
		 LIMIT 1`,
		parentTaskID, string(domain.IntegrationQueued), string(domain.ChildCompleted),
	)
	var item domain.IntegrationItem
	var conflictJSON, createdStr, updatedStr string
	err = row.Scan(
		&item.ID, &item.ParentTaskID, &item.ChildTaskID, &item.AttemptID, &item.AttemptNumber, &item.LeaseToken,
		&item.ApprovedPlanHash, &item.CandidateBaseCommit, &item.IntegratedCommit, &item.ArtifactPath,
		&item.ArtifactHash, &item.DiffHash, &item.State, &conflictJSON, &item.VerificationEvID,
		&createdStr, &updatedStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if conflictJSON != "" {
		var cr domain.ConflictReport
		if json.Unmarshal([]byte(conflictJSON), &cr) == nil {
			item.ConflictReport = &cr
		}
	}
	item.CreatedAt, _ = parseTime(createdStr)
	item.State = domain.IntegrationIntegrating
	item.UpdatedAt = now

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE integration_queue SET state = ?, updated_at = ? WHERE id = ?`,
		string(item.State), formatTime(now), item.ID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &item, nil
}

// UpdateIntegrationItemFenced finalizes or advances an active integration item, checking partial-unique ACCEPTED constraint and fencing.
func (s *SQLiteStore) UpdateIntegrationItemFenced(ctx context.Context, leaseToken int64, item domain.IntegrationItem) error {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if leaseToken > 0 {
		c, err := getChildTaskTx(ctx, tx, item.ChildTaskID)
		if err != nil {
			return err
		}
		if c.LeaseToken != leaseToken {
			return ErrStaleLease
		}
	}

	var conflictJSON string
	if item.ConflictReport != nil {
		b, _ := json.Marshal(item.ConflictReport)
		conflictJSON = string(b)
	}
	_, err = tx.ExecContext(
		ctx,
		`UPDATE integration_queue SET state = ?, integrated_commit = ?, conflict_report_json = ?, verification_ev_id = ?, updated_at = ? WHERE id = ?`,
		string(item.State), item.IntegratedCommit, conflictJSON, item.VerificationEvID, formatTime(now), item.ID,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "idx_integration_accepted_once") {
			return fmt.Errorf("%w: %v", ErrDuplicateResult, err)
		}
		return err
	}
	return tx.Commit()
}

// ListIntegrationQueue returns all integration queue items for a parent task in chronological order.
func (s *SQLiteStore) ListIntegrationQueue(ctx context.Context, parentTaskID string) ([]domain.IntegrationItem, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, parent_task_id, child_task_id, attempt_id, attempt_number, lease_token,
		        approved_plan_hash, candidate_base_commit, integrated_commit, artifact_path,
		        artifact_hash, diff_hash, state, conflict_report_json, verification_ev_id,
		        created_at, updated_at
		 FROM integration_queue WHERE parent_task_id = ? ORDER BY created_at ASC`,
		parentTaskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.IntegrationItem
	for rows.Next() {
		var item domain.IntegrationItem
		var conflictJSON, createdStr, updatedStr string
		if err := rows.Scan(
			&item.ID, &item.ParentTaskID, &item.ChildTaskID, &item.AttemptID, &item.AttemptNumber, &item.LeaseToken,
			&item.ApprovedPlanHash, &item.CandidateBaseCommit, &item.IntegratedCommit, &item.ArtifactPath,
			&item.ArtifactHash, &item.DiffHash, &item.State, &conflictJSON, &item.VerificationEvID,
			&createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		if conflictJSON != "" {
			var cr domain.ConflictReport
			if json.Unmarshal([]byte(conflictJSON), &cr) == nil {
				item.ConflictReport = &cr
			}
		}
		item.CreatedAt, _ = parseTime(createdStr)
		item.UpdatedAt, _ = parseTime(updatedStr)
		out = append(out, item)
	}
	return out, rows.Err()
}

// UpsertIntegrationCheckpoint persists the current candidate repository checkpoint.
func (s *SQLiteStore) UpsertIntegrationCheckpoint(ctx context.Context, cp domain.IntegrationCheckpoint) error {
	cp.UpdatedAt = s.now()
	idsJSON, _ := json.Marshal(cp.IntegratedChildIDs)
	artMapJSON, _ := json.Marshal(cp.IntegratedArtifactMap)
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO integration_checkpoints (parent_task_id, parent_attempt, baseline_commit, candidate_commit, candidate_workspace, integrated_child_ids_json, integrated_artifact_map_json, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(parent_task_id, parent_attempt) DO UPDATE SET
		   baseline_commit = excluded.baseline_commit,
		   candidate_commit = excluded.candidate_commit,
		   candidate_workspace = excluded.candidate_workspace,
		   integrated_child_ids_json = excluded.integrated_child_ids_json,
		   integrated_artifact_map_json = excluded.integrated_artifact_map_json,
		   updated_at = excluded.updated_at`,
		cp.ParentTaskID, cp.ParentAttempt, cp.BaselineCommit, cp.CandidateCommit, cp.CandidateWorkspace,
		string(idsJSON), string(artMapJSON), formatTime(cp.UpdatedAt),
	)
	return err
}

// GetIntegrationCheckpoint retrieves the integration checkpoint for (parentTaskID, parentAttempt).
func (s *SQLiteStore) GetIntegrationCheckpoint(ctx context.Context, parentTaskID string, parentAttempt int) (*domain.IntegrationCheckpoint, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT parent_task_id, parent_attempt, baseline_commit, candidate_commit, candidate_workspace, integrated_child_ids_json, integrated_artifact_map_json, updated_at
		 FROM integration_checkpoints WHERE parent_task_id = ? AND parent_attempt = ?`,
		parentTaskID, parentAttempt,
	)
	var cp domain.IntegrationCheckpoint
	var idsJSON, artMapJSON, ts string
	if err := row.Scan(&cp.ParentTaskID, &cp.ParentAttempt, &cp.BaselineCommit, &cp.CandidateCommit, &cp.CandidateWorkspace, &idsJSON, &artMapJSON, &ts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal([]byte(idsJSON), &cp.IntegratedChildIDs)
	cp.IntegratedArtifactMap = make(map[string]string)
	_ = json.Unmarshal([]byte(artMapJSON), &cp.IntegratedArtifactMap)
	cp.UpdatedAt, _ = parseTime(ts)
	return &cp, nil
}

// UpsertP3Telemetry stores P3 execution graph & resource metrics.
func (s *SQLiteStore) UpsertP3Telemetry(ctx context.Context, tel domain.P3Telemetry) error {
	tel.RecordedAt = s.now()
	raw, err := json.Marshal(tel)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO p3_telemetry (parent_task_id, parent_attempt, telemetry_json, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(parent_task_id, parent_attempt) DO UPDATE SET telemetry_json = excluded.telemetry_json, updated_at = excluded.updated_at`,
		tel.ParentTaskID, tel.ParentAttempt, string(raw), formatTime(tel.RecordedAt),
	)
	return err
}

// GetLatestP3Telemetry returns the newest P3 telemetry record for a task, or nil if absent.
func (s *SQLiteStore) GetLatestP3Telemetry(ctx context.Context, parentTaskID string) (*domain.P3Telemetry, error) {
	var raw string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT telemetry_json FROM p3_telemetry WHERE parent_task_id = ? ORDER BY parent_attempt DESC LIMIT 1`,
		parentTaskID,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var tel domain.P3Telemetry
	if err := json.Unmarshal([]byte(raw), &tel); err != nil {
		return nil, err
	}
	return &tel, nil
}

// InvalidatePendingApprovals marks any pending approvals for taskID as superseded whenever candidate state changes.
func (s *SQLiteStore) InvalidatePendingApprovals(ctx context.Context, taskID, reason string) (int64, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(
		ctx,
		`UPDATE approvals SET status = ?, decided_by = 'control_plane', reason = ?, decided_at = ? WHERE task_id = ? AND status = ?`,
		string(domain.ApprovalSuperseded), reason, formatTime(now), taskID, string(domain.ApprovalPending),
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	var ev *domain.Event
	if n > 0 {
		payload, _ := json.Marshal(map[string]any{"superseded_count": n, "reason": reason})
		e, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      taskID,
			Type:        "p3.approval_invalidated",
			Actor:       "control_plane",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return 0, err
		}
		ev = &e
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if ev != nil {
		s.broadcast(*ev)
	}
	return n, nil
}

func (s *SQLiteStore) recoverP3InFlight(ctx context.Context, localOwnerPrefix string, now time.Time) error {
	return s.recoverP3InFlightScoped(ctx, "", localOwnerPrefix, true, now)
}

// ResetParentInFlightChildren safely rolls in-flight child tasks and integration queue entries for parentTaskID
// back to durable QUEUED/AWAITING_INTEGRATION states with bumped lease tokens (used by PauseTask).
func (s *SQLiteStore) ResetParentInFlightChildren(ctx context.Context, parentTaskID string) error {
	if strings.TrimSpace(parentTaskID) == "" {
		return nil
	}
	return s.recoverP3InFlightScoped(ctx, parentTaskID, "", false, s.now())
}

func (s *SQLiteStore) recoverP3InFlightScoped(ctx context.Context, parentTaskID, localOwnerPrefix string, checkLeaseOwner bool, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Reset any integration_queue items that were mid-apply/mid-verify when interrupted.
	if parentTaskID != "" {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE integration_queue SET state = ?, updated_at = ? WHERE parent_task_id = ? AND state IN (?, ?)`,
			string(domain.IntegrationQueued), formatTime(now), parentTaskID,
			string(domain.IntegrationIntegrating), string(domain.IntegrationVerifying),
		); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE integration_queue SET state = ?, updated_at = ? WHERE state IN (?, ?)`,
			string(domain.IntegrationQueued), formatTime(now),
			string(domain.IntegrationIntegrating), string(domain.IntegrationVerifying),
		); err != nil {
			return err
		}
	}

	// 2. Scan active child tasks and recover back to durable queued/awaiting states with bumped fence tokens.
	query := `SELECT ` + childTaskSelectCols + ` FROM child_tasks WHERE state IN (?, ?, ?, ?, ?, ?)`
	args := []any{
		string(domain.ChildRunning),
		string(domain.ChildVerifying),
		string(domain.ChildIntegrating),
		string(domain.ChildAwaitingIntegration),
		string(domain.ChildRetrying),
		string(domain.ChildReworkRequired),
	}
	if parentTaskID != "" {
		query += ` AND parent_task_id = ?`
		args = append(args, parentTaskID)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var toRecover []domain.ChildTask
	for rows.Next() {
		c, err := scanChildTask(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		if !checkLeaseOwner {
			toRecover = append(toRecover, c)
			continue
		}
		expired := c.LeaseExpiresAt == nil || !c.LeaseExpiresAt.After(now)
		ownedLocally := localOwnerPrefix != "" && strings.HasPrefix(c.LeaseOwner, localOwnerPrefix)
		if expired || ownedLocally || c.LeaseOwner == "" {
			toRecover = append(toRecover, c)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var events []domain.Event
	for _, c := range toRecover {
		prevState := c.State
		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return err
		}
		c.LeaseToken = nextTok
		c.LeaseOwner = ""
		c.LeaseExpiresAt = nil
		c.UpdatedAt = now
		switch prevState {
		case domain.ChildAwaitingIntegration, domain.ChildIntegrating:
			c.State = domain.ChildAwaitingIntegration
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE integration_queue SET lease_token = ?, updated_at = ? WHERE child_task_id = ? AND state = ?`,
				c.LeaseToken, formatTime(now), c.ID, string(domain.IntegrationQueued),
			); err != nil {
				return err
			}
		default:
			c.State = domain.ChildQueued
			_, _ = tx.ExecContext(
				ctx,
				`UPDATE child_attempts SET status = 'CANCELLED', error_message = 'interrupted by control-plane pause or restart', completed_at = ? WHERE child_task_id = ? AND status = 'RUNNING'`,
				formatTime(now), c.ID,
			)
		}
		if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{
			"child_id":       c.ID,
			"previous_state": prevState,
			"recovered_to":   c.State,
			"lease_token":    c.LeaseToken,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      c.ParentTaskID,
			Type:        "p3.child_recovered",
			Actor:       "control_plane",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return err
		}
		events = append(events, ev)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, ev := range events {
		s.broadcast(ev)
	}
	return nil
}
