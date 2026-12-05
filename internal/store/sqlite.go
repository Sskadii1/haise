package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound             = errors.New("not found")
	ErrAlreadyExists        = errors.New("already exists")
	ErrDependencyCycle      = errors.New("dependency cycle detected")
	ErrStaleLease           = errors.New("stale or invalid lease token")
	ErrLeaseHeld            = errors.New("lease currently held by another owner")
	ErrQuotaExceeded        = errors.New("provider quota exceeded")
	ErrInvalidAuth          = errors.New("invalid node authentication token")
	ErrBlindedRevealBlocked = errors.New("cannot reveal hypotheses until both subleads commit")
	ErrImmutableSubmission  = errors.New("submission is immutable for this attempt and round")
	ErrApprovalMismatch     = errors.New("approval binding does not match current commit or artifact hash")
	ErrInvalidCommitment    = errors.New("invalid commitment hash or baseline commit")
	ErrInvalidEvidence      = errors.New("invalid verification evidence record")
	ErrDuplicateResult      = errors.New("duplicate accepted child result")
	ErrUnauthorizedScope    = errors.New("unauthorized modification scope")
	ErrMissingDependency    = errors.New("missing child task dependency")
	ErrInvalidArtifact      = errors.New("missing or tampered artifact reference")
	ErrNodeRevoked          = errors.New("node is revoked")
	ErrTokenExpired         = errors.New("token has expired")
	ErrLeaseExpired         = errors.New("lease has expired")
	ErrNodeIncompatible     = errors.New("node incompatible with workload requirements")
	ErrInvalidPolicy        = errors.New("invalid node operator policy")
)

// SQLiteStore implements durable state persistence on top of SQLite WAL mode.
type SQLiteStore struct {
	db          *sql.DB
	mu          sync.RWMutex
	subscribers map[chan domain.Event]struct{}
	nowFn       func() time.Time
}

// OpenSQLite opens (or creates) the SQLite database at dbPath with WAL, foreign keys,
// synchronous=FULL, and single-writer connection pooling to avoid SQLITE_BUSY.
func OpenSQLite(dbPath string) (*SQLiteStore, error) {
	if dbPath == "" {
		return nil, errors.New("dbPath must not be empty")
	}
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	dsn := dbPath + sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrateV2(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate v2: %w", err)
	}
	if err := migrateV3(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate v3: %w", err)
	}
	if err := migrateV4(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate v4: %w", err)
	}
	if err := migrateV5(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate v5: %w", err)
	}

	return &SQLiteStore{
		db:          db,
		subscribers: make(map[chan domain.Event]struct{}),
		nowFn:       func() time.Time { return time.Now().UTC() },
	}, nil
}

// SetNowFunc overrides the store clock (for deterministic lease expiry tests).
func (s *SQLiteStore) SetNowFunc(fn func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nowFn = fn
}

func (s *SQLiteStore) now() time.Time {
	s.mu.RLock()
	fn := s.nowFn
	s.mu.RUnlock()
	return fn().UTC()
}

// Now returns the authoritative store clock time (overridable via SetNowFunc in tests).
func (s *SQLiteStore) Now() time.Time {
	return s.now()
}

// Close closes the underlying SQLite connection and subscriber channels.
func (s *SQLiteStore) Close() error {
	s.mu.Lock()
	for ch := range s.subscribers {
		close(ch)
		delete(s.subscribers, ch)
	}
	s.mu.Unlock()
	return s.db.Close()
}

// DB exposes the raw handle for verification queries in tests.
func (s *SQLiteStore) DB() *sql.DB {
	return s.db
}

// SubscribeEvents returns a live event channel and an unsubscribe callback.
func (s *SQLiteStore) SubscribeEvents() (<-chan domain.Event, func()) {
	ch := make(chan domain.Event, 64)
	s.mu.Lock()
	s.subscribers[ch] = struct{}{}
	s.mu.Unlock()

	return ch, func() {
		s.mu.Lock()
		if _, ok := s.subscribers[ch]; ok {
			delete(s.subscribers, ch)
			close(ch)
		}
		s.mu.Unlock()
	}
}

func (s *SQLiteStore) broadcast(ev domain.Event) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
			// Drop for slow consumers; SSE clients recover missed events via Last-Event-ID replay.
		}
	}
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(raw string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, raw)
}

func parseNullTime(raw sql.NullString) (*time.Time, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	t, err := parseTime(raw.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func nextLeaseTokenTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE meta SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) WHERE key = 'lease_counter'`); err != nil {
		return 0, fmt.Errorf("increment lease_counter: %w", err)
	}
	var token int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'lease_counter'`).Scan(&token); err != nil {
		return 0, fmt.Errorf("read lease_counter: %w", err)
	}
	return token, nil
}

func appendEventTx(ctx context.Context, tx *sql.Tx, ev domain.Event, createdAt time.Time) (domain.Event, error) {
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	ev.CreatedAt = createdAt
	res, err := tx.ExecContext(
		ctx,
		`INSERT INTO events (task_id, project_id, type, actor, payload_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		ev.TaskID, ev.ProjectID, ev.Type, ev.Actor, ev.PayloadJSON, formatTime(createdAt),
	)
	if err != nil {
		return domain.Event{}, fmt.Errorf("insert event: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return domain.Event{}, fmt.Errorf("event last insert id: %w", err)
	}
	ev.Seq = seq
	return ev, nil
}

// AppendEvent persists a durable control-plane event and broadcasts it to SSE subscribers.
func (s *SQLiteStore) AppendEvent(ctx context.Context, ev domain.Event) (domain.Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Event{}, err
	}
	defer func() { _ = tx.Rollback() }()

	saved, err := appendEventTx(ctx, tx, ev, s.now())
	if err != nil {
		return domain.Event{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Event{}, err
	}
	s.broadcast(saved)
	return saved, nil
}

// ListEventsAfter returns ordered durable events with seq > afterSeq.
func (s *SQLiteStore) ListEventsAfter(ctx context.Context, afterSeq int64, limit int) ([]domain.Event, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT seq, task_id, project_id, type, actor, payload_json, created_at FROM events WHERE seq > ? ORDER BY seq ASC LIMIT ?`,
		afterSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Event
	for rows.Next() {
		var ev domain.Event
		var ts string
		if err := rows.Scan(&ev.Seq, &ev.TaskID, &ev.ProjectID, &ev.Type, &ev.Actor, &ev.PayloadJSON, &ts); err != nil {
			return nil, err
		}
		t, err := parseTime(ts)
		if err != nil {
			return nil, err
		}
		ev.CreatedAt = t
		out = append(out, ev)
	}
	return out, rows.Err()
}

// CreateProject registers a repository as a HAISE project.
func (s *SQLiteStore) CreateProject(ctx context.Context, p domain.Project) (domain.Project, error) {
	if p.Name == "" || p.RepoPath == "" {
		return domain.Project{}, errors.New("project name and repo_path are required")
	}
	if p.ID == "" {
		p.ID = "proj-" + uuid.NewString()[:8]
	}
	if p.DefaultBranch == "" {
		p.DefaultBranch = "main"
	}
	now := s.now()
	p.CreatedAt = now
	p.UpdatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Project{}, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO projects (id, name, repo_path, default_branch, verify_command, require_approval, security_lab_scope, scope_manifest_path, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.RepoPath, p.DefaultBranch, p.VerifyCommand, boolToInt(p.RequireApproval),
		boolToInt(p.SecurityLabScope), p.ScopeManifestPath, formatTime(p.CreatedAt), formatTime(p.UpdatedAt),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return domain.Project{}, fmt.Errorf("%w: project %q", ErrAlreadyExists, p.Name)
		}
		return domain.Project{}, err
	}
	payload, _ := json.Marshal(map[string]any{"name": p.Name, "repo_path": p.RepoPath})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		ProjectID:   p.ID,
		Type:        "project.registered",
		Actor:       "control_plane",
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Project{}, err
	}
	s.broadcast(ev)
	return p, nil
}

