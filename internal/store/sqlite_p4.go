package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/google/uuid"
)

const nodeSelectCols = `id, name, role, protocol_version, capabilities_json, telemetry_json, authorized_policy_json,
	status, token_expires_at, revoked_at, last_heartbeat, lease_epoch,
	failure_count, last_error, drain_reason, quarantine_reason, created_at, updated_at`

const nodeAssignmentSelectCols = `id, parent_task_id, child_task_id, attempt_number, plan_task_id, node_id, workspace_id,
	plan_hash, baseline_commit, dependency_candidate_hash, lease_token, lease_expires_at, request_id,
	state, cancel_requested, source_bundle_hash, source_bundle_bytes, artifact_path, artifact_hash, artifact_bytes,
	manifest_json, execution_backend, result_json, error_message, assigned_at, renewed_at, completed_at, updated_at`

func hashEqual(rawToken, storedHash string) bool {
	if rawToken == "" || storedHash == "" {
		return false
	}
	computed := hashToken(rawToken)
	if len(computed) != len(storedHash) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(computed), []byte(storedHash)) == 1
}

func scanNodeInfo(scanner interface{ Scan(dest ...any) error }) (domain.NodeInfo, error) {
	var n domain.NodeInfo
	var capsJSON, telJSON, polJSON string
	var tokExpStr, revStr sql.NullString
	var hbStr, createdStr, updatedStr string

	if err := scanner.Scan(
		&n.ID, &n.Name, &n.Role, &n.ProtocolVersion, &capsJSON, &telJSON, &polJSON,
		&n.Status, &tokExpStr, &revStr, &hbStr, &n.LeaseEpoch,
		&n.FailureCount, &n.LastError, &n.DrainReason, &n.QuarantineReason, &createdStr, &updatedStr,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NodeInfo{}, ErrNotFound
		}
		return domain.NodeInfo{}, err
	}
	n.Capabilities = make(map[string]string)
	if strings.TrimSpace(capsJSON) != "" && capsJSON != "null" {
		_ = json.Unmarshal([]byte(capsJSON), &n.Capabilities)
	}
	if strings.TrimSpace(telJSON) != "" && telJSON != "{}" && telJSON != "null" {
		var tel domain.NodeCapabilityReport
		if err := json.Unmarshal([]byte(telJSON), &tel); err == nil {
			n.Telemetry = &tel
		}
	}
	if strings.TrimSpace(polJSON) != "" && polJSON != "{}" && polJSON != "null" {
		var pol domain.NodeOperatorPolicy
		if err := json.Unmarshal([]byte(polJSON), &pol); err == nil {
			n.AuthorizedPolicy = &pol
		}
	}
	var err error
	if n.TokenExpiresAt, err = parseNullTime(tokExpStr); err != nil {
		return domain.NodeInfo{}, err
	}
	if n.RevokedAt, err = parseNullTime(revStr); err != nil {
		return domain.NodeInfo{}, err
	}
	n.LastHeartbeat, _ = parseTime(hbStr)
	n.CreatedAt, _ = parseTime(createdStr)
	if strings.TrimSpace(updatedStr) != "" {
		n.UpdatedAt, _ = parseTime(updatedStr)
	} else {
		n.UpdatedAt = n.CreatedAt
	}
	return n, nil
}

func scanNodeAssignment(scanner interface{ Scan(dest ...any) error }) (domain.NodeAssignment, error) {
	var a domain.NodeAssignment
	var leaseExpStr, assignedStr, updatedStr string
	var renewedStr, completedStr sql.NullString
	var cancelInt int

	if err := scanner.Scan(
		&a.ID, &a.ParentTaskID, &a.ChildTaskID, &a.AttemptNumber, &a.PlanTaskID, &a.NodeID, &a.WorkspaceID,
		&a.PlanHash, &a.BaselineCommit, &a.DependencyCandidateHash, &a.LeaseToken, &leaseExpStr, &a.RequestID,
		&a.State, &cancelInt, &a.SourceBundleHash, &a.SourceBundleBytes, &a.ArtifactPath, &a.ArtifactHash, &a.ArtifactBytes,
		&a.ManifestJSON, &a.ExecutionBackend, &a.ResultJSON, &a.ErrorMessage, &assignedStr, &renewedStr, &completedStr, &updatedStr,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NodeAssignment{}, ErrNotFound
		}
		return domain.NodeAssignment{}, err
	}
	a.CancelRequested = cancelInt != 0
	var err error
	if a.LeaseExpiresAt, err = parseTime(leaseExpStr); err != nil {
		return domain.NodeAssignment{}, err
	}
	if a.AssignedAt, err = parseTime(assignedStr); err != nil {
		return domain.NodeAssignment{}, err
	}
	if a.RenewedAt, err = parseNullTime(renewedStr); err != nil {
		return domain.NodeAssignment{}, err
	}
	if a.CompletedAt, err = parseNullTime(completedStr); err != nil {
		return domain.NodeAssignment{}, err
	}
	if a.UpdatedAt, err = parseTime(updatedStr); err != nil {
		return domain.NodeAssignment{}, err
	}
	return a, nil
}

