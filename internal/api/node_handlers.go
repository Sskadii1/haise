package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/Sskadii1/haise/internal/store"
)

func generateRandomSecret(numBytes int) (string, error) {
	if numBytes < 16 {
		numBytes = 16
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *Server) decodeLimitedJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func (s *Server) writeNodeErr(w http.ResponseWriter, err error) {
	msg := s.redact(err.Error())
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) || errors.Is(err, nodeproto.ErrArtifactTooLarge) {
		writeErr(w, http.StatusRequestEntityTooLarge, msg)
		return
	}
	switch {
	case errors.Is(err, nodeproto.ErrProtocolVersionMismatch),
		errors.Is(err, nodeproto.ErrMalformedRequest),
		errors.Is(err, nodeproto.ErrUnsafeArchive),
		errors.Is(err, controlplane.ErrUnauthorizedArtifactExtraction):
		writeErr(w, http.StatusBadRequest, msg)
	case errors.Is(err, store.ErrInvalidAuth), errors.Is(err, store.ErrTokenExpired):
		writeErr(w, http.StatusUnauthorized, msg)
	case errors.Is(err, store.ErrNodeRevoked):
		writeErr(w, http.StatusForbidden, msg)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, msg)
	case errors.Is(err, store.ErrStaleLease),
		errors.Is(err, store.ErrLeaseHeld),
		errors.Is(err, store.ErrLeaseExpired),
		errors.Is(err, store.ErrDuplicateResult),
		errors.Is(err, store.ErrApprovalMismatch),
		errors.Is(err, store.ErrMissingDependency):
		writeErr(w, http.StatusConflict, msg)
	case errors.Is(err, store.ErrInvalidPolicy),
		errors.Is(err, store.ErrInvalidArtifact),
		errors.Is(err, store.ErrUnauthorizedScope),
		errors.Is(err, store.ErrNodeIncompatible):
		writeErr(w, http.StatusBadRequest, msg)
	default:
		writeErr(w, http.StatusInternalServerError, msg)
	}
}

// withNodeAuth strictly validates node identity, bearer token (never operator token), revocation/expiry, and protocol version.
func (s *Server) withNodeAuth(next func(http.ResponseWriter, *http.Request, domain.NodeInfo)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		protoVer := strings.TrimSpace(r.Header.Get(nodeproto.HeaderProtocolVersion))
		if err := nodeproto.ValidateProtocolVersion(protoVer); err != nil {
			s.writeNodeErr(w, err)
			return
		}
		nodeID := strings.TrimSpace(r.Header.Get(nodeproto.HeaderNodeID))
		if err := nodeproto.ValidateSafeID("node_id", nodeID); err != nil {
			s.writeNodeErr(w, err)
			return
		}
		authHdr := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHdr, "Bearer ") {
			writeErr(w, http.StatusUnauthorized, "unauthorized: valid node bearer token required")
			return
		}
		rawTok := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		if rawTok == "" || rawTok == strings.TrimSpace(s.authToken) {
			writeErr(w, http.StatusUnauthorized, "unauthorized: valid node token required")
			return
		}
		node, err := s.engine.Store().AuthenticateNode(r.Context(), nodeID, rawTok)
		if err != nil {
			s.writeNodeErr(w, err)
			return
		}
		s.redactor.AddSecret(rawTok)
		next(w, r, node)
	}
}

// --- Operator Cluster Endpoints (/api/v1/cluster/*) ---

func (s *Server) handleGetClusterSnapshot(w http.ResponseWriter, r *http.Request) {
	snap, err := s.engine.Cluster().Snapshot(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

type createEnrollmentReq struct {
	NodeName         string                     `json:"node_name"`
	AllowedRole      domain.NodeRole            `json:"allowed_role"`
	TTLSeconds       int                        `json:"ttl_seconds"`
	AuthorizedPolicy *domain.NodeOperatorPolicy `json:"authorized_policy,omitempty"`
}

func (s *Server) handleCreateEnrollmentToken(w http.ResponseWriter, r *http.Request) {
	var req createEnrollmentReq
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if req.AllowedRole == "" {
		req.AllowedRole = domain.NodeRoleWorker
	}
	ttl := 15 * time.Minute
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	rawTok, err := generateRandomSecret(24)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "generate token failed")
		return
	}
	rawTok = "enr_" + rawTok
	s.redactor.AddSecret(rawTok)

	rec, err := s.engine.Store().CreateEnrollmentToken(r.Context(), req.NodeName, req.AllowedRole, rawTok, req.AuthorizedPolicy, "operator", ttl)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":                rec.ID,
		"node_name":         rec.NodeName,
		"allowed_role":      rec.AllowedRole,
		"enrollment_token":  rawTok,
		"expires_at":        rec.ExpiresAt,
		"authorized_policy": rec.AuthorizedPolicy,
	})
}

func (s *Server) handleClusterListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.engine.Store().ListNodes(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if nodes == nil {
		nodes = []domain.NodeInfo{}
	}
	writeJSON(w, http.StatusOK, nodes)
}