func scanProject(scanner interface{ Scan(dest ...any) error }) (domain.Project, error) {
	var p domain.Project
	var reqApp, secLab int
	var createdStr, updatedStr string
	err := scanner.Scan(
		&p.ID, &p.Name, &p.RepoPath, &p.DefaultBranch, &p.VerifyCommand,
		&reqApp, &secLab, &p.ScopeManifestPath, &createdStr, &updatedStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Project{}, ErrNotFound
		}
		return domain.Project{}, err
	}
	p.RequireApproval = reqApp != 0
	p.SecurityLabScope = secLab != 0
	if p.CreatedAt, err = parseTime(createdStr); err != nil {
		return domain.Project{}, err
	}
	if p.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return domain.Project{}, err
	}
	return p, nil
}

func (s *SQLiteStore) GetProject(ctx context.Context, id string) (domain.Project, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT id, name, repo_path, default_branch, verify_command, require_approval, security_lab_scope, scope_manifest_path, created_at, updated_at
		 FROM projects WHERE id = ?`, id,
	)
	return scanProject(row)
}

func (s *SQLiteStore) GetProjectByName(ctx context.Context, name string) (domain.Project, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT id, name, repo_path, default_branch, verify_command, require_approval, security_lab_scope, scope_manifest_path, created_at, updated_at
		 FROM projects WHERE name = ?`, name,
	)
	return scanProject(row)
}

func (s *SQLiteStore) ListProjects(ctx context.Context) ([]domain.Project, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, name, repo_path, default_branch, verify_command, require_approval, security_lab_scope, scope_manifest_path, created_at, updated_at
		 FROM projects ORDER BY created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanTask(scanner interface{ Scan(dest ...any) error }) (domain.Task, error) {
	var t domain.Task
	var idemp sql.NullString
	var leaseExp, completed sql.NullString
	var createdStr, updatedStr string
	var reqApp int
	err := scanner.Scan(
		&t.ID, &idemp, &t.ProjectID, &t.Title, &t.Description, &t.Complexity, &t.ProviderID,
		&t.SubleadAProviderID, &t.SubleadBProviderID, &t.SubleadAAccountID, &t.SubleadBAccountID,
		&t.State, &t.PrePauseState, &t.Priority, &t.BaselineCommit, &t.WorkspacePath,
		&t.AssignedNodeID, &t.LeaseOwner, &t.LeaseToken, &leaseExp, &t.VerifyCommand,
		&reqApp, &t.SpecPayload, &t.ToolCategory, &t.MaxRetries, &t.RetryCount,
		&t.MaxReworkCycles, &t.ReworkCount, &t.MaxDebateRounds, &t.MaxProviderCalls,
		&t.BudgetSeconds, &t.DebateBudgetSeconds, &t.SynthesizedPlanHash,
		&t.MASTFailureCode, &t.ErrorMessage, &createdStr, &updatedStr, &completed,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.Task{}, ErrNotFound
		}
		return domain.Task{}, err
	}
	if idemp.Valid {
		t.IdempotencyKey = idemp.String
	}
	t.RequireApproval = reqApp != 0
	if t.LeaseExpiresAt, err = parseNullTime(leaseExp); err != nil {
		return domain.Task{}, err
	}
	if t.CompletedAt, err = parseNullTime(completed); err != nil {
		return domain.Task{}, err
	}
	if t.CreatedAt, err = parseTime(createdStr); err != nil {
		return domain.Task{}, err
	}
	if t.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return domain.Task{}, err
	}
	return t, nil
}

const taskSelectCols = `id, idempotency_key, project_id, title, description, complexity, provider_id,
	sublead_a_provider_id, sublead_b_provider_id, sublead_a_account_id, sublead_b_account_id,
	state, pre_pause_state, priority, baseline_commit, workspace_path, assigned_node_id,
	lease_owner, lease_token, lease_expires_at, verify_command, require_approval,
	spec_payload, tool_category, max_retries, retry_count, max_rework_cycles, rework_count,
	max_debate_rounds, max_provider_calls, budget_seconds, debate_budget_seconds, synthesized_plan_hash,
	mast_failure_code, error_message, created_at, updated_at, completed_at`

func getTaskTx(ctx context.Context, tx *sql.Tx, id string) (domain.Task, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+taskSelectCols+` FROM tasks WHERE id = ?`, id)
	return scanTask(row)
}

func (s *SQLiteStore) GetTask(ctx context.Context, id string) (domain.Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+taskSelectCols+` FROM tasks WHERE id = ?`, id)
	return scanTask(row)
}