func recordP4MetricDeltaTx(ctx context.Context, tx *sql.Tx, hbReq, hbBytes, created, expired, reassigned, srcBytes, artBytes int64, now time.Time) error {
	ts := formatTime(now)
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO p4_metrics (scope_id, updated_at) VALUES ('cluster', ?)`, ts); err != nil {
		return err
	}
	_, err := tx.ExecContext(
		ctx,
		`UPDATE p4_metrics SET
			heartbeat_requests = heartbeat_requests + ?,
			heartbeat_bytes = heartbeat_bytes + ?,
			assignments_created = assignments_created + ?,
			assignments_expired = assignments_expired + ?,
			assignments_reassigned = assignments_reassigned + ?,
			source_bytes_transferred = source_bytes_transferred + ?,
			artifact_bytes_transferred = artifact_bytes_transferred + ?,
			updated_at = ?
		 WHERE scope_id = 'cluster'`,
		hbReq, hbBytes, created, expired, reassigned, srcBytes, artBytes, ts,
	)
	return err
}

// RecordP4Latencies persists latest scheduling/assignment/transfer/recovery latency observations.
func (s *SQLiteStore) RecordP4Latencies(ctx context.Context, schedMs, assignMs, artMs, recMs float64) error {
	now := s.now()
	ts := formatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO p4_metrics (scope_id, updated_at) VALUES ('cluster', ?)`, ts); err != nil {
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE p4_metrics SET
			scheduling_latency_ms_last = CASE WHEN ? > 0 THEN ? ELSE scheduling_latency_ms_last END,
			assignment_latency_ms_last = CASE WHEN ? > 0 THEN ? ELSE assignment_latency_ms_last END,
			artifact_transfer_ms_last  = CASE WHEN ? > 0 THEN ? ELSE artifact_transfer_ms_last END,
			recovery_duration_ms_last  = CASE WHEN ? > 0 THEN ? ELSE recovery_duration_ms_last END,
			updated_at = ?
		 WHERE scope_id = 'cluster'`,
		schedMs, schedMs, assignMs, assignMs, artMs, artMs, recMs, recMs, ts,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// GetP4Metrics returns persisted P4 cluster counters and latency gauges.
func (s *SQLiteStore) GetP4Metrics(ctx context.Context) (domain.P4Metrics, error) {
	var m domain.P4Metrics
	err := s.db.QueryRowContext(
		ctx,
		`SELECT heartbeat_requests, heartbeat_bytes, assignments_created, assignments_expired,
		        assignments_reassigned, source_bytes_transferred, artifact_bytes_transferred,
		        scheduling_latency_ms_last, assignment_latency_ms_last, artifact_transfer_ms_last,
		        recovery_duration_ms_last
		 FROM p4_metrics WHERE scope_id = 'cluster'`,
	).Scan(
		&m.HeartbeatRequests, &m.HeartbeatBytes, &m.AssignmentsCreated, &m.AssignmentsExpired,
		&m.AssignmentsReassigned, &m.SourceBytesTransferred, &m.ArtifactBytesTransferred,
		&m.SchedulingLatencyMsLast, &m.AssignmentLatencyMsLast, &m.ArtifactTransferMsLast,
		&m.RecoveryDurationMsLast,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.P4Metrics{}, nil
	}
	return m, err
}

func validateOperatorPolicy(p domain.NodeOperatorPolicy) error {
	if p.MaxWorkers < 0 || p.MaxWorkers > 4 {
		return fmt.Errorf("%w: max_workers %d must be within [0..4]", ErrInvalidPolicy, p.MaxWorkers)
	}
	if p.MaxMemoryMB < 0 {
		return fmt.Errorf("%w: max_memory_mb cannot be negative", ErrInvalidPolicy)
	}
	if p.ReserveControlPlaneMB < 0 {
		return fmt.Errorf("%w: reserve_control_plane_mb cannot be negative", ErrInvalidPolicy)
	}
	return nil
}

// CreateEnrollmentToken persists a hashed, single-use, expiring operator enrollment credential for one node.
func (s *SQLiteStore) CreateEnrollmentToken(ctx context.Context, nodeName string, allowedRole domain.NodeRole, rawToken string, policy *domain.NodeOperatorPolicy, createdBy string, ttl time.Duration) (domain.NodeEnrollmentToken, error) {
	nodeName = strings.TrimSpace(nodeName)
	if err := nodeproto.ValidateSafeID("node_name", nodeName); err != nil {
		return domain.NodeEnrollmentToken{}, err
	}
	if len(strings.TrimSpace(rawToken)) < 8 {
		return domain.NodeEnrollmentToken{}, fmt.Errorf("%w: enrollment token too short", ErrInvalidAuth)
	}
	if allowedRole == "" {
		allowedRole = domain.NodeRoleWorker
	}
	if allowedRole != domain.NodeRoleWorker && allowedRole != domain.NodeRoleControlPlane {
		return domain.NodeEnrollmentToken{}, fmt.Errorf("%w: invalid role %q", ErrInvalidPolicy, allowedRole)
	}
	if createdBy == "" {
		createdBy = "operator"
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}

	var pol domain.NodeOperatorPolicy
	if policy != nil {
		if err := validateOperatorPolicy(*policy); err != nil {
			return domain.NodeEnrollmentToken{}, err
		}
		pol = *policy
	} else {
		pol = domain.NodeOperatorPolicy{Enabled: true, MaxWorkers: 4}
	}
	pol.Normalize()
	now := s.now()
	pol.UpdatedBy = createdBy
	pol.UpdatedAt = now
	polJSON, _ := json.Marshal(pol)

	tok := domain.NodeEnrollmentToken{
		ID:               "enr-" + uuid.NewString()[:8],
		NodeName:         nodeName,
		AllowedRole:      allowedRole,
		TokenHash:        hashToken(rawToken),
		AuthorizedPolicy: &pol,
		CreatedBy:        createdBy,
		ExpiresAt:        now.Add(ttl),
		CreatedAt:        now,
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeEnrollmentToken{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO node_enrollment_tokens (id, node_name, allowed_role, token_hash, authorized_policy_json, created_by, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		tok.ID, tok.NodeName, string(tok.AllowedRole), tok.TokenHash, string(polJSON), tok.CreatedBy, formatTime(tok.ExpiresAt), formatTime(tok.CreatedAt),
	); err != nil {
		return domain.NodeEnrollmentToken{}, err
	}
	payload, _ := json.Marshal(map[string]any{
		"enrollment_id": tok.ID,
		"node_name":     tok.NodeName,
		"allowed_role":  tok.AllowedRole,
		"expires_at":    tok.ExpiresAt,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "p4.enrollment_token_created",
		Actor:       createdBy,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeEnrollmentToken{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.NodeEnrollmentToken{}, err
	}
	s.broadcast(ev)
	return tok, nil
}

// ConsumeEnrollmentTokenAndRegisterNode atomically consumes a single-use enrollment token, binds a hashed
// node token, persists operator policy ceilings, and sets initial node state/telemetry.
func (s *SQLiteStore) ConsumeEnrollmentTokenAndRegisterNode(
	ctx context.Context,
	rawEnrollmentToken, nodeName string,
	role domain.NodeRole,
	protocolVersion string,
	caps map[string]string,
	telemetry *domain.NodeCapabilityReport,
	rawNodeToken string,
	nodeTokenTTL time.Duration,
) (domain.NodeInfo, error) {
	if rawEnrollmentToken == "" || rawNodeToken == "" || nodeName == "" {
		return domain.NodeInfo{}, fmt.Errorf("%w: enrollment_token, node_name, and rawNodeToken required", ErrInvalidAuth)
	}
	if err := nodeproto.ValidateProtocolVersion(protocolVersion); err != nil {
		return domain.NodeInfo{}, err
	}
	if nodeTokenTTL <= 0 {
		nodeTokenTTL = 24 * time.Hour
	}

	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var tokID, tokNodeName, tokRoleStr, tokHash, polJSON, createdBy, expStr string
	var usedStr, revStr sql.NullString
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, node_name, allowed_role, token_hash, authorized_policy_json, created_by, expires_at, used_at, revoked_at
		 FROM node_enrollment_tokens WHERE token_hash = ?`,
		hashToken(rawEnrollmentToken),
	).Scan(&tokID, &tokNodeName, &tokRoleStr, &tokHash, &polJSON, &createdBy, &expStr, &usedStr, &revStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NodeInfo{}, ErrInvalidAuth
		}
		return domain.NodeInfo{}, err
	}
	if !hashEqual(rawEnrollmentToken, tokHash) {
		return domain.NodeInfo{}, ErrInvalidAuth
	}
	if revStr.Valid && revStr.String != "" {
		return domain.NodeInfo{}, fmt.Errorf("%w: enrollment token revoked", ErrNodeRevoked)
	}
	if usedStr.Valid && usedStr.String != "" {
		return domain.NodeInfo{}, fmt.Errorf("%w: enrollment token already consumed", ErrInvalidAuth)
	}
	expAt, err := parseTime(expStr)
	if err != nil || !expAt.After(now) {
		return domain.NodeInfo{}, fmt.Errorf("%w: enrollment token expired", ErrTokenExpired)
	}
	if tokNodeName != nodeName {
		return domain.NodeInfo{}, fmt.Errorf("%w: enrollment token bound to node_name %q, got %q", ErrInvalidAuth, tokNodeName, nodeName)
	}
	if role == "" {
		role = domain.NodeRole(tokRoleStr)
	}
	if string(role) != tokRoleStr {
		return domain.NodeInfo{}, fmt.Errorf("%w: role %q denied by enrollment token (%s)", ErrNodeIncompatible, role, tokRoleStr)
	}

	// Refuse enrollment if existing node with that name has been explicitly revoked.
	var existingID, existingStatus string
	var existingRev sql.NullString
	var existingEpoch int64
	nodeID := "node-" + uuid.NewString()[:8]
	var nextEpoch int64 = 1
	exErr := tx.QueryRowContext(ctx, `SELECT id, status, revoked_at, lease_epoch FROM nodes WHERE name = ?`, nodeName).Scan(&existingID, &existingStatus, &existingRev, &existingEpoch)
	if exErr == nil {
		if existingStatus == string(domain.NodeStatusRevoked) || (existingRev.Valid && existingRev.String != "") {
			return domain.NodeInfo{}, fmt.Errorf("%w: node %q is revoked", ErrNodeRevoked, nodeName)
		}
		nodeID = existingID
		nextEpoch = existingEpoch + 1
	} else if !errors.Is(exErr, sql.ErrNoRows) {
		return domain.NodeInfo{}, exErr
	}

	res, err := tx.ExecContext(
		ctx,
		`UPDATE node_enrollment_tokens SET used_at = ?, used_by_node_id = ? WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`,
		formatTime(now), nodeID, tokID,
	)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return domain.NodeInfo{}, fmt.Errorf("%w: enrollment token already consumed", ErrInvalidAuth)
	}

	if caps == nil {
		caps = map[string]string{}
	}
	capsJSON, _ := json.Marshal(caps)
	telJSON := "{}"
	if telemetry != nil {
		if telemetry.ReportedAt.IsZero() {
			telemetry.ReportedAt = now
		}
		b, _ := json.Marshal(telemetry)
		telJSON = string(b)
	}
	tokExp := now.Add(nodeTokenTTL)
	nodeHash := hashToken(rawNodeToken)
	ts := formatTime(now)

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO nodes (
			id, name, role, protocol_version, capabilities_json, telemetry_json, authorized_policy_json,
			status, token_hash, token_expires_at, revoked_at, last_heartbeat, lease_epoch,
			failure_count, last_error, drain_reason, quarantine_reason, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, 0, '', '', '', ?, ?)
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
			lease_epoch = excluded.lease_epoch,
			drain_reason = '',
			quarantine_reason = '',
			last_error = '',
			updated_at = excluded.updated_at`,
		nodeID, nodeName, string(role), protocolVersion, string(capsJSON), telJSON, polJSON,
		string(domain.NodeStatusOnline), nodeHash, formatTime(tokExp), ts, nextEpoch, ts, ts,
	)
	if err != nil {
		return domain.NodeInfo{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"node_id":     nodeID,
		"node_name":   nodeName,
		"role":        role,
		"lease_epoch": nextEpoch,
		"enrolled_by": createdBy,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "p4.node_enrolled",
		Actor:       createdBy,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.NodeInfo{}, err
	}
	s.broadcast(ev)
	return s.GetNode(ctx, nodeID)
}

// AuthenticateNode performs constant-time SHA-256 token verification and checks revocation and expiration.
func (s *SQLiteStore) AuthenticateNode(ctx context.Context, nodeID, rawToken string) (domain.NodeInfo, error) {
	if nodeID == "" || rawToken == "" {
		return domain.NodeInfo{}, ErrInvalidAuth
	}
	var tokenHash, status string
	var tokExpStr, revStr sql.NullString
	err := s.db.QueryRowContext(
		ctx,
		`SELECT token_hash, status, token_expires_at, revoked_at FROM nodes WHERE id = ?`,
		nodeID,
	).Scan(&tokenHash, &status, &tokExpStr, &revStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.NodeInfo{}, ErrInvalidAuth
		}
		return domain.NodeInfo{}, err
	}
	if !hashEqual(rawToken, tokenHash) {
		return domain.NodeInfo{}, ErrInvalidAuth
	}
	if status == string(domain.NodeStatusRevoked) || (revStr.Valid && revStr.String != "") {
		return domain.NodeInfo{}, ErrNodeRevoked
	}
	now := s.now()
	if expAt, pErr := parseNullTime(tokExpStr); pErr == nil && expAt != nil && !expAt.After(now) {
		return domain.NodeInfo{}, ErrTokenExpired
	}
	return s.GetNode(ctx, nodeID)
}

// GetNode fetches one registered node by ID without exposing credential hashes.
func (s *SQLiteStore) GetNode(ctx context.Context, nodeID string) (domain.NodeInfo, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID)
	return scanNodeInfo(row)
}

// GetNodeByName fetches one registered node by unique name.
func (s *SQLiteStore) GetNodeByName(ctx context.Context, name string) (domain.NodeInfo, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE name = ?`, name)
	return scanNodeInfo(row)
}

