package store

const schemaSQL = `
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

INSERT OR IGNORE INTO meta (key, value) VALUES ('schema_version', '1');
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
	id                TEXT PRIMARY KEY,
	idempotency_key   TEXT UNIQUE,
	project_id        TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	title             TEXT NOT NULL,
	description       TEXT NOT NULL,
	complexity        TEXT NOT NULL,
	provider_id       TEXT NOT NULL,
	state             TEXT NOT NULL,
	pre_pause_state   TEXT NOT NULL DEFAULT '',
	priority          INTEGER NOT NULL DEFAULT 0,
	baseline_commit   TEXT NOT NULL DEFAULT '',
	workspace_path    TEXT NOT NULL DEFAULT '',
	assigned_node_id  TEXT NOT NULL DEFAULT '',
	lease_owner       TEXT NOT NULL DEFAULT '',
	lease_token       INTEGER NOT NULL DEFAULT 0,
	lease_expires_at  TEXT,
	verify_command    TEXT NOT NULL DEFAULT '',
	require_approval  INTEGER NOT NULL DEFAULT 0,
	spec_payload      TEXT NOT NULL DEFAULT '',
	tool_category     TEXT NOT NULL DEFAULT 'standard',
	max_retries       INTEGER NOT NULL DEFAULT 2,
	retry_count       INTEGER NOT NULL DEFAULT 0,
	max_rework_cycles INTEGER NOT NULL DEFAULT 2,
	rework_count      INTEGER NOT NULL DEFAULT 0,
	max_debate_rounds INTEGER NOT NULL DEFAULT 2,
	budget_seconds    INTEGER NOT NULL DEFAULT 300,
	mast_failure_code TEXT NOT NULL DEFAULT '',
	error_message     TEXT NOT NULL DEFAULT '',
	created_at        TEXT NOT NULL,
	updated_at        TEXT NOT NULL,
	completed_at      TEXT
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

CREATE TABLE IF NOT EXISTS evidence (
	id             TEXT PRIMARY KEY,
	task_id        TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	step           TEXT NOT NULL,
	commit_sha     TEXT NOT NULL,
	artifact_hash  TEXT NOT NULL,
	command        TEXT NOT NULL,
	exit_code      INTEGER NOT NULL,
	stdout_excerpt TEXT NOT NULL,
	stderr_excerpt TEXT NOT NULL,
	duration_ms    INTEGER NOT NULL,
	verified       INTEGER NOT NULL,
	created_at     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_evidence_task ON evidence(task_id, created_at ASC);

CREATE TABLE IF NOT EXISTS approvals (
	id           TEXT PRIMARY KEY,
	task_id      TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
	gate_type    TEXT NOT NULL,
	status       TEXT NOT NULL,
	requested_by TEXT NOT NULL,
	decided_by   TEXT NOT NULL DEFAULT '',
	reason       TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL,
	decided_at   TEXT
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