func (s *SQLiteStore) ListTasks(ctx context.Context, stateFilter string, projectID string, limit int) ([]domain.Task, error) {
	if limit <= 0 {
		limit = 200
	}
	var clauses []string
	var args []any
	if stateFilter != "" {
		clauses = append(clauses, "state = ?")
		args = append(args, stateFilter)
	}
	if projectID != "" {
		clauses = append(clauses, "project_id = ?")
		args = append(args, projectID)
	}
	query := `SELECT ` + taskSelectCols + ` FROM tasks`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SubmitTask atomically inserts a new task with optional dependencies and idempotency key.
func (s *SQLiteStore) SubmitTask(ctx context.Context, t domain.Task, dependsOnIDs []string) (domain.Task, bool, error) {
	if t.ProjectID == "" || t.Title == "" {
		return domain.Task{}, false, errors.New("project_id and title are required")
	}
	if t.Complexity == "" {
		t.Complexity = domain.ComplexityTrivial
	}
	if t.ProviderID == "" {
		t.ProviderID = "mock"
	}
	if t.State == "" {
		t.State = domain.StateSubmitted
	}
	if t.ToolCategory == "" {
		t.ToolCategory = "standard"
	}
	if t.BudgetSeconds <= 0 {
		t.BudgetSeconds = 300
	}
	if t.DebateBudgetSeconds <= 0 {
		t.DebateBudgetSeconds = 120
	}
	if t.MaxProviderCalls <= 0 {
		t.MaxProviderCalls = 10
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Task{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if t.IdempotencyKey != "" {
		existingRow := tx.QueryRowContext(ctx, `SELECT `+taskSelectCols+` FROM tasks WHERE idempotency_key = ?`, t.IdempotencyKey)
		existing, err := scanTask(existingRow)
		if err == nil {
			return existing, true, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return domain.Task{}, false, err
		}
	}

	var projExists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = ?`, t.ProjectID).Scan(&projExists); err != nil {
		return domain.Task{}, false, err
	}
	if projExists == 0 {
		return domain.Task{}, false, fmt.Errorf("%w: project %s", ErrNotFound, t.ProjectID)
	}

	if t.ID == "" {
		t.ID = "task-" + uuid.NewString()[:8]
	}
	now := s.now()
	t.CreatedAt = now
	t.UpdatedAt = now

	var idemp sql.NullString
	if t.IdempotencyKey != "" {
		idemp = sql.NullString{String: t.IdempotencyKey, Valid: true}
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO tasks (
			id, idempotency_key, project_id, title, description, complexity, provider_id,
			sublead_a_provider_id, sublead_b_provider_id, sublead_a_account_id, sublead_b_account_id,
			state, pre_pause_state, priority, baseline_commit, workspace_path, assigned_node_id,
			lease_owner, lease_token, lease_expires_at, verify_command, require_approval,
			spec_payload, tool_category, max_retries, retry_count, max_rework_cycles, rework_count,
			max_debate_rounds, max_provider_calls, budget_seconds, debate_budget_seconds, synthesized_plan_hash,
			mast_failure_code, error_message, created_at, updated_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, idemp, t.ProjectID, t.Title, t.Description, string(t.Complexity), t.ProviderID,
		t.SubleadAProviderID, t.SubleadBProviderID, t.SubleadAAccountID, t.SubleadBAccountID,
		string(t.State), string(t.PrePauseState), t.Priority, t.BaselineCommit, t.WorkspacePath, t.AssignedNodeID,
		t.LeaseOwner, t.LeaseToken, nil, t.VerifyCommand, boolToInt(t.RequireApproval),
		t.SpecPayload, t.ToolCategory, t.MaxRetries, t.RetryCount, t.MaxReworkCycles, t.ReworkCount,
		t.MaxDebateRounds, t.MaxProviderCalls, t.BudgetSeconds, t.DebateBudgetSeconds, t.SynthesizedPlanHash,
		t.MASTFailureCode, t.ErrorMessage, formatTime(t.CreatedAt), formatTime(t.UpdatedAt), nil,
	)
	if err != nil {
		return domain.Task{}, false, err
	}

	if len(dependsOnIDs) > 0 {
		if err := addDependenciesTx(ctx, tx, t.ID, dependsOnIDs); err != nil {
			return domain.Task{}, false, err
		}
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO task_ledgers (task_id, baseline_sha, known_facts_json, assumptions_json, plan_steps_json, rework_feedback_json, updated_at)
		 VALUES (?, ?, '[]', '[]', '[]', '[]', ?)`,
		t.ID, t.BaselineCommit, formatTime(now),
	)
	if err != nil {
		return domain.Task{}, false, err
	}
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO progress_ledgers (task_id, current_step, loop_count, repeated_fail_count, last_attempt_hash, stalled, stall_reason, next_action, updated_at)
		 VALUES (?, ?, 0, 0, '', 0, '', ?, ?)`,
		t.ID, string(t.State), "validate", formatTime(now),
	)
	if err != nil {
		return domain.Task{}, false, err
	}

	payload, _ := json.Marshal(map[string]any{
		"title":      t.Title,
		"complexity": t.Complexity,
		"provider":   t.ProviderID,
		"state":      t.State,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      t.ID,
		ProjectID:   t.ProjectID,
		Type:        "task.submitted",
		Actor:       "operator",
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.Task{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Task{}, false, err
	}
	s.broadcast(ev)
	return t, false, nil
}

func addDependenciesTx(ctx context.Context, tx *sql.Tx, taskID string, dependsOnIDs []string) error {
	for _, depID := range dependsOnIDs {
		if depID == "" {
			continue
		}
		if depID == taskID {
			return fmt.Errorf("%w: self dependency on %s", ErrDependencyCycle, taskID)
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = ?`, depID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("%w: dependency task %s", ErrNotFound, depID)
		}
		// Detect cycle: can depID reach taskID via existing dependencies?
		reachable, err := reachesTaskTx(ctx, tx, depID, taskID)
		if err != nil {
			return err
		}
		if reachable {
			return fmt.Errorf("%w: adding %s -> %s creates a cycle", ErrDependencyCycle, taskID, depID)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO task_dependencies (task_id, depends_on_task_id) VALUES (?, ?)`,
			taskID, depID,
		); err != nil {
			return err
		}
	}
	return nil
}

// reachesTaskTx performs a DFS from startID following task_dependencies edges to check if targetID is reachable.
func reachesTaskTx(ctx context.Context, tx *sql.Tx, startID, targetID string) (bool, error) {
	visited := make(map[string]bool)
	stack := []string{startID}
	for len(stack) > 0 {
		curr := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if curr == targetID {
			return true, nil
		}
		if visited[curr] {
			continue
		}
		visited[curr] = true
		rows, err := tx.QueryContext(ctx, `SELECT depends_on_task_id FROM task_dependencies WHERE task_id = ?`, curr)
		if err != nil {
			return false, err
		}
		var deps []string
		for rows.Next() {
			var d string
			if err := rows.Scan(&d); err != nil {
				_ = rows.Close()
				return false, err
			}
			deps = append(deps, d)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		_ = rows.Close()
		for _, d := range deps {
			if !visited[d] {
				stack = append(stack, d)
			}
		}
	}
	return false, nil
}

// AddDependencies attaches DAG dependencies to an existing task after cycle verification.
func (s *SQLiteStore) AddDependencies(ctx context.Context, taskID string, dependsOnIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := getTaskTx(ctx, tx, taskID); err != nil {
		return err
	}
	if err := addDependenciesTx(ctx, tx, taskID, dependsOnIDs); err != nil {
		return err
	}
	return tx.Commit()
}

// GetDependencies returns the direct upstream task IDs that taskID depends on.
func (s *SQLiteStore) GetDependencies(ctx context.Context, taskID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT depends_on_task_id FROM task_dependencies WHERE task_id = ? ORDER BY depends_on_task_id ASC`, taskID)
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

// ListReadyTasks returns QUEUED tasks whose DAG dependencies are all COMPLETED, ordered by priority then age.
func (s *SQLiteStore) ListReadyTasks(ctx context.Context, limit int) ([]domain.Task, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT `+taskSelectCols+` FROM tasks t
		 WHERE t.state = ?
		   AND NOT EXISTS (
		     SELECT 1 FROM task_dependencies d
		     JOIN tasks dep ON d.depends_on_task_id = dep.id
		     WHERE d.task_id = t.id AND dep.state != ?
		   )
		 ORDER BY t.priority DESC, t.created_at ASC
		 LIMIT ?`,
		string(domain.StateQueued), string(domain.StateCompleted), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func updateTaskFieldsTx(ctx context.Context, tx *sql.Tx, t domain.Task, whereLeaseToken *int64) (int64, error) {
	var leaseExp any
	if t.LeaseExpiresAt != nil {
		leaseExp = formatTime(*t.LeaseExpiresAt)
	}
	var completed any
	if t.CompletedAt != nil {
		completed = formatTime(*t.CompletedAt)
	}
	query := `UPDATE tasks SET
		state = ?, pre_pause_state = ?, baseline_commit = ?, workspace_path = ?,
		assigned_node_id = ?, lease_owner = ?, lease_token = ?, lease_expires_at = ?,
		retry_count = ?, rework_count = ?, synthesized_plan_hash = ?, mast_failure_code = ?, error_message = ?,
		updated_at = ?, completed_at = ?
		WHERE id = ?`
	args := []any{
		string(t.State), string(t.PrePauseState), t.BaselineCommit, t.WorkspacePath,
		t.AssignedNodeID, t.LeaseOwner, t.LeaseToken, leaseExp,
		t.RetryCount, t.ReworkCount, t.SynthesizedPlanHash, t.MASTFailureCode, t.ErrorMessage,
		formatTime(t.UpdatedAt), completed, t.ID,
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

// AcquireTaskLease atomically claims an eligible task with a globally monotonic fencing token.
func (s *SQLiteStore) AcquireTaskLease(ctx context.Context, taskID, ownerID string, ttl time.Duration, nextState domain.TaskState) (domain.Task, error) {
	if ownerID == "" {
		return domain.Task{}, errors.New("ownerID is required")
	}
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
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
	if domain.IsTerminal(t.State) {
		return domain.Task{}, fmt.Errorf("cannot acquire lease on terminal task in state %s", t.State)
	}
	if t.LeaseOwner != "" && t.LeaseExpiresAt != nil && t.LeaseExpiresAt.After(now) {
		return domain.Task{}, fmt.Errorf("%w: held by %s until %s", ErrLeaseHeld, t.LeaseOwner, formatTime(*t.LeaseExpiresAt))
	}

	prevState := t.State
	if nextState != "" && nextState != t.State {
		if err := domain.ValidateTransition(t.State, nextState); err != nil {
			return domain.Task{}, err
		}
		t.State = nextState
	}

	newToken, err := nextLeaseTokenTx(ctx, tx)
	if err != nil {
		return domain.Task{}, err
	}
	exp := now.Add(ttl)
	t.LeaseOwner = ownerID
	t.LeaseToken = newToken
	t.LeaseExpiresAt = &exp
	t.UpdatedAt = now

	if _, err := updateTaskFieldsTx(ctx, tx, t, nil); err != nil {
		return domain.Task{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"owner":       ownerID,
		"lease_token": newToken,
		"from":        prevState,
		"to":          t.State,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      t.ID,
		ProjectID:   t.ProjectID,
		Type:        "task.lease_acquired",
		Actor:       ownerID,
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

// RenewTaskLease extends lease expiry only if the caller still holds the latest monotonic lease token.
func (s *SQLiteStore) RenewTaskLease(ctx context.Context, taskID string, leaseToken int64, ttl time.Duration) error {
	now := s.now()
	exp := now.Add(ttl)
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE tasks SET lease_expires_at = ?, updated_at = ? WHERE id = ? AND lease_token = ? AND lease_owner != ''`,
		formatTime(exp), formatTime(now), taskID, leaseToken,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrStaleLease
	}
	return nil
}

// SaveEvidenceFenced persists verification evidence only if leaseToken matches the task's current monotonic lease.
func (s *SQLiteStore) SaveEvidenceFenced(ctx context.Context, leaseToken int64, ev domain.EvidenceRecord) (domain.EvidenceRecord, error) {
	if ev.Blocked && ev.Verified {
		return domain.EvidenceRecord{}, fmt.Errorf("%w: blocked execution cannot be recorded as verified", ErrInvalidEvidence)
	}

	now := s.now()
	if ev.ID == "" {
		ev.ID = "ev-" + uuid.NewString()[:8]
	}
	ev.CreatedAt = now

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.EvidenceRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	t, err := getTaskTx(ctx, tx, ev.TaskID)
	if err != nil {
		return domain.EvidenceRecord{}, err
	}
	if t.LeaseToken != leaseToken || leaseToken <= 0 || domain.IsTerminal(t.State) {
		return domain.EvidenceRecord{}, ErrStaleLease
	}

	if ev.Attempt == 0 {
		ev.Attempt = 1 + t.RetryCount + t.ReworkCount
	}
	if ev.LeaseToken == 0 {
		ev.LeaseToken = leaseToken
	}
	if ev.PlanHash == "" {
		ev.PlanHash = t.SynthesizedPlanHash
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO evidence (id, task_id, attempt, lease_token, plan_hash, operation_id, spec_sha256, execution_backend, blocked, step, commit_sha, artifact_hash, command, exit_code, stdout_excerpt, stderr_excerpt, duration_ms, verified, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.ID, ev.TaskID, ev.Attempt, ev.LeaseToken, ev.PlanHash, ev.OperationID, ev.SpecSHA256, ev.ExecutionBackend, boolToInt(ev.Blocked),
		ev.Step, ev.CommitSHA, ev.ArtifactHash, ev.Command,
		ev.ExitCode, ev.StdoutExcerpt, ev.StderrExcerpt, ev.DurationMs, boolToInt(ev.Verified), formatTime(ev.CreatedAt),
	)
	if err != nil {
		return domain.EvidenceRecord{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"evidence_id":       ev.ID,
		"attempt":           ev.Attempt,
		"lease_token":       ev.LeaseToken,
		"plan_hash":         ev.PlanHash,
		"operation_id":      ev.OperationID,
		"spec_sha256":       ev.SpecSHA256,
		"execution_backend": ev.ExecutionBackend,
		"blocked":           ev.Blocked,
		"step":              ev.Step,
		"commit_sha":        ev.CommitSHA,
		"artifact_hash":     ev.ArtifactHash,
		"exit_code":         ev.ExitCode,
		"verified":          ev.Verified,
	})
	journalEv, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      t.ID,
		ProjectID:   t.ProjectID,
		Type:        "evidence.recorded",
		Actor:       t.LeaseOwner,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.EvidenceRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.EvidenceRecord{}, err
	}
	s.broadcast(journalEv)
	return ev, nil
}

// TransitionTaskFenced transitions a task strictly if leaseToken matches the authoritative fence.
func (s *SQLiteStore) TransitionTaskFenced(ctx context.Context, taskID string, leaseToken int64, nextState domain.TaskState, actor string, mutate func(*domain.Task)) (domain.Task, error) {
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
	if err := domain.ValidateTransition(t.State, nextState); err != nil {
		return domain.Task{}, err
	}
	prevState := t.State
	t.State = nextState
	t.UpdatedAt = now
	if mutate != nil {
		mutate(&t)
	}
	if domain.IsTerminal(nextState) {
		t.CompletedAt = &now
		t.LeaseOwner = ""
		t.LeaseExpiresAt = nil
		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return domain.Task{}, err
		}
		t.LeaseToken = nextTok
	} else if nextState == domain.StateAwaitingApproval || nextState == domain.StateQueued {
		t.LeaseOwner = ""
		t.LeaseExpiresAt = nil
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
		"error":       t.ErrorMessage,
		"mast_code":   t.MASTFailureCode,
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

// TransitionTaskUnfenced performs control-plane or operator state transitions and bumps the fencing
// token whenever an active lease is preempted (pause, cancel, rework, terminal override).
func (s *SQLiteStore) TransitionTaskUnfenced(ctx context.Context, taskID string, nextState domain.TaskState, actor, reason string, mutate func(*domain.Task)) (domain.Task, error) {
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
	if err := domain.ValidateTransition(t.State, nextState); err != nil {
		return domain.Task{}, err
	}
	prevState := t.State
	t.State = nextState
	t.UpdatedAt = now
	if mutate != nil {
		mutate(&t)
	}
	// Preempt any running worker lease when operator/control-plane takes ownership.
	if nextState == domain.StatePaused || nextState == domain.StateCancelling || nextState == domain.StateCancelled ||
		nextState == domain.StateReworkRequested || nextState == domain.StateRetrying || domain.IsTerminal(nextState) {
		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return domain.Task{}, err
		}
		t.LeaseToken = nextTok
		t.LeaseOwner = ""
		t.LeaseExpiresAt = nil
	}
	if domain.IsTerminal(nextState) {
		t.CompletedAt = &now
	}

	if _, err := updateTaskFieldsTx(ctx, tx, t, nil); err != nil {
		return domain.Task{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"from":   prevState,
		"to":     t.State,
		"reason": reason,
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

// ListEvidence returns all immutable verification evidence rows for a task.
func (s *SQLiteStore) ListEvidence(ctx context.Context, taskID string) ([]domain.EvidenceRecord, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, task_id, attempt, lease_token, plan_hash, operation_id, spec_sha256, execution_backend, blocked,
		        step, commit_sha, artifact_hash, command, exit_code, stdout_excerpt, stderr_excerpt, duration_ms, verified, created_at
		 FROM evidence WHERE task_id = ? ORDER BY created_at ASC`,
		taskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.EvidenceRecord
	for rows.Next() {
		var ev domain.EvidenceRecord
		var verifiedInt, blockedInt int
		var ts string
		if err := rows.Scan(
			&ev.ID, &ev.TaskID, &ev.Attempt, &ev.LeaseToken, &ev.PlanHash, &ev.OperationID, &ev.SpecSHA256, &ev.ExecutionBackend, &blockedInt,
			&ev.Step, &ev.CommitSHA, &ev.ArtifactHash, &ev.Command,
			&ev.ExitCode, &ev.StdoutExcerpt, &ev.StderrExcerpt, &ev.DurationMs, &verifiedInt, &ts,
		); err != nil {
			return nil, err
		}
		ev.Blocked = blockedInt != 0
		ev.Verified = verifiedInt != 0
		t, err := parseTime(ts)
		if err != nil {
			return nil, err
		}
		ev.CreatedAt = t
		out = append(out, ev)
	}
	return out, rows.Err()
}

func upsertLedgersTx(ctx context.Context, tx *sql.Tx, tl domain.TaskLedger, pl domain.ProgressLedger, now time.Time) error {
	tl.UpdatedAt = now
	pl.UpdatedAt = now
	facts, _ := json.Marshal(tl.KnownFacts)
	assumptions, _ := json.Marshal(tl.Assumptions)
	steps, _ := json.Marshal(tl.PlanSteps)
	rework, _ := json.Marshal(tl.ReworkFeedback)

	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO task_ledgers (task_id, baseline_sha, known_facts_json, assumptions_json, plan_steps_json, rework_feedback_json, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET
		   baseline_sha = excluded.baseline_sha,
		   known_facts_json = excluded.known_facts_json,
		   assumptions_json = excluded.assumptions_json,
		   plan_steps_json = excluded.plan_steps_json,
		   rework_feedback_json = excluded.rework_feedback_json,
		   updated_at = excluded.updated_at`,
		tl.TaskID, tl.BaselineSHA, string(facts), string(assumptions), string(steps), string(rework), formatTime(now),
	)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO progress_ledgers (task_id, current_step, loop_count, repeated_fail_count, last_attempt_hash, stalled, stall_reason, next_action, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET
		   current_step = excluded.current_step,
		   loop_count = excluded.loop_count,
		   repeated_fail_count = excluded.repeated_fail_count,
		   last_attempt_hash = excluded.last_attempt_hash,
		   stalled = excluded.stalled,
		   stall_reason = excluded.stall_reason,
		   next_action = excluded.next_action,
		   updated_at = excluded.updated_at`,
		pl.TaskID, pl.CurrentStep, pl.LoopCount, pl.RepeatedFailCount, pl.LastAttemptHash, boolToInt(pl.Stalled), pl.StallReason, pl.NextAction, formatTime(now),
	)
	return err
}

// UpsertLedgers updates Magentic-One style TaskLedger and ProgressLedger atomically.
func (s *SQLiteStore) UpsertLedgers(ctx context.Context, tl domain.TaskLedger, pl domain.ProgressLedger) error {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := upsertLedgersTx(ctx, tx, tl, pl, now); err != nil {
		return err
	}
	return tx.Commit()
}

// GetLedgers retrieves the TaskLedger and ProgressLedger for a task.
func (s *SQLiteStore) GetLedgers(ctx context.Context, taskID string) (domain.TaskLedger, domain.ProgressLedger, error) {
	var tl domain.TaskLedger
	var factsJSON, assumptionsJSON, stepsJSON, reworkJSON, tlTS string
	err := s.db.QueryRowContext(
		ctx,
		`SELECT task_id, baseline_sha, known_facts_json, assumptions_json, plan_steps_json, rework_feedback_json, updated_at
		 FROM task_ledgers WHERE task_id = ?`, taskID,
	).Scan(&tl.TaskID, &tl.BaselineSHA, &factsJSON, &assumptionsJSON, &stepsJSON, &reworkJSON, &tlTS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.TaskLedger{}, domain.ProgressLedger{}, ErrNotFound
		}
		return domain.TaskLedger{}, domain.ProgressLedger{}, err
	}
	_ = json.Unmarshal([]byte(factsJSON), &tl.KnownFacts)
	_ = json.Unmarshal([]byte(assumptionsJSON), &tl.Assumptions)
	_ = json.Unmarshal([]byte(stepsJSON), &tl.PlanSteps)
	_ = json.Unmarshal([]byte(reworkJSON), &tl.ReworkFeedback)
	if tl.UpdatedAt, err = parseTime(tlTS); err != nil {
		return domain.TaskLedger{}, domain.ProgressLedger{}, err
	}

	var pl domain.ProgressLedger
	var stalledInt int
	var plTS string
	err = s.db.QueryRowContext(
		ctx,
		`SELECT task_id, current_step, loop_count, repeated_fail_count, last_attempt_hash, stalled, stall_reason, next_action, updated_at
		 FROM progress_ledgers WHERE task_id = ?`, taskID,
	).Scan(&pl.TaskID, &pl.CurrentStep, &pl.LoopCount, &pl.RepeatedFailCount, &pl.LastAttemptHash, &stalledInt, &pl.StallReason, &pl.NextAction, &plTS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.TaskLedger{}, domain.ProgressLedger{}, ErrNotFound
		}
		return domain.TaskLedger{}, domain.ProgressLedger{}, err
	}
	pl.Stalled = stalledInt != 0
	if pl.UpdatedAt, err = parseTime(plTS); err != nil {
		return domain.TaskLedger{}, domain.ProgressLedger{}, err
	}
	return tl, pl, nil
}

// CommitHypothesis records a blinded Sublead analysis commitment before cross-review reveal.
func (s *SQLiteStore) CommitHypothesis(ctx context.Context, rec domain.HypothesisRecord) (domain.HypothesisRecord, error) {
	if rec.ID == "" {
		rec.ID = "hyp-" + uuid.NewString()[:8]
	}
	sum := sha256.Sum256([]byte(rec.PayloadJSON))
	rec.CommitmentSHA256 = hex.EncodeToString(sum[:])
	rec.Revealed = false
	rec.CreatedAt = s.now()

	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO hypotheses (id, task_id, agent_role, round, commitment_sha256, payload_json, revealed, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, 0, ?)
		 ON CONFLICT(task_id, agent_role, round) DO UPDATE SET
		   commitment_sha256 = excluded.commitment_sha256,
		   payload_json = excluded.payload_json,
		   revealed = 0,
		   revealed_at = NULL`,
		rec.ID, rec.TaskID, string(rec.AgentRole), rec.Round, rec.CommitmentSHA256, rec.PayloadJSON, formatTime(rec.CreatedAt),
	)
	if err != nil {
		return domain.HypothesisRecord{}, err
	}
	return rec, nil
}

// RevealHypothesesIfBothCommitted reveals Sublead A and B hypotheses for a round ONLY after both have committed.
func (s *SQLiteStore) RevealHypothesesIfBothCommitted(ctx context.Context, taskID string, round int) ([]domain.HypothesisRecord, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	err = tx.QueryRowContext(
		ctx,
		`SELECT COUNT(DISTINCT agent_role) FROM hypotheses WHERE task_id = ? AND round = ? AND agent_role IN (?, ?)`,
		taskID, round, string(domain.RoleSubleadA), string(domain.RoleSubleadB),
	).Scan(&count)
	if err != nil {
		return nil, err
	}
	if count < 2 {
		return nil, ErrBlindedRevealBlocked
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE hypotheses SET revealed = 1, revealed_at = COALESCE(revealed_at, ?) WHERE task_id = ? AND round = ?`,
		formatTime(now), taskID, round,
	); err != nil {
		return nil, err
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, task_id, agent_role, round, commitment_sha256, payload_json, revealed, created_at, revealed_at
		 FROM hypotheses WHERE task_id = ? AND round = ? ORDER BY agent_role ASC`,
		taskID, round,
	)
	if err != nil {
		return nil, err
	}
	var out []domain.HypothesisRecord
	for rows.Next() {
		var h domain.HypothesisRecord
		var rev int
		var createdStr string
		var revAt sql.NullString
		if err := rows.Scan(&h.ID, &h.TaskID, &h.AgentRole, &h.Round, &h.CommitmentSHA256, &h.PayloadJSON, &rev, &createdStr, &revAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		h.Revealed = rev != 0
		h.CreatedAt, _ = parseTime(createdStr)
		h.RevealedAt, _ = parseNullTime(revAt)
		out = append(out, h)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	payload, _ := json.Marshal(map[string]any{"round": round, "count": len(out)})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      taskID,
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

// ListHypotheses returns hypotheses for a task, redacting payload_json for unrevealed commitments.
func (s *SQLiteStore) ListHypotheses(ctx context.Context, taskID string) ([]domain.HypothesisRecord, error) {
	subs, err := s.ListSubmissions(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if len(subs) > 0 {
		out := make([]domain.HypothesisRecord, 0, len(subs))
		for _, r := range subs {
			payload := r.PayloadJSON
			if !r.Revealed {
				payload = ""
			}
			out = append(out, domain.HypothesisRecord{
				ID:               r.ID,
				TaskID:           r.TaskID,
				Attempt:          r.Attempt,
				AgentRole:        r.AgentRole,
				ProviderID:       r.ProviderID,
				Round:            r.Round,
				BaselineCommit:   r.BaselineCommit,
				CommitmentSHA256: r.CanonicalSHA256,
				PayloadJSON:      payload,
				Revealed:         r.Revealed,
				LeaseToken:       r.LeaseToken,
				CreatedAt:        r.CreatedAt,
				RevealedAt:       r.RevealedAt,
			})
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, task_id, agent_role, round, commitment_sha256, payload_json, revealed, created_at, revealed_at
		 FROM hypotheses WHERE task_id = ? ORDER BY round ASC, agent_role ASC`,
		taskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.HypothesisRecord
	for rows.Next() {
		var h domain.HypothesisRecord
		var rev int
		var createdStr string
		var revAt sql.NullString
		if err := rows.Scan(&h.ID, &h.TaskID, &h.AgentRole, &h.Round, &h.CommitmentSHA256, &h.PayloadJSON, &rev, &createdStr, &revAt); err != nil {
			return nil, err
		}
		h.Revealed = rev != 0
		if !h.Revealed {
			h.PayloadJSON = "" // Blind until both peers commit
		}
		h.CreatedAt, _ = parseTime(createdStr)
		h.RevealedAt, _ = parseNullTime(revAt)
		out = append(out, h)
	}
	return out, rows.Err()
}

// SaveCheckpoint records a crash-recovery checkpoint for a task.
func (s *SQLiteStore) SaveCheckpoint(ctx context.Context, cp domain.Checkpoint) (domain.Checkpoint, error) {
	if cp.ID == "" {
		cp.ID = "chk-" + uuid.NewString()[:8]
	}
	if cp.MetadataJSON == "" {
		cp.MetadataJSON = "{}"
	}
	cp.CreatedAt = s.now()
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO checkpoints (id, task_id, state, step, baseline_sha, workspace_path, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		cp.ID, cp.TaskID, string(cp.State), cp.Step, cp.BaselineSHA, cp.Workspace, cp.MetadataJSON, formatTime(cp.CreatedAt),
	)
	if err != nil {
		return domain.Checkpoint{}, err
	}
	return cp, nil
}

// LatestCheckpoint returns the newest checkpoint for a task, or nil if none exists.
func (s *SQLiteStore) LatestCheckpoint(ctx context.Context, taskID string) (*domain.Checkpoint, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT id, task_id, state, step, baseline_sha, workspace_path, metadata_json, created_at
		 FROM checkpoints WHERE task_id = ? ORDER BY created_at DESC LIMIT 1`,
		taskID,
	)
	var cp domain.Checkpoint
	var ts string
	err := row.Scan(&cp.ID, &cp.TaskID, &cp.State, &cp.Step, &cp.BaselineSHA, &cp.Workspace, &cp.MetadataJSON, &ts)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	cp.CreatedAt, err = parseTime(ts)
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// CreateApproval records a pending approval gate request bound to commit, artifact, plan, and lease token.
func (s *SQLiteStore) CreateApproval(ctx context.Context, rec domain.ApprovalRecord) (domain.ApprovalRecord, error) {
	if rec.ID == "" {
		rec.ID = "appr-" + uuid.NewString()[:8]
	}
	if rec.Status == "" {
		rec.Status = domain.ApprovalPending
	}
	rec.CreatedAt = s.now()
	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO approvals (id, task_id, gate_type, status, baseline_commit, artifact_hash, plan_hash, lease_token, requested_by, decided_by, reason, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.TaskID, rec.GateType, string(rec.Status), rec.BaselineCommit, rec.ArtifactHash, rec.PlanHash, rec.LeaseToken,
		rec.RequestedBy, rec.DecidedBy, rec.Reason, formatTime(rec.CreatedAt),
	)
	if err != nil {
		return domain.ApprovalRecord{}, err
	}
	return rec, nil
}

// ResolveApproval resolves the latest pending approval gate for a task.
func (s *SQLiteStore) ResolveApproval(ctx context.Context, taskID string, status domain.ApprovalStatus, decidedBy, reason string) (domain.ApprovalRecord, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.ApprovalRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var rec domain.ApprovalRecord
	var createdStr string
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, task_id, gate_type, status, baseline_commit, artifact_hash, plan_hash, lease_token, requested_by, created_at
		 FROM approvals WHERE task_id = ? AND status = ? ORDER BY created_at DESC LIMIT 1`,
		taskID, string(domain.ApprovalPending),
	).Scan(&rec.ID, &rec.TaskID, &rec.GateType, &rec.Status, &rec.BaselineCommit, &rec.ArtifactHash, &rec.PlanHash, &rec.LeaseToken, &rec.RequestedBy, &createdStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ApprovalRecord{}, ErrNotFound
		}
		return domain.ApprovalRecord{}, err
	}
	rec.CreatedAt, _ = parseTime(createdStr)
	rec.Status = status
	rec.DecidedBy = decidedBy
	rec.Reason = reason
	rec.DecidedAt = &now

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE approvals SET status = ?, decided_by = ?, reason = ?, decided_at = ? WHERE id = ?`,
		string(status), decidedBy, reason, formatTime(now), rec.ID,
	); err != nil {
		return domain.ApprovalRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.ApprovalRecord{}, err
	}
	return rec, nil
}

// ListApprovals returns approval history for a task.
func (s *SQLiteStore) ListApprovals(ctx context.Context, taskID string) ([]domain.ApprovalRecord, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, task_id, gate_type, status, baseline_commit, artifact_hash, plan_hash, lease_token, requested_by, decided_by, reason, created_at, decided_at
		 FROM approvals WHERE task_id = ? ORDER BY created_at DESC`,
		taskID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.ApprovalRecord
	for rows.Next() {
		var rec domain.ApprovalRecord
		var createdStr string
		var decidedStr sql.NullString
		if err := rows.Scan(
			&rec.ID, &rec.TaskID, &rec.GateType, &rec.Status,
			&rec.BaselineCommit, &rec.ArtifactHash, &rec.PlanHash, &rec.LeaseToken,
			&rec.RequestedBy, &rec.DecidedBy, &rec.Reason, &createdStr, &decidedStr,
		); err != nil {
			return nil, err
		}
		rec.CreatedAt, _ = parseTime(createdStr)
		rec.DecidedAt, _ = parseNullTime(decidedStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// RegisterNode creates or updates a node record with a hashed authentication token.
func (s *SQLiteStore) RegisterNode(ctx context.Context, node domain.NodeInfo, rawToken string) (domain.NodeInfo, error) {
	if node.Name == "" || rawToken == "" {
		return domain.NodeInfo{}, errors.New("node name and token are required")
	}
	if node.ID == "" {
		node.ID = "node-" + uuid.NewString()[:8]
	}
	if node.Status == "" {
		node.Status = string(domain.NodeStatusOnline)
	}
	if node.ProtocolVersion == "" {
		node.ProtocolVersion = nodeproto.ProtocolVersion
	}
	now := s.now()
	ts := formatTime(now)
	node.LastHeartbeat = now
	node.CreatedAt = now
	node.UpdatedAt = now
	node.TokenHash = hashToken(rawToken)
	capsJSON, _ := json.Marshal(node.Capabilities)
	telJSON := "{}"
	if node.Telemetry != nil {
		b, _ := json.Marshal(node.Telemetry)
		telJSON = string(b)
	}
	polJSON := "{}"
	if node.AuthorizedPolicy != nil {
		pol := *node.AuthorizedPolicy
		pol.Normalize()
		b, _ := json.Marshal(pol)
		polJSON = string(b)
	}
	var tokExp any
	if node.TokenExpiresAt != nil {
		tokExp = formatTime(*node.TokenExpiresAt)
	}

	_, err := s.db.ExecContext(
		ctx,
		`INSERT INTO nodes (
			id, name, role, protocol_version, capabilities_json, telemetry_json, authorized_policy_json,
			status, token_hash, token_expires_at, last_heartbeat, lease_epoch, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
		   role = excluded.role,
		   protocol_version = excluded.protocol_version,
		   capabilities_json = excluded.capabilities_json,
		   telemetry_json = excluded.telemetry_json,
		   authorized_policy_json = excluded.authorized_policy_json,
		   status = excluded.status,
		   token_hash = excluded.token_hash,
		   token_expires_at = excluded.token_expires_at,
		   revoked_at = NULL,
		   last_heartbeat = excluded.last_heartbeat,
		   lease_epoch = nodes.lease_epoch + 1,
		   updated_at = excluded.updated_at`,
		node.ID, node.Name, string(node.Role), node.ProtocolVersion, string(capsJSON), telJSON, polJSON,
		node.Status, node.TokenHash, tokExp, ts, node.LeaseEpoch, ts, ts,
	)
	if err != nil {
		return domain.NodeInfo{}, err
	}

	out, err := s.GetNodeByName(ctx, node.Name)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	return out, nil
}

// HeartbeatNode authenticates a node by token hash and updates its liveness and capabilities.
func (s *SQLiteStore) HeartbeatNode(ctx context.Context, nodeID, rawToken, status string, caps map[string]string) (domain.NodeInfo, error) {
	now := s.now()
	var existingHash, currStatus string
	var tokExpStr, revStr sql.NullString
	err := s.db.QueryRowContext(
		ctx,
		`SELECT token_hash, status, token_expires_at, revoked_at FROM nodes WHERE id = ?`,
		nodeID,
	).Scan(&existingHash, &currStatus, &tokExpStr, &revStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NodeInfo{}, ErrNotFound
		}
		return domain.NodeInfo{}, err
	}
	if !hashEqual(rawToken, existingHash) {
		return domain.NodeInfo{}, ErrInvalidAuth
	}
	if currStatus == string(domain.NodeStatusRevoked) || (revStr.Valid && revStr.String != "") {
		return domain.NodeInfo{}, ErrNodeRevoked
	}
	if expAt, pErr := parseNullTime(tokExpStr); pErr == nil && expAt != nil && !expAt.After(now) {
		return domain.NodeInfo{}, ErrTokenExpired
	}
	if currStatus == string(domain.NodeStatusQuarantined) {
		status = string(domain.NodeStatusQuarantined)
	} else if currStatus == string(domain.NodeStatusDraining) && (status == "" || status == string(domain.NodeStatusOnline)) {
		status = string(domain.NodeStatusDraining)
	} else if status == "" {
		status = string(domain.NodeStatusOnline)
	}
	capsJSON, _ := json.Marshal(caps)
	ts := formatTime(now)
	if _, err := s.db.ExecContext(
		ctx,
		`UPDATE nodes SET status = ?, capabilities_json = ?, last_heartbeat = ?, updated_at = ? WHERE id = ?`,
		status, string(capsJSON), ts, ts, nodeID,
	); err != nil {
		return domain.NodeInfo{}, err
	}
	return s.GetNode(ctx, nodeID)
}

// ListNodes returns all registered nodes ordered by name.
func (s *SQLiteStore) ListNodes(ctx context.Context) ([]domain.NodeInfo, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT `+nodeSelectCols+` FROM nodes ORDER BY name ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.NodeInfo
	for rows.Next() {
		n, err := scanNodeInfo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// CheckAndReserveQuota atomically enforces and reserves resource/provider budget units.
func (s *SQLiteStore) CheckAndReserveQuota(ctx context.Context, providerID, accountID, windowKey string, units, limit int) error {
	if limit <= 0 || units <= 0 {
		return nil
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO provider_quotas (provider_id, account_id, window_key, used_units, limit_units, updated_at)
		 VALUES (?, ?, ?, 0, ?, ?)`,
		providerID, accountID, windowKey, limit, formatTime(now),
	)
	if err != nil {
		return err
	}

	var used int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT used_units FROM provider_quotas WHERE provider_id = ? AND account_id = ? AND window_key = ?`,
		providerID, accountID, windowKey,
	).Scan(&used); err != nil {
		return err
	}
	if used+units > limit {
		return fmt.Errorf("%w: %s/%s used %d + %d > limit %d", ErrQuotaExceeded, providerID, accountID, used, units, limit)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE provider_quotas SET used_units = used_units + ?, limit_units = ?, updated_at = ?
		 WHERE provider_id = ? AND account_id = ? AND window_key = ?`,
		units, limit, formatTime(now), providerID, accountID, windowKey,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// RecoverInFlightTasks recovers interrupted in-flight tasks on startup or lease expiry,
// bumping their fencing tokens so dead workers can never commit stale results.
func (s *SQLiteStore) RecoverInFlightTasks(ctx context.Context, localOwnerPrefix string) ([]domain.Task, error) {
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskSelectCols+` FROM tasks`)
	if err != nil {
		return nil, err
	}
	var candidates []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !domain.IsInFlight(t.State) {
			continue
		}
		expired := t.LeaseExpiresAt == nil || !t.LeaseExpiresAt.After(now)
		ownedLocally := localOwnerPrefix != "" && strings.HasPrefix(t.LeaseOwner, localOwnerPrefix)
		if expired || ownedLocally || t.LeaseOwner == "" {
			candidates = append(candidates, t)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var recovered []domain.Task
	for _, t := range candidates {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		curr, err := getTaskTx(ctx, tx, t.ID)
		if err != nil {
			_ = tx.Rollback()
			continue
		}
		if !domain.IsInFlight(curr.State) {
			_ = tx.Rollback()
			continue
		}

		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}

		prevState := curr.State
		curr.LeaseToken = nextTok
		curr.LeaseOwner = ""
		curr.LeaseExpiresAt = nil
		curr.UpdatedAt = now

		if curr.State == domain.StateCancelling {
			curr.State = domain.StateCancelled
			curr.CompletedAt = &now
		} else {
			curr.RetryCount++
			if curr.RetryCount <= curr.MaxRetries {
				curr.State = domain.StateQueued
			} else {
				curr.State = domain.StateEscalated
				curr.MASTFailureCode = "RECOVERY_RETRIES_EXCEEDED"
				curr.ErrorMessage = fmt.Sprintf("interrupted in state %s; retry_count=%d exceeded max_retries=%d", prevState, curr.RetryCount, curr.MaxRetries)
				curr.CompletedAt = &now
			}
		}

		if _, err := updateTaskFieldsTx(ctx, tx, curr, nil); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		payload, _ := json.Marshal(map[string]any{
			"previous_state": prevState,
			"recovered_to":   curr.State,
			"retry_count":    curr.RetryCount,
			"lease_token":    curr.LeaseToken,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      curr.ID,
			ProjectID:   curr.ProjectID,
			Type:        "task.recovered",
			Actor:       "control_plane",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		s.broadcast(ev)
		recovered = append(recovered, curr)
	}
	if err := s.recoverP3InFlight(ctx, localOwnerPrefix, now); err != nil {
		return nil, err
	}
	if err := s.recoverP4InFlight(ctx, localOwnerPrefix, now); err != nil {
		return nil, err
	}
	return recovered, nil
}