// UpdateNodeHeartbeat persists node liveness, capability telemetry, and heartbeat metrics without allowing
// self-reported telemetry or status to override operator drain/quarantine/revocation or policy limits.
func (s *SQLiteStore) UpdateNodeHeartbeat(
	ctx context.Context,
	nodeID, requestedStatus string,
	caps map[string]string,
	telemetry *domain.NodeCapabilityReport,
	heartbeatBytes int64,
) (domain.NodeInfo, []string, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeInfo{}, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	curr, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeInfo{}, nil, err
	}
	if curr.Status == string(domain.NodeStatusRevoked) || curr.RevokedAt != nil {
		return domain.NodeInfo{}, nil, ErrNodeRevoked
	}

	nextStatus := curr.Status
	reqLower := strings.ToLower(strings.TrimSpace(requestedStatus))
	switch curr.Status {
	case string(domain.NodeStatusQuarantined):
		nextStatus = string(domain.NodeStatusQuarantined)
	case string(domain.NodeStatusDraining):
		nextStatus = string(domain.NodeStatusDraining)
	default:
		switch reqLower {
		case "", string(domain.NodeStatusOnline):
			nextStatus = string(domain.NodeStatusOnline)
		case string(domain.NodeStatusDegraded):
			nextStatus = string(domain.NodeStatusDegraded)
		case string(domain.NodeStatusDraining):
			nextStatus = string(domain.NodeStatusDraining)
		default:
			return domain.NodeInfo{}, nil, fmt.Errorf("%w: disallowed runner status %q", ErrInvalidPolicy, requestedStatus)
		}
	}

	if caps != nil {
		curr.Capabilities = caps
	}
	capsJSON, _ := json.Marshal(curr.Capabilities)

	if telemetry != nil {
		cp := *telemetry
		if cp.ReportedAt.IsZero() {
			cp.ReportedAt = now
		}
		curr.Telemetry = &cp
	}
	telJSON := "{}"
	if curr.Telemetry != nil {
		b, _ := json.Marshal(curr.Telemetry)
		telJSON = string(b)
	}

	ts := formatTime(now)
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE nodes SET status = ?, capabilities_json = ?, telemetry_json = ?, last_heartbeat = ?, updated_at = ? WHERE id = ?`,
		nextStatus, string(capsJSON), telJSON, ts, ts, nodeID,
	); err != nil {
		return domain.NodeInfo{}, nil, err
	}
	if err := recordP4MetricDeltaTx(ctx, tx, 1, heartbeatBytes, 0, 0, 0, 0, 0, now); err != nil {
		return domain.NodeInfo{}, nil, err
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id FROM node_assignments WHERE node_id = ? AND cancel_requested = 1 AND state IN (?, ?, ?) ORDER BY assigned_at ASC`,
		nodeID, string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling),
	)
	if err != nil {
		return domain.NodeInfo{}, nil, err
	}
	var cancelIDs []string
	for rows.Next() {
		var id string
		if sErr := rows.Scan(&id); sErr != nil {
			_ = rows.Close()
			return domain.NodeInfo{}, nil, sErr
		}
		cancelIDs = append(cancelIDs, id)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return domain.NodeInfo{}, nil, err
	}

	if err := tx.Commit(); err != nil {
		return domain.NodeInfo{}, nil, err
	}
	updated, err := s.GetNode(ctx, nodeID)
	return updated, cancelIDs, err
}