func (s *Server) handleClusterGetNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	node, err := s.engine.Store().GetNode(r.Context(), id)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	asgs, _ := s.engine.Store().ListNodeAssignments(r.Context(), id, false, 50)
	if asgs == nil {
		asgs = []domain.NodeAssignment{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"node":        node,
		"assignments": asgs,
	})
}

func (s *Server) handleUpdateNodePolicy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var pol domain.NodeOperatorPolicy
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &pol); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON policy payload")
		return
	}
	updated, err := s.engine.Store().UpdateNodeOperatorPolicy(r.Context(), id, pol, "operator")
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

type nodeLifecycleReq struct {
	Actor      string `json:"actor"`
	Reason     string `json:"reason"`
	TTLSeconds int    `json:"ttl_seconds"`
}

func (s *Server) handleNodeLifecycleAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req nodeLifecycleReq
		_ = s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req)
		if req.Actor == "" {
			req.Actor = "operator"
		}
		var (
			updated domain.NodeInfo
			err     error
		)
		switch action {
		case "drain":
			updated, err = s.engine.Store().SetNodeStatus(r.Context(), id, domain.NodeStatusDraining, req.Reason, req.Actor)
		case "resume":
			updated, err = s.engine.Store().SetNodeStatus(r.Context(), id, domain.NodeStatusOnline, req.Reason, req.Actor)
		case "quarantine":
			updated, err = s.engine.Store().SetNodeStatus(r.Context(), id, domain.NodeStatusQuarantined, req.Reason, req.Actor)
		case "revoke":
			updated, err = s.engine.Store().RevokeNode(r.Context(), id, req.Reason, req.Actor)
		case "rotate-token":
			newTok, gErr := generateRandomSecret(24)
			if gErr != nil {
				writeErr(w, http.StatusInternalServerError, "token generation failed")
				return
			}
			newTok = "nd_" + newTok
			s.redactor.AddSecret(newTok)
			ttl := 24 * time.Hour
			if req.TTLSeconds > 0 {
				ttl = time.Duration(req.TTLSeconds) * time.Second
			}
			updated, err = s.engine.Store().RotateNodeToken(r.Context(), id, newTok, ttl, req.Actor)
			if err != nil {
				s.writeNodeErr(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"node":       updated,
				"node_token": newTok,
			})
			return
		default:
			writeErr(w, http.StatusBadRequest, "unsupported action")
			return
		}
		if err != nil {
			s.writeNodeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func (s *Server) handleClusterListAssignments(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
	activeOnly := r.URL.Query().Get("active") == "true" || r.URL.Query().Get("active") == "1"
	asgs, err := s.engine.Store().ListNodeAssignments(r.Context(), nodeID, activeOnly, 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if asgs == nil {
		asgs = []domain.NodeAssignment{}
	}
	writeJSON(w, http.StatusOK, asgs)
}

// --- Node Runner Protocol Endpoints (/api/v1/node/v1/*) ---

func (s *Server) handleNodeRegister(w http.ResponseWriter, r *http.Request) {
	var req nodeproto.RegisterRequest
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeErr(w, http.StatusBadRequest, "invalid JSON registration payload")
		return
	}
	if err := req.Validate(); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	s.redactor.AddSecret(req.EnrollmentToken)

	rawNodeTok, err := generateRandomSecret(24)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "generate node token failed")
		return
	}
	rawNodeTok = "nd_" + rawNodeTok
	s.redactor.AddSecret(rawNodeTok)

	node, err := s.engine.Store().ConsumeEnrollmentTokenAndRegisterNode(
		r.Context(),
		req.EnrollmentToken,
		req.NodeName,
		req.Role,
		req.ProtocolVersion,
		req.Capabilities,
		req.Telemetry,
		rawNodeTok,
		24*time.Hour,
	)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	tokExp := time.Now().UTC().Add(24 * time.Hour)
	if node.TokenExpiresAt != nil {
		tokExp = *node.TokenExpiresAt
	}
	cpID := "node-local"
	if snap, sErr := s.engine.Cluster().Snapshot(r.Context()); sErr == nil && snap.ControlPlaneNodeID != "" {
		cpID = snap.ControlPlaneNodeID
	}
	writeJSON(w, http.StatusCreated, nodeproto.RegisterResponse{
		ProtocolVersion:      nodeproto.ProtocolVersion,
		NodeID:               node.ID,
		NodeName:             node.Name,
		Role:                 node.Role,
		NodeToken:            rawNodeTok,
		TokenExpiresAt:       tokExp,
		AuthorizedPolicy:     node.AuthorizedPolicy,
		HeartbeatIntervalSec: nodeproto.DefaultHeartbeatSec,
		ControlPlaneNodeID:   cpID,
	})
}

