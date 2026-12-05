package store

import (
	"database/sql"
	"fmt"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

INSERT OR IGNORE INTO meta (key, value) VALUES ('schema_version', '2');
INSERT OR IGNORE INTO meta (key, value) VALUES ('lease_counter', '0');

CREATE TABLE IF NOT EXISTS projects (
	id                  TEXT PRIMARY KEY,
	name                TEXT NOT NULL UNIQUE,
	repo_path           TEXT NOT NULL,
	default_branch      TEXT NOT NULL,
	verify_command      TEXT NOT NULL DEFAULT '',
	require_approval    INTEGER NOT NULL DEFAULT 0,
	security_lab_scope  INTEGER NOT NULL DEFAULT 0,
	scope_manifest_path TEXT NOT NULL DEFAULT '',
	created_at          TEXT NOT NULL,
	updated_at          TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tasks (
	id                    TEXT PRIMARY KEY,
	idempotency_key       TEXT UNIQUE,
	project_id            TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	title                 TEXT NOT NULL,
	description           TEXT NOT NULL,
	complexity            TEXT NOT NULL,
	provider_id           TEXT NOT NULL,
	sublead_a_provider_id TEXT NOT NULL DEFAULT '',
	sublead_b_provider_id TEXT NOT NULL DEFAULT '',
	sublead_a_account_id  TEXT NOT NULL DEFAULT '',
	sublead_b_account_id  TEXT NOT NULL DEFAULT '',
	state                 TEXT NOT NULL,
	pre_pause_state       TEXT NOT NULL DEFAULT '',
	priority              INTEGER NOT NULL DEFAULT 0,
	baseline_commit       TEXT NOT NULL DEFAULT '',
	workspace_path        TEXT NOT NULL DEFAULT '',
	assigned_node_id      TEXT NOT NULL DEFAULT '',
	lease_owner           TEXT NOT NULL DEFAULT '',
	lease_token           INTEGER NOT NULL DEFAULT 0,
	lease_expires_at      TEXT,
	verify_command        TEXT NOT NULL DEFAULT '',
	require_approval      INTEGER NOT NULL DEFAULT 0,
	spec_payload          TEXT NOT NULL DEFAULT '',
	tool_category         TEXT NOT NULL DEFAULT 'standard',
	max_retries           INTEGER NOT NULL DEFAULT 2,
	retry_count           INTEGER NOT NULL DEFAULT 0,
	max_rework_cycles     INTEGER NOT NULL DEFAULT 2,
	rework_count          INTEGER NOT NULL DEFAULT 0,
	max_debate_rounds     INTEGER NOT NULL DEFAULT 2,
	max_provider_calls    INTEGER NOT NULL DEFAULT 10,
	budget_seconds        INTEGER NOT NULL DEFAULT 300,
	debate_budget_seconds INTEGER NOT NULL DEFAULT 120,
	synthesized_plan_hash TEXT NOT NULL DEFAULT '',
	mast_failure_code     TEXT NOT NULL DEFAULT '',
	error_message         TEXT NOT NULL DEFAULT '',
	created_at            TEXT NOT NULL,
	updated_at            TEXT NOT NULL,
	completed_at          TEXT
);

CREATE INDEX IF NOT EXISTS idx_tasks_state_priority ON tasks(state, priority DESC, created_at ASC);
CREATE INDEX IF NOT EXISTS idx_tasks_project ON tasks(project_id, created_at DESC);

CREATE TABLE IF NOT EXISTS task_dependencies (
	task_id            TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	depends_on_task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	PRIMARY KEY (task_id, depends_on_task_id)
);

CREATE TABLE IF NOT EXISTS task_ledgers (
	task_id              TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
	baseline_sha         TEXT NOT NULL DEFAULT '',
	known_facts_json     TEXT NOT NULL DEFAULT '[]',
	assumptions_json     TEXT NOT NULL DEFAULT '[]',
	plan_steps_json      TEXT NOT NULL DEFAULT '[]',
	rework_feedback_json TEXT NOT NULL DEFAULT '[]',
	updated_at           TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS progress_ledgers (
	task_id             TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
	current_step        TEXT NOT NULL DEFAULT '',
	loop_count          INTEGER NOT NULL DEFAULT 0,
	repeated_fail_count INTEGER NOT NULL DEFAULT 0,
	last_attempt_hash   TEXT NOT NULL DEFAULT '',
	stalled             INTEGER NOT NULL DEFAULT 0,
	stall_reason        TEXT NOT NULL DEFAULT '',
	next_action         TEXT NOT NULL DEFAULT '',
	updated_at          TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS hypotheses (
	id                TEXT PRIMARY KEY,
	task_id           TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	agent_role        TEXT NOT NULL,
	round             INTEGER NOT NULL,
	commitment_sha256 TEXT NOT NULL,
	payload_json      TEXT NOT NULL,
	revealed          INTEGER NOT NULL DEFAULT 0,
	created_at        TEXT NOT NULL,
	revealed_at       TEXT,
	UNIQUE(task_id, agent_role, round)
);

CREATE TABLE IF NOT EXISTS sublead_submissions (
	id               TEXT NOT NULL,
	task_id          TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	attempt          INTEGER NOT NULL,
	round            INTEGER NOT NULL,
	agent_role       TEXT NOT NULL,
	provider_id      TEXT NOT NULL DEFAULT '',
	baseline_commit  TEXT NOT NULL,
	canonical_sha256 TEXT NOT NULL,
	payload_json     TEXT NOT NULL,
	revealed         INTEGER NOT NULL DEFAULT 0,
	lease_token      INTEGER NOT NULL DEFAULT 0,
	created_at       TEXT NOT NULL,
	revealed_at      TEXT,
	PRIMARY KEY (task_id, attempt, round, agent_role)
);

CREATE TABLE IF NOT EXISTS debate_rounds (
	task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	attempt     INTEGER NOT NULL,
	round       INTEGER NOT NULL,
	round_json  TEXT NOT NULL,
	lease_token INTEGER NOT NULL DEFAULT 0,
	created_at  TEXT NOT NULL,
	PRIMARY KEY (task_id, attempt, round)
);

CREATE TABLE IF NOT EXISTS synthesized_plans (
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	attempt         INTEGER NOT NULL,
	plan_id         TEXT NOT NULL,
	baseline_commit TEXT NOT NULL,
	plan_sha256     TEXT NOT NULL,
	plan_json       TEXT NOT NULL,
	decision_json   TEXT NOT NULL,
	validated       INTEGER NOT NULL DEFAULT 0,
	lease_token     INTEGER NOT NULL DEFAULT 0,
	created_at      TEXT NOT NULL,
	PRIMARY KEY (task_id, attempt)
);

CREATE TABLE IF NOT EXISTS debate_telemetry (
	task_id        TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	attempt        INTEGER NOT NULL,
	telemetry_json TEXT NOT NULL,
	updated_at     TEXT NOT NULL,
	PRIMARY KEY (task_id, attempt)
);

CREATE TABLE IF NOT EXISTS evidence (
	id                TEXT PRIMARY KEY,
	task_id           TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	attempt           INTEGER NOT NULL DEFAULT 0,
	lease_token       INTEGER NOT NULL DEFAULT 0,
	plan_hash         TEXT NOT NULL DEFAULT '',
	operation_id      TEXT NOT NULL DEFAULT '',
	spec_sha256       TEXT NOT NULL DEFAULT '',
	execution_backend TEXT NOT NULL DEFAULT '',
	blocked           INTEGER NOT NULL DEFAULT 0,
	step              TEXT NOT NULL,
	commit_sha        TEXT NOT NULL,
	artifact_hash     TEXT NOT NULL,
	command           TEXT NOT NULL,
	exit_code         INTEGER NOT NULL,
	stdout_excerpt    TEXT NOT NULL,
	stderr_excerpt    TEXT NOT NULL,
	duration_ms       INTEGER NOT NULL,
	verified          INTEGER NOT NULL,
	created_at        TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_evidence_task ON evidence(task_id, created_at ASC);

CREATE TABLE IF NOT EXISTS approvals (
	id              TEXT PRIMARY KEY,
	task_id         TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	gate_type       TEXT NOT NULL,
	status          TEXT NOT NULL,
	baseline_commit TEXT NOT NULL DEFAULT '',
	artifact_hash   TEXT NOT NULL DEFAULT '',
	plan_hash       TEXT NOT NULL DEFAULT '',
	lease_token     INTEGER NOT NULL DEFAULT 0,
	requested_by    TEXT NOT NULL,
	decided_by      TEXT NOT NULL DEFAULT '',
	reason          TEXT NOT NULL DEFAULT '',
	created_at      TEXT NOT NULL,
	decided_at      TEXT
);

CREATE INDEX IF NOT EXISTS idx_approvals_task ON approvals(task_id, created_at DESC);

CREATE TABLE IF NOT EXISTS checkpoints (
	id             TEXT PRIMARY KEY,
	task_id        TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	state          TEXT NOT NULL,
	step           TEXT NOT NULL,
	baseline_sha   TEXT NOT NULL,
	workspace_path TEXT NOT NULL,
	metadata_json  TEXT NOT NULL,
	created_at     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_checkpoints_task ON checkpoints(task_id, created_at DESC);

CREATE TABLE IF NOT EXISTS nodes (
	id                TEXT PRIMARY KEY,
	name              TEXT NOT NULL UNIQUE,
	role              TEXT NOT NULL,
	capabilities_json TEXT NOT NULL DEFAULT '{}',
	status            TEXT NOT NULL,
	token_hash        TEXT NOT NULL,
	last_heartbeat    TEXT NOT NULL,
	lease_epoch       INTEGER NOT NULL DEFAULT 0,
	created_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS provider_quotas (
	provider_id TEXT NOT NULL,
	account_id  TEXT NOT NULL,
	window_key  TEXT NOT NULL,
	used_units  INTEGER NOT NULL DEFAULT 0,
	limit_units INTEGER NOT NULL DEFAULT 0,
	updated_at  TEXT NOT NULL,
	PRIMARY KEY (provider_id, account_id, window_key)
);

CREATE TABLE IF NOT EXISTS events (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id      TEXT NOT NULL DEFAULT '',
	project_id   TEXT NOT NULL DEFAULT '',
	type         TEXT NOT NULL,
	actor        TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '{}',
	created_at   TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, seq ASC);
`

func migrateV2(db *sql.DB) error {
	taskCols := []struct {
		name string
		ddl  string
	}{
		{"sublead_a_provider_id", `ALTER TABLE tasks ADD COLUMN sublead_a_provider_id TEXT NOT NULL DEFAULT ''`},
		{"sublead_b_provider_id", `ALTER TABLE tasks ADD COLUMN sublead_b_provider_id TEXT NOT NULL DEFAULT ''`},
		{"sublead_a_account_id", `ALTER TABLE tasks ADD COLUMN sublead_a_account_id TEXT NOT NULL DEFAULT ''`},
		{"sublead_b_account_id", `ALTER TABLE tasks ADD COLUMN sublead_b_account_id TEXT NOT NULL DEFAULT ''`},
		{"max_provider_calls", `ALTER TABLE tasks ADD COLUMN max_provider_calls INTEGER NOT NULL DEFAULT 10`},
		{"debate_budget_seconds", `ALTER TABLE tasks ADD COLUMN debate_budget_seconds INTEGER NOT NULL DEFAULT 120`},
		{"synthesized_plan_hash", `ALTER TABLE tasks ADD COLUMN synthesized_plan_hash TEXT NOT NULL DEFAULT ''`},
	}
	if err := ensureColumns(db, "tasks", taskCols); err != nil {
		return err
	}

	approvalCols := []struct {
		name string
		ddl  string
	}{
		{"baseline_commit", `ALTER TABLE approvals ADD COLUMN baseline_commit TEXT NOT NULL DEFAULT ''`},
		{"artifact_hash", `ALTER TABLE approvals ADD COLUMN artifact_hash TEXT NOT NULL DEFAULT ''`},
		{"plan_hash", `ALTER TABLE approvals ADD COLUMN plan_hash TEXT NOT NULL DEFAULT ''`},
		{"lease_token", `ALTER TABLE approvals ADD COLUMN lease_token INTEGER NOT NULL DEFAULT 0`},
	}
	if err := ensureColumns(db, "approvals", approvalCols); err != nil {
		return err
	}

	_, err := db.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('schema_version', '2')`)
	return err
}

func migrateV3(db *sql.DB) error {
	evidenceCols := []struct {
		name string
		ddl  string
	}{
		{"attempt", `ALTER TABLE evidence ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0`},
		{"lease_token", `ALTER TABLE evidence ADD COLUMN lease_token INTEGER NOT NULL DEFAULT 0`},
		{"plan_hash", `ALTER TABLE evidence ADD COLUMN plan_hash TEXT NOT NULL DEFAULT ''`},
		{"operation_id", `ALTER TABLE evidence ADD COLUMN operation_id TEXT NOT NULL DEFAULT ''`},
		{"spec_sha256", `ALTER TABLE evidence ADD COLUMN spec_sha256 TEXT NOT NULL DEFAULT ''`},
		{"execution_backend", `ALTER TABLE evidence ADD COLUMN execution_backend TEXT NOT NULL DEFAULT ''`},
		{"blocked", `ALTER TABLE evidence ADD COLUMN blocked INTEGER NOT NULL DEFAULT 0`},
	}
	if err := ensureColumns(db, "evidence", evidenceCols); err != nil {
		return err
	}
	_, err := db.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('schema_version', '3')`)
	return err
}

func migrateV4(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS child_tasks (
			id                         TEXT PRIMARY KEY,
			parent_task_id             TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			parent_attempt             INTEGER NOT NULL,
			plan_task_id               TEXT NOT NULL,
			title                      TEXT NOT NULL,
			module                     TEXT NOT NULL DEFAULT '',
			approved_plan_hash         TEXT NOT NULL,
			baseline_commit            TEXT NOT NULL,
			dependency_candidate_base  TEXT NOT NULL DEFAULT '',
			expected_interfaces_json   TEXT NOT NULL DEFAULT '[]',
			acceptance_criteria_json   TEXT NOT NULL DEFAULT '[]',
			authorized_scope_json      TEXT NOT NULL DEFAULT '[]',
			verify_command             TEXT NOT NULL DEFAULT '',
			resource_request_json      TEXT NOT NULL DEFAULT '{}',
			execution_permissions_json TEXT NOT NULL DEFAULT '{}',
			provider_id                TEXT NOT NULL,
			account_id                 TEXT NOT NULL DEFAULT '',
			assigned_worker_id         TEXT NOT NULL DEFAULT '',
			assigned_worker_role       TEXT NOT NULL DEFAULT '',
			priority                   INTEGER NOT NULL DEFAULT 0,
			max_retries                INTEGER NOT NULL DEFAULT 2,
			retry_count                INTEGER NOT NULL DEFAULT 0,
			max_rework_cycles          INTEGER NOT NULL DEFAULT 2,
			rework_count               INTEGER NOT NULL DEFAULT 0,
			budget_seconds             INTEGER NOT NULL DEFAULT 300,
			state                      TEXT NOT NULL,
			current_attempt            INTEGER NOT NULL DEFAULT 0,
			lease_owner                TEXT NOT NULL DEFAULT '',
			lease_token                INTEGER NOT NULL DEFAULT 0,
			lease_expires_at           TEXT,
			workspace_id               TEXT NOT NULL DEFAULT '',
			workspace_path             TEXT NOT NULL DEFAULT '',
			artifact_id                TEXT NOT NULL DEFAULT '',
			artifact_hash              TEXT NOT NULL DEFAULT '',
			diff_hash                  TEXT NOT NULL DEFAULT '',
			integrated_commit          TEXT NOT NULL DEFAULT '',
			result_json                TEXT NOT NULL DEFAULT '',
			conflict_report_json       TEXT NOT NULL DEFAULT '',
			rework_feedback_json       TEXT NOT NULL DEFAULT '[]',
			mast_failure_code          TEXT NOT NULL DEFAULT '',
			error_message              TEXT NOT NULL DEFAULT '',
			queued_at                  TEXT,
			started_at                 TEXT,
			completed_at               TEXT,
			created_at                 TEXT NOT NULL,
			updated_at                 TEXT NOT NULL,
			UNIQUE(parent_task_id, parent_attempt, plan_task_id)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_child_tasks_parent ON child_tasks(parent_task_id, parent_attempt, state);`,
		`CREATE TABLE IF NOT EXISTS child_task_dependencies (
			child_task_id      TEXT NOT NULL REFERENCES child_tasks(id) ON DELETE CASCADE,
			depends_on_child_id TEXT NOT NULL REFERENCES child_tasks(id) ON DELETE CASCADE,
			PRIMARY KEY (child_task_id, depends_on_child_id)
		);`,
		`CREATE TABLE IF NOT EXISTS child_attempts (
			id                    TEXT PRIMARY KEY,
			child_task_id         TEXT NOT NULL REFERENCES child_tasks(id) ON DELETE CASCADE,
			parent_task_id        TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			attempt_number        INTEGER NOT NULL,
			worker_id             TEXT NOT NULL DEFAULT '',
			worker_role           TEXT NOT NULL DEFAULT '',
			provider_id           TEXT NOT NULL,
			account_id            TEXT NOT NULL DEFAULT '',
			node_id               TEXT NOT NULL DEFAULT '',
			lease_token           INTEGER NOT NULL,
			workspace_id          TEXT NOT NULL DEFAULT '',
			workspace_path        TEXT NOT NULL DEFAULT '',
			base_commit           TEXT NOT NULL DEFAULT '',
			candidate_base_commit TEXT NOT NULL DEFAULT '',
			status                TEXT NOT NULL,
			exit_code             INTEGER NOT NULL DEFAULT 0,
			diff_hash             TEXT NOT NULL DEFAULT '',
			artifact_path         TEXT NOT NULL DEFAULT '',
			artifact_hash         TEXT NOT NULL DEFAULT '',
			changed_files_json    TEXT NOT NULL DEFAULT '[]',
			result_json           TEXT NOT NULL DEFAULT '',
			error_message         TEXT NOT NULL DEFAULT '',
			observed_mem_bytes    INTEGER NOT NULL DEFAULT 0,
			queue_wait_ms         INTEGER NOT NULL DEFAULT 0,
			duration_ms           INTEGER NOT NULL DEFAULT 0,
			started_at            TEXT NOT NULL,
			completed_at          TEXT,
			UNIQUE(child_task_id, attempt_number)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_child_attempts_child ON child_attempts(child_task_id, attempt_number DESC);`,
		`CREATE TABLE IF NOT EXISTS integration_queue (
			id                    TEXT PRIMARY KEY,
			parent_task_id        TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			child_task_id         TEXT NOT NULL REFERENCES child_tasks(id) ON DELETE CASCADE,
			attempt_id            TEXT NOT NULL,
			attempt_number        INTEGER NOT NULL,
			lease_token           INTEGER NOT NULL,
			approved_plan_hash    TEXT NOT NULL,
			candidate_base_commit TEXT NOT NULL DEFAULT '',
			integrated_commit     TEXT NOT NULL DEFAULT '',
			artifact_path         TEXT NOT NULL,
			artifact_hash         TEXT NOT NULL,
			diff_hash             TEXT NOT NULL,
			state                 TEXT NOT NULL,
			conflict_report_json  TEXT NOT NULL DEFAULT '',
			verification_ev_id    TEXT NOT NULL DEFAULT '',
			created_at            TEXT NOT NULL,
			updated_at            TEXT NOT NULL
		);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_integration_accepted_once ON integration_queue(child_task_id) WHERE state = 'ACCEPTED';`,
		`CREATE INDEX IF NOT EXISTS idx_integration_parent ON integration_queue(parent_task_id, state, created_at ASC);`,
		`CREATE TABLE IF NOT EXISTS integration_checkpoints (
			parent_task_id               TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			parent_attempt               INTEGER NOT NULL,
			baseline_commit              TEXT NOT NULL,
			candidate_commit             TEXT NOT NULL,
			candidate_workspace          TEXT NOT NULL,
			integrated_child_ids_json    TEXT NOT NULL DEFAULT '[]',
			integrated_artifact_map_json TEXT NOT NULL DEFAULT '{}',
			updated_at                   TEXT NOT NULL,
			PRIMARY KEY (parent_task_id, parent_attempt)
		);`,
		`CREATE TABLE IF NOT EXISTS p3_telemetry (
			parent_task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			parent_attempt INTEGER NOT NULL,
			telemetry_json TEXT NOT NULL,
			updated_at     TEXT NOT NULL,
			PRIMARY KEY (parent_task_id, parent_attempt)
		);`,
		`INSERT OR REPLACE INTO meta (key, value) VALUES ('schema_version', '4');`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("migrate v4: %w", err)
		}
	}
	return nil
}

func migrateV5(db *sql.DB) error {
	nodeCols := []struct {
		name string
		ddl  string
	}{
		{"protocol_version", `ALTER TABLE nodes ADD COLUMN protocol_version TEXT NOT NULL DEFAULT 'haise.node.v1'`},
		{"telemetry_json", `ALTER TABLE nodes ADD COLUMN telemetry_json TEXT NOT NULL DEFAULT '{}'`},
		{"authorized_policy_json", `ALTER TABLE nodes ADD COLUMN authorized_policy_json TEXT NOT NULL DEFAULT '{}'`},
		{"token_expires_at", `ALTER TABLE nodes ADD COLUMN token_expires_at TEXT`},
		{"revoked_at", `ALTER TABLE nodes ADD COLUMN revoked_at TEXT`},
		{"failure_count", `ALTER TABLE nodes ADD COLUMN failure_count INTEGER NOT NULL DEFAULT 0`},
		{"last_error", `ALTER TABLE nodes ADD COLUMN last_error TEXT NOT NULL DEFAULT ''`},
		{"drain_reason", `ALTER TABLE nodes ADD COLUMN drain_reason TEXT NOT NULL DEFAULT ''`},
		{"quarantine_reason", `ALTER TABLE nodes ADD COLUMN quarantine_reason TEXT NOT NULL DEFAULT ''`},
		{"updated_at", `ALTER TABLE nodes ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''`},
	}
	if err := ensureColumns(db, "nodes", nodeCols); err != nil {
		return err
	}

	childCols := []struct {
		name string
		ddl  string
	}{
		{"target_node_id", `ALTER TABLE child_tasks ADD COLUMN target_node_id TEXT NOT NULL DEFAULT ''`},
	}
	if err := ensureColumns(db, "child_tasks", childCols); err != nil {
		return err
	}

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS node_enrollment_tokens (
			id                     TEXT PRIMARY KEY,
			node_name              TEXT NOT NULL,
			allowed_role           TEXT NOT NULL,
			token_hash             TEXT NOT NULL UNIQUE,
			authorized_policy_json TEXT NOT NULL DEFAULT '{}',
			created_by             TEXT NOT NULL,
			expires_at             TEXT NOT NULL,
			used_at                TEXT,
			used_by_node_id        TEXT NOT NULL DEFAULT '',
			revoked_at             TEXT,
			created_at             TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_enrollment_tokens_hash ON node_enrollment_tokens(token_hash);`,
		`CREATE INDEX IF NOT EXISTS idx_enrollment_tokens_exp ON node_enrollment_tokens(expires_at);`,
		`CREATE TABLE IF NOT EXISTS node_assignments (
			id                        TEXT PRIMARY KEY,
			parent_task_id            TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
			child_task_id             TEXT NOT NULL REFERENCES child_tasks(id) ON DELETE CASCADE,
			attempt_number            INTEGER NOT NULL,
			plan_task_id              TEXT NOT NULL,
			node_id                   TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
			workspace_id              TEXT NOT NULL DEFAULT '',
			plan_hash                 TEXT NOT NULL,
			baseline_commit           TEXT NOT NULL,
			dependency_candidate_hash TEXT NOT NULL DEFAULT '',
			lease_token               INTEGER NOT NULL,
			lease_expires_at          TEXT NOT NULL,
			request_id                TEXT NOT NULL DEFAULT '',
			state                     TEXT NOT NULL,
			cancel_requested          INTEGER NOT NULL DEFAULT 0,
			source_bundle_hash        TEXT NOT NULL DEFAULT '',
			source_bundle_bytes       INTEGER NOT NULL DEFAULT 0,
			artifact_path             TEXT NOT NULL DEFAULT '',
			artifact_hash             TEXT NOT NULL DEFAULT '',
			artifact_bytes            INTEGER NOT NULL DEFAULT 0,
			manifest_json             TEXT NOT NULL DEFAULT '',
			execution_backend         TEXT NOT NULL DEFAULT '',
			result_json               TEXT NOT NULL DEFAULT '',
			error_message             TEXT NOT NULL DEFAULT '',
			assigned_at               TEXT NOT NULL,
			renewed_at                TEXT,
			completed_at              TEXT,
			updated_at                TEXT NOT NULL
		);`,
		`CREATE INDEX IF NOT EXISTS idx_node_assignments_node ON node_assignments(node_id, state);`,
		`CREATE INDEX IF NOT EXISTS idx_node_assignments_child ON node_assignments(child_task_id, attempt_number DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_node_assignments_expiry ON node_assignments(state, lease_expires_at);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_node_assignments_active_child ON node_assignments(child_task_id) WHERE state IN ('ASSIGNED', 'RUNNING', 'CANCELLING', 'ARTIFACT_RECEIVED');`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_node_assignments_req ON node_assignments(node_id, request_id) WHERE request_id != '';`,
		`CREATE TABLE IF NOT EXISTS p4_metrics (
			scope_id                   TEXT PRIMARY KEY,
			heartbeat_requests         INTEGER NOT NULL DEFAULT 0,
			heartbeat_bytes            INTEGER NOT NULL DEFAULT 0,
			assignments_created        INTEGER NOT NULL DEFAULT 0,
			assignments_expired        INTEGER NOT NULL DEFAULT 0,
			assignments_reassigned     INTEGER NOT NULL DEFAULT 0,
			source_bytes_transferred   INTEGER NOT NULL DEFAULT 0,
			artifact_bytes_transferred INTEGER NOT NULL DEFAULT 0,
			scheduling_latency_ms_last REAL NOT NULL DEFAULT 0,
			assignment_latency_ms_last REAL NOT NULL DEFAULT 0,
			artifact_transfer_ms_last  REAL NOT NULL DEFAULT 0,
			recovery_duration_ms_last  REAL NOT NULL DEFAULT 0,
			updated_at                 TEXT NOT NULL
		);`,
		`INSERT OR REPLACE INTO meta (key, value) VALUES ('schema_version', '5');`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("migrate v5: %w", err)
		}
	}
	return nil
}

func ensureColumns(db *sql.DB, table string, cols []struct {
	name string
	ddl  string
}) error {
	rows, err := db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, c := range cols {
		if !existing[c.name] {
			if _, err := db.Exec(c.ddl); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", table, c.name, err)
			}
		}
	}
	return nil
}