// UpdateNodeOperatorPolicy persists operator-authorized scheduling ceilings for a node.
func (s *SQLiteStore) UpdateNodeOperatorPolicy(ctx context.Context, nodeID string, pol domain.NodeOperatorPolicy, actor string) (domain.NodeInfo, error) {
	if err := validateOperatorPolicy(pol); err != nil {
		return domain.NodeInfo{}, err
	}
	if actor == "" {
		actor = "operator"
	}
	now := s.now()
	pol.Normalize()
	pol.UpdatedBy = actor
	pol.UpdatedAt = now
	polJSON, _ := json.Marshal(pol)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()

	curr, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if curr.Status == string(domain.NodeStatusRevoked) || curr.RevokedAt != nil {
		return domain.NodeInfo{}, ErrNodeRevoked
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET authorized_policy_json = ?, updated_at = ? WHERE id = ?`, string(polJSON), formatTime(now), nodeID); err != nil {
		return domain.NodeInfo{}, err
	}
	payload, _ := json.Marshal(map[string]any{
		"node_id":     nodeID,
		"max_workers": pol.MaxWorkers,
		"enabled":     pol.Enabled,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "p4.node_policy_updated",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.NodeInfo{}, err
	}
	s.broadcast(ev)
	return s.GetNode(ctx, nodeID)
}

// SetNodeStatus applies operator lifecycle transitions (drain, resume, quarantine).
func (s *SQLiteStore) SetNodeStatus(ctx context.Context, nodeID string, nextStatus domain.NodeStatus, reason, actor string) (domain.NodeInfo, error) {
	if actor == "" {
		actor = "operator"
	}
	switch nextStatus {
	case domain.NodeStatusOnline, domain.NodeStatusDraining, domain.NodeStatusQuarantined, domain.NodeStatusDegraded:
	default:
		return domain.NodeInfo{}, fmt.Errorf("%w: unsupported operator target status %q (use RevokeNode for revocation)", ErrInvalidPolicy, nextStatus)
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()

	curr, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if curr.Status == string(domain.NodeStatusRevoked) || curr.RevokedAt != nil {
		return domain.NodeInfo{}, ErrNodeRevoked
	}

	drainReason := curr.DrainReason
	quarReason := curr.QuarantineReason
	switch nextStatus {
	case domain.NodeStatusDraining:
		drainReason = reason
	case domain.NodeStatusQuarantined:
		quarReason = reason
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE node_assignments SET cancel_requested = 1, state = ?, error_message = ?, updated_at = ?
			 WHERE node_id = ? AND state IN (?, ?)`,
			string(domain.AssignmentCancelling), "node quarantined: "+reason, formatTime(now),
			nodeID, string(domain.AssignmentAssigned), string(domain.AssignmentRunning),
		); err != nil {
			return domain.NodeInfo{}, err
		}
	case domain.NodeStatusOnline:
		drainReason = ""
		quarReason = ""
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE nodes SET status = ?, drain_reason = ?, quarantine_reason = ?, updated_at = ? WHERE id = ?`,
		string(nextStatus), drainReason, quarReason, formatTime(now), nodeID,
	); err != nil {
		return domain.NodeInfo{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"node_id":     nodeID,
		"prev_status": curr.Status,
		"next_status": nextStatus,
		"reason":      reason,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "p4.node_status_changed",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.NodeInfo{}, err
	}
	s.broadcast(ev)
	return s.GetNode(ctx, nodeID)
}

// RevokeNode permanently revokes node credentials, bumps epoch, and recovers/requeues any active assignments immediately.
func (s *SQLiteStore) RevokeNode(ctx context.Context, nodeID, reason, actor string) (domain.NodeInfo, error) {
	if actor == "" {
		actor = "operator"
	}
	if reason == "" {
		reason = "revoked by operator"
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()

	curr, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeInfo{}, err
	}

	ts := formatTime(now)
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE nodes SET status = ?, revoked_at = COALESCE(revoked_at, ?), last_error = ?, lease_epoch = lease_epoch + 1, updated_at = ? WHERE id = ?`,
		string(domain.NodeStatusRevoked), ts, reason, ts, nodeID,
	); err != nil {
		return domain.NodeInfo{}, err
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE node_id = ? AND state IN (?, ?, ?, ?)`,
		nodeID, string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling), string(domain.AssignmentArtifactReceived),
	)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	var active []domain.NodeAssignment
	for rows.Next() {
		a, sErr := scanNodeAssignment(rows)
		if sErr != nil {
			_ = rows.Close()
			return domain.NodeInfo{}, sErr
		}
		active = append(active, a)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return domain.NodeInfo{}, err
	}

	var events []domain.Event
	reassignedCount := int64(0)
	for _, a := range active {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE node_assignments SET state = ?, cancel_requested = 1, error_message = ?, completed_at = ?, updated_at = ? WHERE id = ?`,
			string(domain.AssignmentCancelled), "node revoked: "+reason, ts, ts, a.ID,
		); err != nil {
			return domain.NodeInfo{}, err
		}
		c, cErr := getChildTaskTx(ctx, tx, a.ChildTaskID)
		if cErr == nil && c.LeaseToken == a.LeaseToken && !domain.IsChildTerminal(c.State) {
			nextTok, tErr := nextLeaseTokenTx(ctx, tx)
			if tErr != nil {
				return domain.NodeInfo{}, tErr
			}
			c.State = domain.ChildQueued
			c.LeaseToken = nextTok
			c.LeaseOwner = ""
			c.LeaseExpiresAt = nil
			c.ErrorMessage = "requeued after node revocation: " + reason
			c.UpdatedAt = now
			if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
				return domain.NodeInfo{}, err
			}
			_, _ = tx.ExecContext(
				ctx,
				`UPDATE child_attempts SET status = 'CANCELLED', error_message = ?, completed_at = ? WHERE child_task_id = ? AND attempt_number = ? AND status = 'RUNNING'`,
				"node revoked: "+reason, ts, a.ChildTaskID, a.AttemptNumber,
			)
			reassignedCount++
		}
	}
	if reassignedCount > 0 {
		if err := recordP4MetricDeltaTx(ctx, tx, 0, 0, 0, 0, reassignedCount, 0, 0, now); err != nil {
			return domain.NodeInfo{}, err
		}
	}

	payload, _ := json.Marshal(map[string]any{
		"node_id":     nodeID,
		"node_name":   curr.Name,
		"reason":      reason,
		"reassigned":  reassignedCount,
		"lease_epoch": curr.LeaseEpoch + 1,
	})
	revEv, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "p4.node_revoked",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	events = append(events, revEv)

	if err := tx.Commit(); err != nil {
		return domain.NodeInfo{}, err
	}
	for _, ev := range events {
		s.broadcast(ev)
	}
	return s.GetNode(ctx, nodeID)
}