func (s *Server) handleNodeHeartbeat(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	var req nodeproto.HeartbeatRequest
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if err := req.Validate(); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if req.NodeID != node.ID {
		s.writeNodeErr(w, store.ErrInvalidAuth)
		return
	}
	approxBytes := r.ContentLength
	if approxBytes < 0 {
		approxBytes = 256
	}
	updated, cancels, err := s.engine.Store().UpdateNodeHeartbeat(r.Context(), node.ID, req.Status, req.Capabilities, req.Telemetry, approxBytes)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nodeproto.HeartbeatResponse{
		ProtocolVersion:     nodeproto.ProtocolVersion,
		NodeID:              updated.ID,
		Status:              updated.Status,
		AuthorizedPolicy:    updated.AuthorizedPolicy,
		CancelAssignmentIDs: cancels,
		TokenExpiresAt:      updated.TokenExpiresAt,
		ServerTime:          time.Now().UTC(),
	})
}

func (s *Server) handleNodePoll(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	var req nodeproto.PollWorkRequest
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	resp, err := s.engine.Cluster().PollWorkForNode(r.Context(), node.ID, req)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func parseLeaseHeaderOrQuery(r *http.Request) (int64, error) {
	raw := strings.TrimSpace(r.Header.Get(nodeproto.HeaderArtifactLeaseToken))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("lease_token"))
	}
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, nodeproto.ErrMalformedRequest
	}
	return v, nil
}

func (s *Server) handleNodeDownloadSource(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	asgID := r.PathValue("id")
	leaseTok, lErr := parseLeaseHeaderOrQuery(r)
	if lErr != nil {
		s.writeNodeErr(w, lErr)
		return
	}
	bundlePath, asg, err := s.engine.Cluster().OpenSourceBundleForNode(r.Context(), asgID, node.ID, leaseTok)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	f, err := os.Open(bundlePath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "source bundle missing")
		return
	}
	defer func() { _ = f.Close() }()
	stat, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "stat source bundle failed")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-HAISE-Source-SHA256", asg.SourceBundleHash)
	http.ServeContent(w, r, asgID+".bundle", stat.ModTime(), f)
}

func (s *Server) handleNodeRenewLease(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	asgID := r.PathValue("id")
	var req nodeproto.RenewLeaseRequest
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if err := req.Validate(); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if req.NodeID != node.ID {
		s.writeNodeErr(w, store.ErrInvalidAuth)
		return
	}
	ttl := 30 * time.Second
	if req.ExtendSeconds > 0 {
		ttl = time.Duration(req.ExtendSeconds) * time.Second
	}
	asg, err := s.engine.Store().RenewNodeAssignmentLeaseFenced(r.Context(), asgID, node.ID, req.LeaseToken, ttl)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nodeproto.RenewLeaseResponse{
		ProtocolVersion: nodeproto.ProtocolVersion,
		LeaseToken:      asg.LeaseToken,
		LeaseExpiresAt:  asg.LeaseExpiresAt,
		CancelRequested: asg.CancelRequested || asg.State == domain.AssignmentCancelling,
		ServerTime:      time.Now().UTC(),
	})
}

func (s *Server) handleNodeAssignmentEvents(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	asgID := r.PathValue("id")
	var req nodeproto.ProgressEventRequest
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if err := req.Validate(); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	if req.NodeID != node.ID {
		s.writeNodeErr(w, store.ErrInvalidAuth)
		return
	}
	if err := s.engine.Store().RecordAssignmentProgressFenced(r.Context(), asgID, node.ID, req.LeaseToken, req.Step, req.Message, req.ObservedMemBytes); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleNodeUploadArtifact(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	asgID := r.PathValue("id")
	leaseTok, lErr := parseLeaseHeaderOrQuery(r)
	if lErr != nil || leaseTok <= 0 {
		s.writeNodeErr(w, nodeproto.ErrMalformedRequest)
		return
	}
	var offset int64
	if rawOff := strings.TrimSpace(r.Header.Get(nodeproto.HeaderArtifactOffset)); rawOff != "" {
		v, err := strconv.ParseInt(rawOff, 10, 64)
		if err != nil {
			s.writeNodeErr(w, nodeproto.ErrMalformedRequest)
			return
		}
		offset = v
	}
	final := false
	if rawFin := strings.TrimSpace(r.Header.Get(nodeproto.HeaderArtifactFinal)); rawFin == "true" || rawFin == "1" {
		final = true
	}
	expectedSHA := strings.TrimSpace(r.Header.Get(nodeproto.HeaderArtifactSHA256))
	format := strings.TrimSpace(r.Header.Get(nodeproto.HeaderArtifactFormat))

	r.Body = http.MaxBytesReader(w, r.Body, nodeproto.DefaultMaxArtifactBytes+4096)
	resp, err := s.engine.Cluster().ReceiveArtifactChunk(r.Context(), asgID, node.ID, leaseTok, offset, final, expectedSHA, format, r.Body)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleNodeSubmitResult(w http.ResponseWriter, r *http.Request, node domain.NodeInfo) {
	asgID := r.PathValue("id")
	var req nodeproto.AssignmentResultRequest
	if err := s.decodeLimitedJSON(w, r, nodeproto.MaxControlBodyBytes, &req); err != nil {
		s.writeNodeErr(w, err)
		return
	}
	resp, err := s.engine.Cluster().AcceptRemoteResult(r.Context(), asgID, node.ID, req)
	if err != nil {
		s.writeNodeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
