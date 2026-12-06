package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/store"
	"github.com/Sskadii1/haise/internal/ui"
)

// Server exposes the HAISE HTTP + SSE control-plane API and embedded mobile dashboard.
type Server struct {
	engine    *controlplane.Engine
	authToken string
	mux       *http.ServeMux
	redactor  *redact.Redactor
}

// NewServer initializes routes, auth middleware, and secret redaction.
func NewServer(engine *controlplane.Engine, authToken string) *Server {
	s := &Server{
		engine:    engine,
		authToken: authToken,
		mux:       http.NewServeMux(),
		redactor:  redact.New(authToken),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.withAuth(s.handleHealth))
	s.mux.HandleFunc("GET /api/v1/doctor", s.withAuth(s.handleDoctor))
	s.mux.HandleFunc("GET /api/v1/pool", s.withAuth(s.handleGetPool))

	s.mux.HandleFunc("GET /api/v1/projects", s.withAuth(s.handleListProjects))
	s.mux.HandleFunc("POST /api/v1/projects", s.withAuth(s.handleCreateProject))

	s.mux.HandleFunc("GET /api/v1/tasks", s.withAuth(s.handleListTasks))
	s.mux.HandleFunc("POST /api/v1/tasks", s.withAuth(s.handleSubmitTask))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}", s.withAuth(s.handleGetTask))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/diff", s.withAuth(s.handleGetTaskDiff))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/evidence", s.withAuth(s.handleGetTaskEvidence))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/hypotheses", s.withAuth(s.handleGetTaskHypotheses))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/debate", s.withAuth(s.handleGetTaskDebate))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/ledgers", s.withAuth(s.handleGetTaskLedgers))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/children", s.withAuth(s.handleGetTaskChildren))
	s.mux.HandleFunc("GET /api/v1/tasks/{id}/integration", s.withAuth(s.handleGetTaskIntegration))

	s.mux.HandleFunc("POST /api/v1/tasks/{id}/approve", s.withAuth(s.handleTaskAction("approve")))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/reject", s.withAuth(s.handleTaskAction("reject")))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/rework", s.withAuth(s.handleTaskAction("rework")))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/pause", s.withAuth(s.handleTaskAction("pause")))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/resume", s.withAuth(s.handleTaskAction("resume")))
	s.mux.HandleFunc("POST /api/v1/tasks/{id}/cancel", s.withAuth(s.handleTaskAction("cancel")))

	s.mux.HandleFunc("GET /api/v1/nodes", s.withAuth(s.handleListNodes))
	s.mux.HandleFunc("POST /api/v1/nodes/register", s.withAuth(s.handleRegisterNode))
	s.mux.HandleFunc("POST /api/v1/nodes/heartbeat", s.withAuth(s.handleHeartbeatNode))

	// P4 Operator Cluster Administration API (/api/v1/cluster/*, strictly operator bearer auth).
	s.mux.HandleFunc("GET /api/v1/cluster", s.withAuth(s.handleGetClusterSnapshot))
	s.mux.HandleFunc("POST /api/v1/cluster/enrollment-tokens", s.withAuth(s.handleCreateEnrollmentToken))
	s.mux.HandleFunc("GET /api/v1/cluster/nodes", s.withAuth(s.handleClusterListNodes))
	s.mux.HandleFunc("GET /api/v1/cluster/nodes/{id}", s.withAuth(s.handleClusterGetNode))
	s.mux.HandleFunc("PUT /api/v1/cluster/nodes/{id}/policy", s.withAuth(s.handleUpdateNodePolicy))
	s.mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/drain", s.withAuth(s.handleNodeLifecycleAction("drain")))
	s.mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/resume", s.withAuth(s.handleNodeLifecycleAction("resume")))
	s.mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/quarantine", s.withAuth(s.handleNodeLifecycleAction("quarantine")))
	s.mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/revoke", s.withAuth(s.handleNodeLifecycleAction("revoke")))
	s.mux.HandleFunc("POST /api/v1/cluster/nodes/{id}/rotate-token", s.withAuth(s.handleNodeLifecycleAction("rotate-token")))
	s.mux.HandleFunc("GET /api/v1/cluster/assignments", s.withAuth(s.handleClusterListAssignments))

	// P4 Node Runner Wire Protocol (/api/v1/node/v1/*, strictly node auth / single-use enrollment token).
	s.mux.HandleFunc("POST /api/v1/node/v1/register", s.handleNodeRegister)
	s.mux.HandleFunc("POST /api/v1/node/v1/heartbeat", s.withNodeAuth(s.handleNodeHeartbeat))
	s.mux.HandleFunc("POST /api/v1/node/v1/poll", s.withNodeAuth(s.handleNodePoll))
	s.mux.HandleFunc("GET /api/v1/node/v1/assignments/{id}/source", s.withNodeAuth(s.handleNodeDownloadSource))
	s.mux.HandleFunc("POST /api/v1/node/v1/assignments/{id}/lease/renew", s.withNodeAuth(s.handleNodeRenewLease))
	s.mux.HandleFunc("POST /api/v1/node/v1/assignments/{id}/events", s.withNodeAuth(s.handleNodeAssignmentEvents))
	s.mux.HandleFunc("PUT /api/v1/node/v1/assignments/{id}/artifact", s.withNodeAuth(s.handleNodeUploadArtifact))
	s.mux.HandleFunc("POST /api/v1/node/v1/assignments/{id}/result", s.withNodeAuth(s.handleNodeSubmitResult))

	s.mux.HandleFunc("GET /api/v1/events", s.withAuth(s.handleEventsSSE))

	// Serve embedded mobile-first web dashboard for root and static assets.
	s.mux.Handle("/", ui.Handler())
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(s.authToken) == "" {
			writeErr(w, http.StatusUnauthorized, "unauthorized: server auth token not configured")
			return
		}
		got := ""
		authHdr := r.Header.Get("Authorization")
		if strings.HasPrefix(authHdr, "Bearer ") {
			got = strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.authToken)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="haise"`)
			writeErr(w, http.StatusUnauthorized, "unauthorized: valid bearer token required")
			return
		}
		next(w, r)
	}
}

func (s *Server) redact(in string) string {
	return s.redactor.Redact(in)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	hw, _ := s.engine.Compute().DiscoverHardware(r.Context())
	tasks, _ := s.engine.Store().ListTasks(r.Context(), "", "", 500)
	counts := make(map[string]int)
	for _, t := range tasks {
		counts[string(t.State)]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           "ok",
		"resources":        controlplane.CaptureResourceSnapshot(),
		"hardware":         hw,
		"task_counts":      counts,
		"pool":             s.engine.PoolSnapshot(),
		"sandbox_backends": s.engine.Compute().SandboxStatus(r.Context()),
	})
}

type poolStatusResponse struct {
	domain.PoolSnapshot
	SandboxBackends []execsec.BackendStatus `json:"sandbox_backends"`
}

func (s *Server) handleGetPool(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, poolStatusResponse{
		PoolSnapshot:    s.engine.PoolSnapshot(),
		SandboxBackends: s.engine.Compute().SandboxStatus(r.Context()),
	})
}

func (s *Server) handleGetTaskChildren(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.engine.Store().GetTask(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	children, err := s.engine.Store().ListChildTasks(r.Context(), id, 0)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if children == nil {
		children = []domain.ChildTask{}
	}
	attempts := make(map[string][]domain.ChildAttempt, len(children))
	for i := range children {
		children[i].ErrorMessage = s.redact(children[i].ErrorMessage)
		atts, aErr := s.engine.Store().ListChildAttempts(r.Context(), children[i].ID)
		if aErr == nil {
			if atts == nil {
				atts = []domain.ChildAttempt{}
			}
			for j := range atts {
				atts[j].ErrorMessage = s.redact(atts[j].ErrorMessage)
			}
			attempts[children[i].ID] = atts
		}
	}
	tel, telErr := s.engine.Store().GetLatestP3Telemetry(r.Context(), id)
	if telErr != nil && !errors.Is(telErr, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, s.redact(telErr.Error()))
		return
	}
	if errors.Is(telErr, store.ErrNotFound) {
		tel = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":   id,
		"children":  children,
		"attempts":  attempts,
		"telemetry": tel,
	})
}

func (s *Server) handleGetTaskIntegration(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task, err := s.engine.Store().GetTask(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	queue, err := s.engine.Store().ListIntegrationQueue(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if queue == nil {
		queue = []domain.IntegrationItem{}
	}
	parentAttempt := task.ReworkCount + 1
	children, _ := s.engine.Store().ListChildTasks(r.Context(), id, 0)
	for _, c := range children {
		if c.ParentAttempt > parentAttempt {
			parentAttempt = c.ParentAttempt
		}
	}
	cp, cpErr := s.engine.Store().GetIntegrationCheckpoint(r.Context(), id, parentAttempt)
	if cpErr != nil && !errors.Is(cpErr, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, s.redact(cpErr.Error()))
		return
	}
	if errors.Is(cpErr, store.ErrNotFound) {
		cp = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":    id,
		"checkpoint": cp,
		"queue":      queue,
	})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	report, err := provider.RunDoctor(r.Context(), s.engine.Compute(), s.engine.Providers())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.engine.Store().ListProjects(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if list == nil {
		list = []domain.Project{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req domain.Project
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	created, err := s.engine.Store().CreateProject(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrAlreadyExists) {
			status = http.StatusConflict
		}
		writeErr(w, status, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 200
	if raw := q.Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	tasks, err := s.engine.Store().ListTasks(r.Context(), q.Get("state"), q.Get("project_id"), limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if tasks == nil {
		tasks = []domain.Task{}
	}
	writeJSON(w, http.StatusOK, tasks)
}

type submitTaskReq struct {
	IdempotencyKey      string                 `json:"idempotency_key"`
	ProjectID           string                 `json:"project_id"`
	ProjectName         string                 `json:"project_name"`
	Title               string                 `json:"title"`
	Description         string                 `json:"description"`
	Complexity          domain.ComplexityClass `json:"complexity"`
	ProviderID          string                 `json:"provider_id"`
	SubleadAProviderID  string                 `json:"sublead_a_provider_id"`
	SubleadBProviderID  string                 `json:"sublead_b_provider_id"`
	SubleadAAccountID   string                 `json:"sublead_a_account_id"`
	SubleadBAccountID   string                 `json:"sublead_b_account_id"`
	Priority            int                    `json:"priority"`
	VerifyCommand       string                 `json:"verify_command"`
	RequireApproval     bool                   `json:"require_approval"`
	SpecPayload         string                 `json:"spec_payload"`
	ToolCategory        string                 `json:"tool_category"`
	MaxRetries          *int                   `json:"max_retries"`
	MaxReworkCycles     *int                   `json:"max_rework_cycles"`
	MaxDebateRounds     *int                   `json:"max_debate_rounds"`
	MaxProviderCalls    *int                   `json:"max_provider_calls"`
	DebateBudgetSeconds *int                   `json:"debate_budget_seconds"`
	BudgetSeconds       *int                   `json:"budget_seconds"`
	DependsOn           []string               `json:"depends_on"`
}

func (s *Server) handleSubmitTask(w http.ResponseWriter, r *http.Request) {
	var req submitTaskReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, s.redact("invalid JSON: "+err.Error()))
		return
	}
	projID := req.ProjectID
	if projID == "" && req.ProjectName != "" {
		p, err := s.engine.Store().GetProjectByName(r.Context(), req.ProjectName)
		if err != nil {
			writeErr(w, http.StatusNotFound, s.redact("project not found: "+req.ProjectName))
			return
		}
		projID = p.ID
	}

	maxRetries := 2
	if req.MaxRetries != nil {
		maxRetries = *req.MaxRetries
	}
	maxRework := 2
	if req.MaxReworkCycles != nil {
		maxRework = *req.MaxReworkCycles
	}
	maxDebate := 0
	if req.MaxDebateRounds != nil {
		maxDebate = *req.MaxDebateRounds
	}
	maxProviderCalls := 0
	if req.MaxProviderCalls != nil {
		maxProviderCalls = *req.MaxProviderCalls
	}
	debateBudget := 0
	if req.DebateBudgetSeconds != nil {
		debateBudget = *req.DebateBudgetSeconds
	}
	budget := 300
	if req.BudgetSeconds != nil {
		budget = *req.BudgetSeconds
	}

	task, existed, err := s.engine.Store().SubmitTask(r.Context(), domain.Task{
		IdempotencyKey:      req.IdempotencyKey,
		ProjectID:           projID,
		Title:               req.Title,
		Description:         req.Description,
		Complexity:          req.Complexity,
		ProviderID:          req.ProviderID,
		SubleadAProviderID:  req.SubleadAProviderID,
		SubleadBProviderID:  req.SubleadBProviderID,
		SubleadAAccountID:   req.SubleadAAccountID,
		SubleadBAccountID:   req.SubleadBAccountID,
		Priority:            req.Priority,
		VerifyCommand:       req.VerifyCommand,
		RequireApproval:     req.RequireApproval,
		SpecPayload:         req.SpecPayload,
		ToolCategory:        req.ToolCategory,
		MaxRetries:          maxRetries,
		MaxReworkCycles:     maxRework,
		MaxDebateRounds:     maxDebate,
		MaxProviderCalls:    maxProviderCalls,
		DebateBudgetSeconds: debateBudget,
		BudgetSeconds:       budget,
	}, req.DependsOn)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, store.ErrDependencyCycle) {
			status = http.StatusConflict
		}
		writeErr(w, status, s.redact(err.Error()))
		return
	}
	s.engine.Wake()
	statusCode := http.StatusCreated
	if existed {
		statusCode = http.StatusOK
	}
	writeJSON(w, statusCode, task)
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	task, err := s.engine.Store().GetTask(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	approvals, _ := s.engine.Store().ListApprovals(r.Context(), id)
	deps, _ := s.engine.Store().GetDependencies(r.Context(), id)
	if approvals == nil {
		approvals = []domain.ApprovalRecord{}
	}
	if deps == nil {
		deps = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task":         task,
		"approvals":    approvals,
		"dependencies": deps,
	})
}

func (s *Server) handleGetTaskDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	diffText, err := s.engine.GetTaskDiff(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"task_id": id,
		"diff":    diffText,
	})
}

func (s *Server) handleGetTaskEvidence(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ev, err := s.engine.Store().ListEvidence(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if ev == nil {
		ev = []domain.EvidenceRecord{}
	}
	writeJSON(w, http.StatusOK, ev)
}

func (s *Server) handleGetTaskHypotheses(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	hyps, err := s.engine.Store().ListHypotheses(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if hyps == nil {
		hyps = []domain.HypothesisRecord{}
	}
	for i := range hyps {
		if !hyps[i].Revealed {
			hyps[i].PayloadJSON = ""
		} else {
			hyps[i].PayloadJSON = s.redact(hyps[i].PayloadJSON)
		}
	}
	writeJSON(w, http.StatusOK, hyps)
}

func (s *Server) parseJSONOrNil(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	redacted := s.redact(raw)
	var out any
	if err := json.Unmarshal([]byte(redacted), &out); err != nil {
		return redacted
	}
	return out
}

func (s *Server) handleGetTaskDebate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.engine.Store().GetTask(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "task not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}

	subs, err := s.engine.Store().ListSubmissions(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	if subs == nil {
		subs = []store.SubleadSubmissionRow{}
	}
	for i := range subs {
		if !subs[i].Revealed {
			subs[i].PayloadJSON = ""
		} else {
			subs[i].PayloadJSON = s.redact(subs[i].PayloadJSON)
		}
	}

	rawRounds, err := s.engine.Store().ListDebateRounds(r.Context(), id, -1)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	rounds := make([]any, 0, len(rawRounds))
	for _, raw := range rawRounds {
		if parsed := s.parseJSONOrNil(raw); parsed != nil {
			rounds = append(rounds, parsed)
		}
	}

	planJSON, decisionJSON, planSHA256, validated, err := s.engine.Store().GetLatestSynthesizedPlan(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}

	telJSON, err := s.engine.Store().GetLatestDebateTelemetry(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"task_id":             id,
		"submissions":         subs,
		"rounds":              rounds,
		"synthesized_plan":    s.parseJSONOrNil(planJSON),
		"resolution_decision": s.parseJSONOrNil(decisionJSON),
		"plan_sha256":         planSHA256,
		"validated":           validated,
		"telemetry":           s.parseJSONOrNil(telJSON),
	})
}

func (s *Server) handleGetTaskLedgers(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tl, pl, err := s.engine.Store().GetLedgers(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "ledgers not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"task_ledger":     tl,
		"progress_ledger": pl,
	})
}

type actionReq struct {
	Actor                string `json:"actor"`
	Reason               string `json:"reason"`
	ExpectedCommitSHA    string `json:"expected_commit_sha"`
	ExpectedArtifactHash string `json:"expected_artifact_hash"`
}

func (s *Server) handleTaskAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		var req actionReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Actor == "" {
			req.Actor = "operator"
		}

		var updated domain.Task
		var err error
		switch action {
		case "approve":
			updated, err = s.engine.ApproveTaskBound(r.Context(), id, req.ExpectedCommitSHA, req.ExpectedArtifactHash, req.Actor, req.Reason)
		case "reject":
			updated, err = s.engine.RejectTask(r.Context(), id, req.Actor, req.Reason)
		case "rework":
			updated, err = s.engine.RequestRework(r.Context(), id, req.Actor, req.Reason)
		case "pause":
			updated, err = s.engine.PauseTask(r.Context(), id, req.Actor, req.Reason)
		case "resume":
			updated, err = s.engine.ResumeTask(r.Context(), id, req.Actor)
		case "cancel":
			updated, err = s.engine.CancelTask(r.Context(), id, req.Actor, req.Reason)
		default:
			writeErr(w, http.StatusBadRequest, "unsupported action")
			return
		}
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, store.ErrNotFound) {
				status = http.StatusNotFound
			} else if errors.Is(err, store.ErrApprovalMismatch) {
				status = http.StatusConflict
			}
			writeErr(w, status, s.redact(err.Error()))
			return
		}
		writeJSON(w, http.StatusOK, updated)
	}
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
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

type registerNodeReq struct {
	Name         string            `json:"name"`
	Role         domain.NodeRole   `json:"role"`
	Capabilities map[string]string `json:"capabilities"`
	Token        string            `json:"token"`
}

func (s *Server) handleRegisterNode(w http.ResponseWriter, r *http.Request) {
	var req registerNodeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	node, err := s.engine.Store().RegisterNode(r.Context(), domain.NodeInfo{
		Name:         req.Name,
		Role:         req.Role,
		Capabilities: req.Capabilities,
		Status:       "online",
	}, req.Token)
	if err != nil {
		writeErr(w, http.StatusBadRequest, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusCreated, node)
}

type heartbeatReq struct {
	NodeID       string            `json:"node_id"`
	Token        string            `json:"token"`
	Status       string            `json:"status"`
	Capabilities map[string]string `json:"capabilities"`
}

func (s *Server) handleHeartbeatNode(w http.ResponseWriter, r *http.Request) {
	var req heartbeatReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	node, err := s.engine.Store().HeartbeatNode(r.Context(), req.NodeID, req.Token, req.Status, req.Capabilities)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrInvalidAuth) {
			status = http.StatusUnauthorized
		} else if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, status, s.redact(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, node)
}