// RotateNodeToken rotates the node's authentication secret and invalidates prior tokens.
func (s *SQLiteStore) RotateNodeToken(ctx context.Context, nodeID, newRawToken string, ttl time.Duration, actor string) (domain.NodeInfo, error) {
	if len(strings.TrimSpace(newRawToken)) < 8 {
		return domain.NodeInfo{}, fmt.Errorf("%w: rotated node token too short", ErrInvalidAuth)
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if actor == "" {
		actor = "operator"
	}
	now := s.now()
	tokExp := now.Add(ttl)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	defer func() { _ = tx.Rollback() }()

	curr, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if curr.Status == string(domain.NodeStatusRevoked) || curr.RevokedAt != nil {
		return domain.NodeInfo{}, ErrNodeRevoked
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE nodes SET token_hash = ?, token_expires_at = ?, lease_epoch = lease_epoch + 1, updated_at = ? WHERE id = ?`,
		hashToken(newRawToken), formatTime(tokExp), formatTime(now), nodeID,
	); err != nil {
		return domain.NodeInfo{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"node_id":     nodeID,
		"lease_epoch": curr.LeaseEpoch + 1,
		"expires_at":  tokExp,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "p4.node_token_rotated",
		Actor:       actor,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeInfo{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.NodeInfo{}, err
	}
	s.broadcast(ev)
	return s.GetNode(ctx, nodeID)
}

// GetNodeAssignment fetches a distributed assignment record by ID.
func (s *SQLiteStore) GetNodeAssignment(ctx context.Context, assignmentID string) (domain.NodeAssignment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE id = ?`, assignmentID)
	return scanNodeAssignment(row)
}

// GetNodeAssignmentByRequestID fetches a distributed assignment for idempotent poll handling.
func (s *SQLiteStore) GetNodeAssignmentByRequestID(ctx context.Context, nodeID, requestID string) (domain.NodeAssignment, error) {
	if nodeID == "" || requestID == "" {
		return domain.NodeAssignment{}, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE node_id = ? AND request_id = ?`, nodeID, requestID)
	return scanNodeAssignment(row)
}

// ListNodeAssignments returns recent or active distributed assignments filtered optionally by nodeID.
func (s *SQLiteStore) ListNodeAssignments(ctx context.Context, nodeID string, activeOnly bool, limit int) ([]domain.NodeAssignment, error) {
	if limit <= 0 {
		limit = 100
	}
	query := `SELECT ` + nodeAssignmentSelectCols + ` FROM node_assignments`
	var conds []string
	var args []any
	if nodeID != "" {
		conds = append(conds, `node_id = ?`)
		args = append(args, nodeID)
	}
	if activeOnly {
		conds = append(conds, `state IN (?, ?, ?, ?)`)
		args = append(args, string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling), string(domain.AssignmentArtifactReceived))
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY assigned_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.NodeAssignment
	for rows.Next() {
		a, err := scanNodeAssignment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountActiveNodeAssignments counts active distributed assignments globally or for one node.
func (s *SQLiteStore) CountActiveNodeAssignments(ctx context.Context, nodeID string) (int, error) {
	query := `SELECT COUNT(*) FROM node_assignments WHERE state IN (?, ?, ?, ?)`
	args := []any{string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling), string(domain.AssignmentArtifactReceived)}
	if nodeID != "" {
		query += ` AND node_id = ?`
		args = append(args, nodeID)
	}
	var count int
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&count)
	return count, err
}

// CountGlobalActiveWorkers returns active local child workers (not leased by remote nodes) and active remote assignments.
func (s *SQLiteStore) CountGlobalActiveWorkers(ctx context.Context) (localActive int, remoteActive int, err error) {
	err = s.db.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM child_tasks WHERE state IN (?, ?) AND lease_owner NOT LIKE 'remote:%'`,
		string(domain.ChildRunning), string(domain.ChildVerifying),
	).Scan(&localActive)
	if err != nil {
		return 0, 0, err
	}
	remoteActive, err = s.CountActiveNodeAssignments(ctx, "")
	return localActive, remoteActive, err
}

// CreateNodeAssignmentFenced atomically assigns a QUEUED ready child task to an online node with a monotonic fence token.
func (s *SQLiteStore) CreateNodeAssignmentFenced(
	ctx context.Context,
	childID, nodeID, requestID string,
	ttl time.Duration,
	candidateBase, workspaceID, bundleHash string,
	bundleBytes int64,
) (domain.NodeAssignment, domain.ChildTask, error) {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if requestID != "" {
		existing, rErr := scanNodeAssignment(tx.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE node_id = ? AND request_id = ?`, nodeID, requestID))
		if rErr == nil {
			c, _ := getChildTaskTx(ctx, tx, existing.ChildTaskID)
			return existing, c, nil
		} else if !errors.Is(rErr, ErrNotFound) {
			return domain.NodeAssignment{}, domain.ChildTask{}, rErr
		}
	}

	node, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	if node.Status == string(domain.NodeStatusRevoked) || node.RevokedAt != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, ErrNodeRevoked
	}
	if !domain.IsNodeSchedulable(node.Status) {
		return domain.NodeAssignment{}, domain.ChildTask{}, fmt.Errorf("%w: node %s is %s", ErrNodeIncompatible, nodeID, node.Status)
	}
	if node.TokenExpiresAt != nil && !node.TokenExpiresAt.After(now) {
		return domain.NodeAssignment{}, domain.ChildTask{}, ErrTokenExpired
	}

	c, err := getChildTaskTx(ctx, tx, childID)
	if err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	if c.State != domain.ChildQueued {
		return domain.NodeAssignment{}, domain.ChildTask{}, fmt.Errorf("%w: child %s is %s", ErrStaleLease, c.ID, c.State)
	}
	if c.TargetNodeID != "" && c.TargetNodeID != nodeID {
		return domain.NodeAssignment{}, domain.ChildTask{}, fmt.Errorf("%w: child pinned to node %s", ErrNodeIncompatible, c.TargetNodeID)
	}

	var uncompDeps int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM child_task_dependencies d JOIN child_tasks dep ON dep.id = d.depends_on_child_id WHERE d.child_task_id = ? AND dep.state != ?`,
		c.ID, string(domain.ChildCompleted),
	).Scan(&uncompDeps); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	if uncompDeps > 0 {
		return domain.NodeAssignment{}, domain.ChildTask{}, fmt.Errorf("%w: child %s has %d incomplete dependencies", ErrMissingDependency, c.ID, uncompDeps)
	}

	var activeAssignCount int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM node_assignments WHERE child_task_id = ? AND state IN (?, ?, ?, ?)`,
		c.ID, string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling), string(domain.AssignmentArtifactReceived),
	).Scan(&activeAssignCount); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	if activeAssignCount > 0 {
		return domain.NodeAssignment{}, domain.ChildTask{}, ErrLeaseHeld
	}

	newTok, err := nextLeaseTokenTx(ctx, tx)
	if err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	asgID := "asg-" + uuid.NewString()[:8]
	exp := now.Add(ttl)
	if candidateBase == "" {
		if c.DependencyCandidateBase != "" {
			candidateBase = c.DependencyCandidateBase
		} else {
			candidateBase = c.BaselineCommit
		}
	}
	if workspaceID == "" {
		workspaceID = "rws-" + c.ID + "-a" + fmt.Sprintf("%d", c.CurrentAttempt+1)
	}

	c.State = domain.ChildRunning
	c.CurrentAttempt++
	c.LeaseOwner = fmt.Sprintf("remote:%s:%s", nodeID, asgID)
	c.LeaseToken = newTok
	c.LeaseExpiresAt = &exp
	c.DependencyCandidateBase = candidateBase
	c.WorkspaceID = workspaceID
	c.AssignedWorkerID = domain.AgentRole("remote-" + nodeID)
	if c.AssignedWorkerRole == "" {
		c.AssignedWorkerRole = domain.WorkerRoleImplementation
	}
	if c.StartedAt == nil {
		st := now
		c.StartedAt = &st
	}
	c.UpdatedAt = now

	if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}

	changedJSON := "[]"
	attID := "att-" + asgID
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO child_attempts (
			id, child_task_id, parent_task_id, attempt_number, worker_id, worker_role, provider_id, account_id, node_id,
			lease_token, workspace_id, workspace_path, base_commit, candidate_base_commit, status, exit_code,
			diff_hash, artifact_path, artifact_hash, changed_files_json, result_json, error_message,
			observed_mem_bytes, queue_wait_ms, duration_ms, started_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, 'RUNNING', 0, '', '', '', ?, '', '', 0, 0, 0, ?)`,
		attID, c.ID, c.ParentTaskID, c.CurrentAttempt, string(c.AssignedWorkerID), string(c.AssignedWorkerRole),
		c.ProviderID, c.AccountID, nodeID, newTok, workspaceID, c.BaselineCommit, candidateBase, changedJSON, formatTime(now),
	); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}

	asg := domain.NodeAssignment{
		ID:                      asgID,
		ParentTaskID:            c.ParentTaskID,
		ChildTaskID:             c.ID,
		AttemptNumber:           c.CurrentAttempt,
		PlanTaskID:              c.PlanTaskID,
		NodeID:                  nodeID,
		WorkspaceID:             workspaceID,
		PlanHash:                c.ApprovedPlanHash,
		BaselineCommit:          c.BaselineCommit,
		DependencyCandidateHash: candidateBase,
		LeaseToken:              newTok,
		LeaseExpiresAt:          exp,
		RequestID:               requestID,
		State:                   domain.AssignmentAssigned,
		SourceBundleHash:        bundleHash,
		SourceBundleBytes:       bundleBytes,
		AssignedAt:              now,
		UpdatedAt:               now,
	}

	ts := formatTime(now)
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO node_assignments (
			id, parent_task_id, child_task_id, attempt_number, plan_task_id, node_id, workspace_id,
			plan_hash, baseline_commit, dependency_candidate_hash, lease_token, lease_expires_at, request_id,
			state, cancel_requested, source_bundle_hash, source_bundle_bytes, artifact_path, artifact_hash, artifact_bytes,
			manifest_json, execution_backend, result_json, error_message, assigned_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, '', '', 0, '', '', '', '', ?, ?)`,
		asg.ID, asg.ParentTaskID, asg.ChildTaskID, asg.AttemptNumber, asg.PlanTaskID, asg.NodeID, asg.WorkspaceID,
		asg.PlanHash, asg.BaselineCommit, asg.DependencyCandidateHash, asg.LeaseToken, formatTime(asg.LeaseExpiresAt), asg.RequestID,
		string(asg.State), asg.SourceBundleHash, asg.SourceBundleBytes, ts, ts,
	); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}

	if err := recordP4MetricDeltaTx(ctx, tx, 0, 0, 1, 0, 0, bundleBytes, 0, now); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}

	payload, _ := json.Marshal(map[string]any{
		"assignment_id": asg.ID,
		"child_id":      asg.ChildTaskID,
		"plan_task_id":  asg.PlanTaskID,
		"attempt":       asg.AttemptNumber,
		"node_id":       asg.NodeID,
		"lease_token":   asg.LeaseToken,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      asg.ParentTaskID,
		Type:        "p4.assignment_created",
		Actor:       "cluster_scheduler",
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.NodeAssignment{}, domain.ChildTask{}, err
	}
	s.broadcast(ev)
	return asg, c, nil
}

// RenewNodeAssignmentLeaseFenced extends an active remote assignment lease when nodeID, leaseToken, and expiry hold.
func (s *SQLiteStore) RenewNodeAssignmentLeaseFenced(ctx context.Context, assignmentID, nodeID string, leaseToken int64, ttl time.Duration) (domain.NodeAssignment, error) {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	defer func() { _ = tx.Rollback() }()

	node, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if node.Status == string(domain.NodeStatusRevoked) || node.RevokedAt != nil {
		return domain.NodeAssignment{}, ErrNodeRevoked
	}
	if node.TokenExpiresAt != nil && !node.TokenExpiresAt.After(now) {
		return domain.NodeAssignment{}, ErrTokenExpired
	}

	asg, err := scanNodeAssignment(tx.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE id = ?`, assignmentID))
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if asg.NodeID != nodeID {
		return domain.NodeAssignment{}, ErrInvalidAuth
	}
	if asg.LeaseToken != leaseToken || !domain.IsAssignmentActive(asg.State) {
		return domain.NodeAssignment{}, ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(now) {
		return domain.NodeAssignment{}, ErrLeaseExpired
	}

	c, err := getChildTaskTx(ctx, tx, asg.ChildTaskID)
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if c.LeaseToken != leaseToken || domain.IsChildTerminal(c.State) {
		return domain.NodeAssignment{}, ErrStaleLease
	}

	newExp := now.Add(ttl)
	nextState := asg.State
	if nextState == domain.AssignmentAssigned {
		nextState = domain.AssignmentRunning
	}
	ts := formatTime(now)
	expStr := formatTime(newExp)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE node_assignments SET state = ?, lease_expires_at = ?, renewed_at = ?, updated_at = ?
		 WHERE id = ? AND node_id = ? AND lease_token = ?`,
		string(nextState), expStr, ts, ts, assignmentID, nodeID, leaseToken,
	)
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.NodeAssignment{}, ErrStaleLease
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE child_tasks SET lease_expires_at = ?, updated_at = ? WHERE id = ? AND lease_token = ?`,
		expStr, ts, asg.ChildTaskID, leaseToken,
	); err != nil {
		return domain.NodeAssignment{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.NodeAssignment{}, err
	}
	return s.GetNodeAssignment(ctx, assignmentID)
}

// RecordAssignmentProgressFenced emits durable SSE progress while validating the active fenced lease.
func (s *SQLiteStore) RecordAssignmentProgressFenced(ctx context.Context, assignmentID, nodeID string, leaseToken int64, step, message string, obsMem uint64) error {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	asg, err := scanNodeAssignment(tx.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE id = ?`, assignmentID))
	if err != nil {
		return err
	}
	if asg.NodeID != nodeID {
		return ErrInvalidAuth
	}
	if asg.LeaseToken != leaseToken || !domain.IsAssignmentActive(asg.State) {
		return ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(now) {
		return ErrLeaseExpired
	}

	nextState := asg.State
	if nextState == domain.AssignmentAssigned {
		nextState = domain.AssignmentRunning
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE node_assignments SET state = ?, updated_at = ? WHERE id = ? AND lease_token = ?`,
		string(nextState), formatTime(now), assignmentID, leaseToken,
	); err != nil {
		return err
	}

	payload, _ := json.Marshal(map[string]any{
		"assignment_id":      assignmentID,
		"child_id":           asg.ChildTaskID,
		"node_id":            nodeID,
		"step":               step,
		"message":            message,
		"observed_mem_bytes": obsMem,
	})
	ev, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      asg.ParentTaskID,
		Type:        "p4.assignment_progress",
		Actor:       "node:" + nodeID,
		PayloadJSON: string(payload),
	}, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.broadcast(ev)
	return nil
}

// UpdateNodeAssignmentTransferFenced records uploaded artifact location/hash/size under the active fenced lease.
func (s *SQLiteStore) UpdateNodeAssignmentTransferFenced(
	ctx context.Context,
	assignmentID, nodeID string,
	leaseToken int64,
	artifactPath, artifactHash string,
	artifactBytes int64,
	finalized bool,
) (domain.NodeAssignment, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	defer func() { _ = tx.Rollback() }()

	node, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, nodeID))
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if node.Status == string(domain.NodeStatusRevoked) || node.RevokedAt != nil {
		return domain.NodeAssignment{}, ErrNodeRevoked
	}

	asg, err := scanNodeAssignment(tx.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE id = ?`, assignmentID))
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if asg.NodeID != nodeID {
		return domain.NodeAssignment{}, ErrInvalidAuth
	}
	if asg.LeaseToken != leaseToken || !domain.IsAssignmentActive(asg.State) {
		return domain.NodeAssignment{}, ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(now) {
		return domain.NodeAssignment{}, ErrLeaseExpired
	}

	nextState := asg.State
	if finalized {
		nextState = domain.AssignmentArtifactReceived
	} else if nextState == domain.AssignmentAssigned {
		nextState = domain.AssignmentRunning
	}

	ts := formatTime(now)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE node_assignments SET state = ?, artifact_path = ?, artifact_hash = ?, artifact_bytes = ?, updated_at = ?
		 WHERE id = ? AND lease_token = ?`,
		string(nextState), artifactPath, artifactHash, artifactBytes, ts, assignmentID, leaseToken,
	)
	if err != nil {
		return domain.NodeAssignment{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.NodeAssignment{}, ErrStaleLease
	}

	var ev domain.Event
	var hasEv bool
	if finalized {
		if err := recordP4MetricDeltaTx(ctx, tx, 0, 0, 0, 0, 0, 0, artifactBytes, now); err != nil {
			return domain.NodeAssignment{}, err
		}
		payload, _ := json.Marshal(map[string]any{
			"assignment_id":  assignmentID,
			"child_id":       asg.ChildTaskID,
			"node_id":        nodeID,
			"artifact_hash":  artifactHash,
			"artifact_bytes": artifactBytes,
		})
		ev, err = appendEventTx(ctx, tx, domain.Event{
			TaskID:      asg.ParentTaskID,
			Type:        "p4.artifact_received",
			Actor:       "node:" + nodeID,
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return domain.NodeAssignment{}, err
		}
		hasEv = true
	}

	if err := tx.Commit(); err != nil {
		return domain.NodeAssignment{}, err
	}
	if hasEv {
		s.broadcast(ev)
	}
	return s.GetNodeAssignment(ctx, assignmentID)
}

// MarkAssignmentCancelRequested requests cooperative cancellation for one remote assignment.
func (s *SQLiteStore) MarkAssignmentCancelRequested(ctx context.Context, assignmentID, reason string) error {
	now := s.now()
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE node_assignments SET cancel_requested = 1,
			state = CASE WHEN state IN (?, ?) THEN ? ELSE state END,
			error_message = CASE WHEN ? != '' THEN ? ELSE error_message END,
			updated_at = ?
		 WHERE id = ? AND state IN (?, ?, ?)`,
		string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling),
		reason, reason, formatTime(now), assignmentID,
		string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling),
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// CancelAssignmentsForParent requests cancellation on all active remote assignments under parentTaskID.
func (s *SQLiteStore) CancelAssignmentsForParent(ctx context.Context, parentTaskID, reason string) error {
	now := s.now()
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE node_assignments SET cancel_requested = 1,
			state = CASE WHEN state IN (?, ?) THEN ? ELSE state END,
			error_message = CASE WHEN ? != '' THEN ? ELSE error_message END,
			updated_at = ?
		 WHERE parent_task_id = ? AND state IN (?, ?, ?)`,
		string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling),
		reason, reason, formatTime(now), parentTaskID,
		string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling),
	)
	return err
}

// AcceptRemoteAssignmentResultFenced atomically validates lease fencing, plan/baseline/dependency binding,
// updates child_tasks + child_attempts + node_assignments, and enqueues successful results for serialized integration.
func (s *SQLiteStore) AcceptRemoteAssignmentResultFenced(
	ctx context.Context,
	req nodeproto.AssignmentResultRequest,
	assignmentID, artifactPath, diffHash string,
	changedFiles []string,
) (domain.NodeAssignment, *domain.IntegrationItem, error) {
	now := s.now()
	ts := formatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	node, err := scanNodeInfo(tx.QueryRowContext(ctx, `SELECT `+nodeSelectCols+` FROM nodes WHERE id = ?`, req.NodeID))
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	if node.Status == string(domain.NodeStatusRevoked) || node.RevokedAt != nil {
		return domain.NodeAssignment{}, nil, ErrNodeRevoked
	}

	asg, err := scanNodeAssignment(tx.QueryRowContext(ctx, `SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE id = ?`, assignmentID))
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	if asg.NodeID != req.NodeID {
		return domain.NodeAssignment{}, nil, ErrInvalidAuth
	}
	if asg.LeaseToken != req.LeaseToken || asg.AttemptNumber != req.AttemptNumber || !domain.IsAssignmentActive(asg.State) {
		return domain.NodeAssignment{}, nil, ErrStaleLease
	}
	if !asg.LeaseExpiresAt.After(now) {
		return domain.NodeAssignment{}, nil, ErrLeaseExpired
	}
	if asg.PlanHash != req.PlanHash || asg.BaselineCommit != req.BaselineCommit || asg.DependencyCandidateHash != req.DependencyCandidateHash {
		return domain.NodeAssignment{}, nil, fmt.Errorf("%w: assignment binding mismatch (plan/baseline/dep candidate)", ErrApprovalMismatch)
	}

	c, err := getChildTaskTx(ctx, tx, asg.ChildTaskID)
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	if c.LeaseToken != req.LeaseToken || domain.IsChildTerminal(c.State) {
		return domain.NodeAssignment{}, nil, ErrStaleLease
	}

	statusUpper := strings.ToUpper(strings.TrimSpace(req.Status))
	changedJSON, _ := json.Marshal(changedFiles)
	attID := "att-" + asg.ID

	if statusUpper == "FAILED" {
		errMsg := req.ErrorMessage
		if errMsg == "" {
			errMsg = "remote worker execution failed"
		}
		res, err := tx.ExecContext(
			ctx,
			`UPDATE node_assignments SET state = ?, execution_backend = ?, result_json = ?, error_message = ?, completed_at = ?, updated_at = ?
			 WHERE id = ? AND lease_token = ?`,
			string(domain.AssignmentFailed), req.ExecutionBackend, req.ResultJSON, errMsg, ts, ts, assignmentID, req.LeaseToken,
		)
		if err != nil {
			return domain.NodeAssignment{}, nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return domain.NodeAssignment{}, nil, ErrStaleLease
		}
		_, _ = tx.ExecContext(
			ctx,
			`UPDATE child_attempts SET status = 'FAILED', exit_code = 1, changed_files_json = ?, result_json = ?, error_message = ?,
			        observed_mem_bytes = ?, duration_ms = ?, completed_at = ?
			 WHERE id = ? AND child_task_id = ? AND lease_token = ?`,
			string(changedJSON), req.ResultJSON, errMsg, req.ObservedMemBytes, req.DurationMs, ts, attID, c.ID, req.LeaseToken,
		)

		nextTok, err := nextLeaseTokenTx(ctx, tx)
		if err != nil {
			return domain.NodeAssignment{}, nil, err
		}
		c.RetryCount++
		c.LeaseToken = nextTok
		c.LeaseOwner = ""
		c.LeaseExpiresAt = nil
		c.ResultJSON = req.ResultJSON
		c.ErrorMessage = errMsg
		c.UpdatedAt = now
		var reassignedDelta int64
		if asg.CancelRequested || asg.State == domain.AssignmentCancelling {
			c.State = domain.ChildCancelled
			c.CompletedAt = &now
		} else if c.RetryCount <= c.MaxRetries {
			c.State = domain.ChildQueued
			reassignedDelta = 1
		} else {
			c.State = domain.ChildFailed
			c.MASTFailureCode = "REMOTE_EXECUTION_FAILED"
			c.CompletedAt = &now
		}
		if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
			return domain.NodeAssignment{}, nil, err
		}
		if reassignedDelta > 0 {
			if err := recordP4MetricDeltaTx(ctx, tx, 0, 0, 0, 0, reassignedDelta, 0, 0, now); err != nil {
				return domain.NodeAssignment{}, nil, err
			}
		}

		payload, _ := json.Marshal(map[string]any{
			"assignment_id": assignmentID,
			"child_id":      c.ID,
			"node_id":       req.NodeID,
			"next_state":    c.State,
			"error":         errMsg,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      c.ParentTaskID,
			Type:        "p4.assignment_failed",
			Actor:       "node:" + req.NodeID,
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return domain.NodeAssignment{}, nil, err
		}
		if err := tx.Commit(); err != nil {
			return domain.NodeAssignment{}, nil, err
		}
		s.broadcast(ev)
		updated, err := s.GetNodeAssignment(ctx, assignmentID)
		return updated, nil, err
	}

	// SUCCEEDED path: enforce verified uploaded artifact, single acceptance, child -> AWAITING_INTEGRATION, enqueue IntegrationItem.
	if artifactPath == "" || asg.ArtifactPath != artifactPath || asg.ArtifactHash == "" || asg.ArtifactHash != req.ArtifactHash {
		return domain.NodeAssignment{}, nil, fmt.Errorf("%w: uploaded artifact mismatch on assignment %s", ErrInvalidArtifact, assignmentID)
	}

	var acceptedCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_queue WHERE child_task_id = ? AND state = ?`, c.ID, string(domain.IntegrationAccepted)).Scan(&acceptedCount); err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	if acceptedCount > 0 {
		return domain.NodeAssignment{}, nil, fmt.Errorf("%w: child task %s already accepted", ErrDuplicateResult, c.ID)
	}
	var pendingCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM integration_queue WHERE child_task_id = ? AND attempt_number = ? AND state IN (?, ?, ?)`,
		c.ID, c.CurrentAttempt, string(domain.IntegrationQueued), string(domain.IntegrationIntegrating), string(domain.IntegrationVerifying)).Scan(&pendingCount); err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	if pendingCount > 0 {
		return domain.NodeAssignment{}, nil, fmt.Errorf("%w: attempt %d already queued", ErrDuplicateResult, c.CurrentAttempt)
	}

	manifestBytes, _ := json.Marshal(req.Manifest)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE node_assignments SET state = ?, manifest_json = ?, execution_backend = ?, result_json = ?, completed_at = ?, updated_at = ?
		 WHERE id = ? AND lease_token = ?`,
		string(domain.AssignmentCompleted), string(manifestBytes), req.ExecutionBackend, req.ResultJSON, ts, ts, assignmentID, req.LeaseToken,
	)
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.NodeAssignment{}, nil, ErrStaleLease
	}

	_, _ = tx.ExecContext(
		ctx,
		`UPDATE child_attempts SET status = 'SUCCEEDED', exit_code = 0, diff_hash = ?, artifact_path = ?, artifact_hash = ?,
		        changed_files_json = ?, result_json = ?, observed_mem_bytes = ?, duration_ms = ?, completed_at = ?
		 WHERE id = ? AND child_task_id = ? AND lease_token = ?`,
		diffHash, artifactPath, req.ArtifactHash, string(changedJSON), req.ResultJSON, req.ObservedMemBytes, req.DurationMs, ts, attID, c.ID, req.LeaseToken,
	)

	c.State = domain.ChildAwaitingIntegration
	c.ArtifactID = assignmentID
	c.ArtifactHash = req.ArtifactHash
	c.DiffHash = diffHash
	c.ResultJSON = req.ResultJSON
	c.UpdatedAt = now
	if _, err := updateChildTaskTx(ctx, tx, c, &req.LeaseToken); err != nil {
		return domain.NodeAssignment{}, nil, err
	}

	intItem := domain.IntegrationItem{
		ID:                  "int-" + uuid.NewString()[:8],
		ParentTaskID:        c.ParentTaskID,
		ChildTaskID:         c.ID,
		AttemptID:           attID,
		AttemptNumber:       c.CurrentAttempt,
		LeaseToken:          req.LeaseToken,
		ApprovedPlanHash:    c.ApprovedPlanHash,
		CandidateBaseCommit: asg.DependencyCandidateHash,
		ArtifactPath:        artifactPath,
		ArtifactHash:        req.ArtifactHash,
		DiffHash:            diffHash,
		State:               domain.IntegrationQueued,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO integration_queue (
			id, parent_task_id, child_task_id, attempt_id, attempt_number, lease_token, approved_plan_hash,
			candidate_base_commit, integrated_commit, artifact_path, artifact_hash, diff_hash, state,
			conflict_report_json, verification_ev_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, '', '', ?, ?)`,
		intItem.ID, intItem.ParentTaskID, intItem.ChildTaskID, intItem.AttemptID, intItem.AttemptNumber, intItem.LeaseToken,
		intItem.ApprovedPlanHash, intItem.CandidateBaseCommit, intItem.ArtifactPath, intItem.ArtifactHash, intItem.DiffHash,
		string(intItem.State), ts, ts,
	); err != nil {
		return domain.NodeAssignment{}, nil, err
	}

	p1, _ := json.Marshal(map[string]any{
		"assignment_id": assignmentID,
		"child_id":      c.ID,
		"node_id":       req.NodeID,
		"artifact_hash": req.ArtifactHash,
		"diff_hash":     diffHash,
	})
	ev1, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      c.ParentTaskID,
		Type:        "p4.assignment_completed",
		Actor:       "node:" + req.NodeID,
		PayloadJSON: string(p1),
	}, now)
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	p2, _ := json.Marshal(map[string]any{
		"integration_id": intItem.ID,
		"child_id":       c.ID,
		"attempt":        c.CurrentAttempt,
		"artifact_hash":  intItem.ArtifactHash,
	})
	ev2, err := appendEventTx(ctx, tx, domain.Event{
		TaskID:      c.ParentTaskID,
		Type:        "p3.integration_queued",
		Actor:       "cluster_scheduler",
		PayloadJSON: string(p2),
	}, now)
	if err != nil {
		return domain.NodeAssignment{}, nil, err
	}

	if err := tx.Commit(); err != nil {
		return domain.NodeAssignment{}, nil, err
	}
	s.broadcast(ev1)
	s.broadcast(ev2)
	updated, err := s.GetNodeAssignment(ctx, assignmentID)
	return updated, &intItem, err
}

// ExpireStaleNodeAssignments marks timed-out worker nodes offline and expires stale or revoked assignments,
// bumping child lease tokens and requeuing eligible work safely without allowing split-brain dispatch while unexpired.
func (s *SQLiteStore) ExpireStaleNodeAssignments(ctx context.Context, heartbeatTimeout time.Duration) ([]domain.NodeAssignment, []domain.NodeInfo, error) {
	if heartbeatTimeout <= 0 {
		heartbeatTimeout = 20 * time.Second
	}
	start := time.Now()
	now := s.now()
	cutoff := now.Add(-heartbeatTimeout)
	ts := formatTime(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Mark stale non-control-plane nodes offline.
	nodeRows, err := tx.QueryContext(
		ctx,
		`SELECT `+nodeSelectCols+` FROM nodes WHERE role != ? AND status IN (?, ?) AND last_heartbeat <= ?`,
		string(domain.NodeRoleControlPlane), string(domain.NodeStatusOnline), string(domain.NodeStatusDegraded), formatTime(cutoff),
	)
	if err != nil {
		return nil, nil, err
	}
	var staleNodes []domain.NodeInfo
	for nodeRows.Next() {
		n, sErr := scanNodeInfo(nodeRows)
		if sErr != nil {
			_ = nodeRows.Close()
			return nil, nil, sErr
		}
		staleNodes = append(staleNodes, n)
	}
	_ = nodeRows.Close()
	if err := nodeRows.Err(); err != nil {
		return nil, nil, err
	}

	var events []domain.Event
	var markedOffline []domain.NodeInfo
	for _, n := range staleNodes {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE nodes SET status = ?, failure_count = failure_count + 1, last_error = ?, updated_at = ? WHERE id = ?`,
			string(domain.NodeStatusOffline), "heartbeat timeout exceeded", ts, n.ID,
		); err != nil {
			return nil, nil, err
		}
		n.Status = string(domain.NodeStatusOffline)
		markedOffline = append(markedOffline, n)
		payload, _ := json.Marshal(map[string]any{
			"node_id":   n.ID,
			"node_name": n.Name,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			Type:        "p4.node_offline",
			Actor:       "cluster_scheduler",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return nil, nil, err
		}
		events = append(events, ev)
	}

	// 2. Expire active assignments whose lease expired or whose node was revoked.
	asgRows, err := tx.QueryContext(
		ctx,
		`SELECT `+nodeAssignmentSelectCols+` FROM node_assignments
		 WHERE state IN (?, ?, ?, ?) AND (lease_expires_at <= ? OR node_id IN (SELECT id FROM nodes WHERE status = ?))`,
		string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling), string(domain.AssignmentArtifactReceived),
		ts, string(domain.NodeStatusRevoked),
	)
	if err != nil {
		return nil, nil, err
	}
	var staleAsgs []domain.NodeAssignment
	for asgRows.Next() {
		a, sErr := scanNodeAssignment(asgRows)
		if sErr != nil {
			_ = asgRows.Close()
			return nil, nil, sErr
		}
		staleAsgs = append(staleAsgs, a)
	}
	_ = asgRows.Close()
	if err := asgRows.Err(); err != nil {
		return nil, nil, err
	}

	var expiredAsgs []domain.NodeAssignment
	var expCount, reassCount int64
	for _, a := range staleAsgs {
		nextAsgState := domain.AssignmentExpired
		if a.CancelRequested || a.State == domain.AssignmentCancelling {
			nextAsgState = domain.AssignmentCancelled
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE node_assignments SET state = ?, error_message = CASE WHEN error_message = '' THEN 'lease expired before result acceptance' ELSE error_message END,
			        completed_at = ?, updated_at = ?
			 WHERE id = ?`,
			string(nextAsgState), ts, ts, a.ID,
		); err != nil {
			return nil, nil, err
		}
		a.State = nextAsgState
		expiredAsgs = append(expiredAsgs, a)
		expCount++

		c, cErr := getChildTaskTx(ctx, tx, a.ChildTaskID)
		if cErr == nil && c.LeaseToken == a.LeaseToken && !domain.IsChildTerminal(c.State) {
			nextTok, tErr := nextLeaseTokenTx(ctx, tx)
			if tErr != nil {
				return nil, nil, tErr
			}
			c.LeaseToken = nextTok
			c.LeaseOwner = ""
			c.LeaseExpiresAt = nil
			c.UpdatedAt = now
			if nextAsgState == domain.AssignmentCancelled {
				c.State = domain.ChildCancelled
				c.CompletedAt = &now
			} else {
				c.State = domain.ChildQueued
				c.ErrorMessage = "previous remote node lease expired; reassigned"
				reassCount++
			}
			if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
				return nil, nil, err
			}
			_, _ = tx.ExecContext(
				ctx,
				`UPDATE child_attempts SET status = 'EXPIRED', error_message = 'remote node lease expired', completed_at = ?
				 WHERE child_task_id = ? AND attempt_number = ? AND status = 'RUNNING'`,
				ts, a.ChildTaskID, a.AttemptNumber,
			)
		}

		payload, _ := json.Marshal(map[string]any{
			"assignment_id": a.ID,
			"child_id":      a.ChildTaskID,
			"node_id":       a.NodeID,
			"lease_token":   a.LeaseToken,
			"state":         nextAsgState,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      a.ParentTaskID,
			Type:        "p4.assignment_expired",
			Actor:       "cluster_scheduler",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return nil, nil, err
		}
		events = append(events, ev)
	}

	if expCount > 0 || reassCount > 0 {
		if err := recordP4MetricDeltaTx(ctx, tx, 0, 0, 0, expCount, reassCount, 0, 0, now); err != nil {
			return nil, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	for _, ev := range events {
		s.broadcast(ev)
	}
	if len(expiredAsgs) > 0 {
		recMs := float64(time.Since(start).Microseconds()) / 1000.0
		_ = s.RecordP4Latencies(ctx, 0, 0, 0, recMs)
	}
	return expiredAsgs, markedOffline, nil
}

// recoverP4InFlight reconciles active node_assignments on control-plane startup while preserving valid unexpired remote leases.
func (s *SQLiteStore) recoverP4InFlight(ctx context.Context, _ string, now time.Time) error {
	ts := formatTime(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(
		ctx,
		`SELECT `+nodeAssignmentSelectCols+` FROM node_assignments WHERE state IN (?, ?, ?, ?)`,
		string(domain.AssignmentAssigned), string(domain.AssignmentRunning), string(domain.AssignmentCancelling), string(domain.AssignmentArtifactReceived),
	)
	if err != nil {
		return err
	}
	var active []domain.NodeAssignment
	for rows.Next() {
		a, sErr := scanNodeAssignment(rows)
		if sErr != nil {
			_ = rows.Close()
			return sErr
		}
		active = append(active, a)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	var events []domain.Event
	var expCount int64
	for _, a := range active {
		expired := !a.LeaseExpiresAt.After(now)
		c, cErr := getChildTaskTx(ctx, tx, a.ChildTaskID)
		childDiverged := cErr != nil || c.LeaseToken != a.LeaseToken || (c.State != domain.ChildRunning && c.State != domain.ChildVerifying)
		var nodeStatus string
		_ = tx.QueryRowContext(ctx, `SELECT status FROM nodes WHERE id = ?`, a.NodeID).Scan(&nodeStatus)
		revoked := nodeStatus == string(domain.NodeStatusRevoked)

		if !expired && !childDiverged && !revoked {
			// Healthy unexpired remote lease survives control-plane restart.
			continue
		}

		nextState := domain.AssignmentExpired
		if a.CancelRequested || a.State == domain.AssignmentCancelling {
			nextState = domain.AssignmentCancelled
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE node_assignments SET state = ?, completed_at = ?, updated_at = ? WHERE id = ?`,
			string(nextState), ts, ts, a.ID,
		); err != nil {
			return err
		}
		expCount++

		if cErr == nil && c.LeaseToken == a.LeaseToken && !domain.IsChildTerminal(c.State) {
			nextTok, tErr := nextLeaseTokenTx(ctx, tx)
			if tErr != nil {
				return tErr
			}
			c.LeaseToken = nextTok
			c.LeaseOwner = ""
			c.LeaseExpiresAt = nil
			c.UpdatedAt = now
			if nextState == domain.AssignmentCancelled {
				c.State = domain.ChildCancelled
				c.CompletedAt = &now
			} else {
				c.State = domain.ChildQueued
			}
			if _, err := updateChildTaskTx(ctx, tx, c, nil); err != nil {
				return err
			}
		}

		payload, _ := json.Marshal(map[string]any{
			"assignment_id": a.ID,
			"child_id":      a.ChildTaskID,
			"node_id":       a.NodeID,
			"recovered_to":  nextState,
		})
		ev, err := appendEventTx(ctx, tx, domain.Event{
			TaskID:      a.ParentTaskID,
			Type:        "p4.assignment_recovered",
			Actor:       "control_plane",
			PayloadJSON: string(payload),
		}, now)
		if err != nil {
			return err
		}
		events = append(events, ev)
	}

	if expCount > 0 {
		if err := recordP4MetricDeltaTx(ctx, tx, 0, 0, 0, expCount, 0, 0, 0, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, ev := range events {
		s.broadcast(ev)
	}
	return nil
}
