package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/transport"
	"github.com/google/uuid"
)

// Credentials stores persistent 0600 authentication and TLS trust configuration for an enrolled HAISE node.
type Credentials struct {
	NodeID          string          `json:"node_id"`
	NodeName        string          `json:"node_name"`
	Role            domain.NodeRole `json:"role"`
	NodeToken       string          `json:"node_token"`
	ControlPlaneURL string          `json:"control_plane_url"`
	TokenExpiresAt  time.Time       `json:"token_expires_at"`
	CACertPath      string          `json:"ca_cert_path,omitempty"`
	ClientCertPath  string          `json:"client_cert_path,omitempty"`
	ClientKeyPath   string          `json:"client_key_path,omitempty"`
	TLSServerName   string          `json:"tls_server_name,omitempty"`
}

// SaveCredentials writes node credentials with strict 0600 permissions.
func SaveCredentials(path string, creds Credentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

// LoadCredentials loads previously persisted node credentials from path.
func LoadCredentials(path string) (Credentials, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, err
	}
	var creds Credentials
	if err := json.Unmarshal(b, &creds); err != nil {
		return Credentials{}, err
	}
	return creds, nil
}

// EnrollOptions configures one-time node enrollment against a HAISE control plane.
type EnrollOptions struct {
	ControlPlaneURL string
	EnrollmentToken string
	NodeName        string
	Role            domain.NodeRole
	DataDir         string
	CredsPath       string
	CACertPath      string
	ClientCertPath  string
	ClientKeyPath   string
	TLSServerName   string
	Providers       []provider.IntelligenceProvider
}

func buildHTTPClient(caFile, clientCert, clientKey, serverName string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tlsCfg, err := transport.BuildClientTLSConfig(caFile, clientCert, clientKey, serverName)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	}, nil
}

// Enroll redeems a single-use enrollment token, registers initial hardware/sandbox telemetry,
// and persists the resulting node token in 0600 credentials storage.
func Enroll(ctx context.Context, opts EnrollOptions) (Credentials, error) {
	if opts.NodeName == "" {
		host, _ := os.Hostname()
		opts.NodeName = host
	}
	if opts.Role == "" {
		opts.Role = domain.NodeRoleWorker
	}
	if opts.DataDir == "" {
		opts.DataDir = filepath.Dir(opts.CredsPath)
	}
	compute := provider.NewLocalComputeProvider(opts.NodeName, opts.DataDir)
	provMap := buildProviderMap(compute, opts.Providers)
	tel := DiscoverCapabilities(ctx, opts.DataDir, compute, provMap, nil, 0)

	client, err := buildHTTPClient(opts.CACertPath, opts.ClientCertPath, opts.ClientKeyPath, opts.TLSServerName, 20*time.Second)
	if err != nil {
		return Credentials{}, err
	}

	reqBody := nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: opts.EnrollmentToken,
		NodeName:        opts.NodeName,
		Role:            opts.Role,
		Capabilities: map[string]string{
			"os":  tel.OS,
			"cpu": fmt.Sprintf("%d", tel.CPUCores),
			"ram": fmt.Sprintf("%d", tel.TotalRAMMB),
		},
		Telemetry: tel,
	}
	payload, _ := json.Marshal(reqBody)
	url := strings.TrimRight(opts.ControlPlaneURL, "/") + "/api/v1/node/v1/register"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Credentials{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(nodeproto.HeaderProtocolVersion, nodeproto.ProtocolVersion)

	resp, err := client.Do(httpReq)
	if err != nil {
		return Credentials{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return Credentials{}, fmt.Errorf("enroll HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var regResp nodeproto.RegisterResponse
	if err := json.Unmarshal(raw, &regResp); err != nil {
		return Credentials{}, fmt.Errorf("decode register response: %w", err)
	}

	creds := Credentials{
		NodeID:          regResp.NodeID,
		NodeName:        regResp.NodeName,
		Role:            regResp.Role,
		NodeToken:       regResp.NodeToken,
		ControlPlaneURL: strings.TrimRight(opts.ControlPlaneURL, "/"),
		TokenExpiresAt:  regResp.TokenExpiresAt,
		CACertPath:      opts.CACertPath,
		ClientCertPath:  opts.ClientCertPath,
		ClientKeyPath:   opts.ClientKeyPath,
		TLSServerName:   opts.TLSServerName,
	}
	if opts.CredsPath != "" {
		if err := SaveCredentials(opts.CredsPath, creds); err != nil {
			return Credentials{}, err
		}
	}
	return creds, nil
}

// Config configures a pull-based HAISE Node Runner daemon.
type Config struct {
	Creds             Credentials
	CredsPath         string
	DataDir           string
	MaxWorkers        int
	HeartbeatInterval time.Duration
	PollInterval      time.Duration
	UploadChunkSize   int
	Providers         []provider.IntelligenceProvider
	Compute           provider.ComputeProvider
	SystemResources   controlplane.SystemResourcesProvider
}

// Runner connects outward to the HAISE control plane over TLS/mTLS, enforces local resource governance
// & sandbox execution, streams heartbeats, pulls assignments, and uploads verified patch artifacts.
type Runner struct {
	cfg      Config
	compute  provider.ComputeProvider
	provs    map[string]provider.IntelligenceProvider
	gov      *controlplane.ResourceGovernor
	pool     *controlplane.WorkerPool
	client   *http.Client
	redactor *redact.Redactor

	mu         sync.RWMutex
	creds      Credentials
	nodeStatus string
	policyCap  int
	active     map[string]context.CancelFunc
	pollWakeCh chan struct{}
}

func buildProviderMap(compute provider.ComputeProvider, extra []provider.IntelligenceProvider) map[string]provider.IntelligenceProvider {
	provs := map[string]provider.IntelligenceProvider{
		"mock": provider.NewMockIntelligenceProvider(),
	}
	for _, id := range []string{"cli-codex", "cli-antigravity", "cli-copilot"} {
		if prof, ok := provider.KnownCLIProfiles[id]; ok {
			provs[id] = provider.NewCLIIntelligenceProvider(prof, compute)
		}
	}
	for _, p := range extra {
		if p != nil {
			provs[p.ID()] = p
		}
	}
	return provs
}

// New builds a HAISE Node Runner daemon from cfg.
func New(cfg Config) (*Runner, error) {
	if cfg.Creds.NodeID == "" || cfg.Creds.NodeToken == "" || cfg.Creds.ControlPlaneURL == "" {
		return nil, errors.New("runner credentials (node_id, node_token, control_plane_url) are required")
	}
	if cfg.DataDir == "" {
		cfg.DataDir = filepath.Join(os.TempDir(), "haise-runner-"+cfg.Creds.NodeID)
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "workspaces"), 0o700); err != nil {
		return nil, err
	}
	maxW := cfg.MaxWorkers
	if maxW <= 0 {
		maxW = 2
	}
	if maxW > 4 {
		maxW = 4
	}
	hbInt := cfg.HeartbeatInterval
	if hbInt <= 0 {
		hbInt = time.Duration(nodeproto.DefaultHeartbeatSec) * time.Second
	}
	pollInt := cfg.PollInterval
	if pollInt <= 0 {
		pollInt = 150 * time.Millisecond
	}
	chunkSz := cfg.UploadChunkSize
	if chunkSz <= 0 {
		chunkSz = 256 * 1024
	}
	cfg.MaxWorkers = maxW
	cfg.HeartbeatInterval = hbInt
	cfg.PollInterval = pollInt
	cfg.UploadChunkSize = chunkSz

	comp := cfg.Compute
	if comp == nil {
		comp = provider.NewLocalComputeProvider(cfg.Creds.NodeID, cfg.DataDir)
	}
	provs := buildProviderMap(comp, cfg.Providers)
	sysRes := cfg.SystemResources
	if sysRes == nil {
		sysRes = controlplane.NewLinuxSystemResourcesProvider(cfg.DataDir)
	}
	gov := controlplane.NewResourceGovernor(controlplane.GovernorConfig{
		RequestedConcurrency: maxW,
		Sys:                  sysRes,
		UnknownQuotaProviders: map[string]bool{
			"cli-codex":       true,
			"cli-antigravity": true,
			"cli-copilot":     true,
		},
	})
	client, err := buildHTTPClient(cfg.Creds.CACertPath, cfg.Creds.ClientCertPath, cfg.Creds.ClientKeyPath, cfg.Creds.TLSServerName, 30*time.Second)
	if err != nil {
		return nil, err
	}

	return &Runner{
		cfg:        cfg,
		compute:    comp,
		provs:      provs,
		gov:        gov,
		pool:       controlplane.NewWorkerPool(cfg.Creds.NodeID),
		client:     client,
		redactor:   redact.New(cfg.Creds.NodeToken),
		creds:      cfg.Creds,
		nodeStatus: string(domain.NodeStatusOnline),
		policyCap:  maxW,
		active:     make(map[string]context.CancelFunc),
		pollWakeCh: make(chan struct{}, 8),
	}, nil
}

// Run starts the heartbeat and work-pull loops until ctx is cancelled, waiting cleanly for in-flight workers.
func (r *Runner) Run(ctx context.Context) error {
	// Immediate initial heartbeat so telemetry and online state are live before first poll.
	_ = r.sendHeartbeat(ctx)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		r.heartbeatLoop(ctx)
	}()

	go func() {
		defer wg.Done()
		r.pollLoop(ctx)
	}()

	<-ctx.Done()
	r.cancelAllActive()
	wg.Wait()
	return nil
}

func (r *Runner) signalPoll() {
	select {
	case r.pollWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) cancelAllActive() {
	r.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(r.active))
	for _, c := range r.active {
		cancels = append(cancels, c)
	}
	r.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (r *Runner) cancelAssignments(ids []string) {
	if len(ids) == 0 {
		return
	}
	r.mu.Lock()
	for _, id := range ids {
		if fn, ok := r.active[id]; ok {
			fn()
		}
	}
	r.mu.Unlock()
}

func (r *Runner) getCreds() Credentials {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.creds
}

func (r *Runner) doNodeJSON(ctx context.Context, method, pathStr string, reqBody any, out any) (int, error) {
	creds := r.getCreds()
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, creds.ControlPlaneURL+pathStr, bodyReader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+creds.NodeToken)
	req.Header.Set(nodeproto.HeaderNodeID, creds.NodeID)
	req.Header.Set(nodeproto.HeaderProtocolVersion, nodeproto.ProtocolVersion)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, r.redactor.Redact(strings.TrimSpace(string(raw))))
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (r *Runner) currentFreeSlots() int {
	r.mu.RLock()
	status := r.nodeStatus
	polCap := r.policyCap
	activeLen := len(r.active)
	r.mu.RUnlock()

	if status == string(domain.NodeStatusDraining) || status == string(domain.NodeStatusQuarantined) || status == string(domain.NodeStatusRevoked) {
		return 0
	}
	effectiveCap := r.cfg.MaxWorkers
	if polCap >= 0 && polCap < effectiveCap {
		effectiveCap = polCap
	}
	if effectiveCap > 4 {
		effectiveCap = 4
	}
	free := effectiveCap - activeLen
	if free < 0 {
		return 0
	}
	return free
}

func (r *Runner) capabilitiesReport(ctx context.Context) *domain.NodeCapabilityReport {
	r.mu.RLock()
	activeLen := len(r.active)
	r.mu.RUnlock()
	return DiscoverCapabilities(ctx, r.cfg.DataDir, r.compute, r.provs, r.gov, activeLen)
}

func (r *Runner) sendHeartbeat(ctx context.Context) error {
	creds := r.getCreds()
	tel := r.capabilitiesReport(ctx)
	req := nodeproto.HeartbeatRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          creds.NodeID,
		Status:          string(domain.NodeStatusOnline),
		Capabilities: map[string]string{
			"os":      tel.OS,
			"cpu":     fmt.Sprintf("%d", tel.CPUCores),
			"ram_mb":  fmt.Sprintf("%d", tel.TotalRAMMB),
			"sandbox": tel.PrimarySandbox,
		},
		Telemetry: tel,
	}
	var resp nodeproto.HeartbeatResponse
	code, err := r.doNodeJSON(ctx, http.MethodPost, "/api/v1/node/v1/heartbeat", req, &resp)
	if err != nil {
		if code == http.StatusForbidden {
			r.mu.Lock()
			r.nodeStatus = string(domain.NodeStatusRevoked)
			r.mu.Unlock()
			r.cancelAllActive()
		}
		return err
	}
	r.mu.Lock()
	if resp.Status != "" {
		r.nodeStatus = resp.Status
	}
	if resp.AuthorizedPolicy != nil {
		if !resp.AuthorizedPolicy.Enabled {
			r.policyCap = 0
		} else {
			p := *resp.AuthorizedPolicy
			p.Normalize()
			r.policyCap = p.MaxWorkers
		}
	}
	r.mu.Unlock()

	if len(resp.CancelAssignmentIDs) > 0 {
		r.cancelAssignments(resp.CancelAssignmentIDs)
	}
	return nil
}

func (r *Runner) heartbeatLoop(ctx context.Context) {
	backoff := 500 * time.Millisecond
	ticker := time.NewTicker(r.cfg.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := r.sendHeartbeat(ctx); err != nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 5*time.Second {
					backoff *= 2
					if backoff > 5*time.Second {
						backoff = 5 * time.Second
					}
				}
			} else {
				backoff = 500 * time.Millisecond
			}
		}
	}
}

func (r *Runner) pollLoop(ctx context.Context) {
	var workersWg sync.WaitGroup
	defer workersWg.Wait()

	ticker := time.NewTicker(r.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.pollWakeCh:
		case <-ticker.C:
		}

		free := r.currentFreeSlots()
		if free <= 0 {
			continue
		}

		creds := r.getCreds()
		reqID := "poll-" + uuid.NewString()[:8]
		pollReq := nodeproto.PollWorkRequest{
			ProtocolVersion:    nodeproto.ProtocolVersion,
			NodeID:             creds.NodeID,
			RequestID:          reqID,
			FreeSlots:          free,
			SupportedWorkloads: []string{"cpu", "io"},
			Telemetry:          r.capabilitiesReport(ctx),
		}
		var pollResp nodeproto.PollWorkResponse
		_, err := r.doNodeJSON(ctx, http.MethodPost, "/api/v1/node/v1/poll", pollReq, &pollResp)
		if err != nil {
			continue
		}
		if !pollResp.WorkAvailable || pollResp.Assignment == nil {
			continue
		}

		work := *pollResp.Assignment
		asgCtx, asgCancel := context.WithCancel(ctx)
		r.mu.Lock()
		r.active[work.AssignmentID] = asgCancel
		r.mu.Unlock()

		workersWg.Add(1)
		go func(w nodeproto.WorkAssignment, runCtx context.Context, cancelFn context.CancelFunc) {
			defer workersWg.Done()
			defer cancelFn()
			defer func() {
				r.mu.Lock()
				delete(r.active, w.AssignmentID)
				r.mu.Unlock()
				r.signalPoll()
			}()
			r.executeAssignment(runCtx, w)
		}(work, asgCtx, asgCancel)
	}
}

func (r *Runner) executeAssignment(ctx context.Context, w nodeproto.WorkAssignment) {
	childStub := domain.ChildTask{
		ID:                   w.ChildTaskID,
		ParentTaskID:         w.ParentTaskID,
		PlanTaskID:           w.PlanTaskID,
		Title:                w.Title,
		ProviderID:           w.ProviderID,
		AccountID:            w.AccountID,
		ResourceRequest:      w.ResourceRequest,
		ExecutionPermissions: w.ExecutionPermissions,
		AuthorizedScope:      w.AuthorizedScope,
	}
	role := controlplane.DetermineWorkerRole(childStub)
	slotID, assignedRole, acquired := r.pool.AcquireSlot(childStub, role, w.WorkspaceID, "")
	if !acquired {
		r.reportFailed(ctx, w, "local worker pool busy; releasing assignment", "")
		return
	}
	defer r.pool.ReleaseSlot(slotID)

	res, dec := r.gov.TryAdmit(ctx, controlplane.AdmissionRequest{
		Child:    childStub,
		WorkerID: slotID,
	})
	if !dec.Admitted {
		r.reportFailed(ctx, w, fmt.Sprintf("local resource admission rejected (%s): %s", dec.ReasonCode, dec.ReasonDetail), "")
		return
	}
	var obsMem uint64
	defer func() {
		r.gov.Release(res.ID, w.PlanTaskID, obsMem)
	}()

	// Start periodic lease renewal loop while executing assignment.
	renewCtx, renewCancel := context.WithCancel(ctx)
	defer renewCancel()
	asgRunCtx, asgRunCancel := context.WithCancel(ctx)
	defer asgRunCancel()

	go r.leaseRenewLoop(renewCtx, w, asgRunCancel)

	// Setup isolated temporary directory for bundle download & workspace checkout.
	asgRoot := filepath.Join(r.cfg.DataDir, "workspaces", "remote-"+w.AssignmentID)
	_ = os.RemoveAll(asgRoot)
	if err := os.MkdirAll(asgRoot, 0o700); err != nil {
		r.reportFailed(ctx, w, err.Error(), "")
		return
	}
	defer func() { _ = os.RemoveAll(asgRoot) }()

	bundlePath := filepath.Join(asgRoot, "source.bundle")
	if err := r.downloadAndVerifySourceBundle(asgRunCtx, w, bundlePath); err != nil {
		r.reportFailed(asgRunCtx, w, fmt.Sprintf("source bundle download/verify failed: %v", err), "")
		return
	}

	wsPath := filepath.Join(asgRoot, "work")
	if err := unpackSourceBundle(asgRunCtx, bundlePath, wsPath, w.DependencyCandidateHash); err != nil {
		r.reportFailed(asgRunCtx, w, fmt.Sprintf("unpack source bundle failed: %v", err), "")
		return
	}
	r.pool.UpdateSlotWorkspace(slotID, w.WorkspaceID, wsPath, w.AttemptNumber)

	_ = r.sendProgressEvent(asgRunCtx, w.AssignmentID, w.LeaseToken, "started", "workspace unpacked cleanly", provider.ReadSelfRSSBytes())

	prov, ok := r.provs[w.ProviderID]
	if !ok {
		r.reportFailed(asgRunCtx, w, fmt.Sprintf("unknown provider %q on runner", w.ProviderID), "")
		return
	}

	ctxPayload, _ := json.Marshal(map[string]any{
		"parent_task_id":            w.ParentTaskID,
		"child_task_id":             w.ChildTaskID,
		"plan_task_id":              w.PlanTaskID,
		"worker_role":               assignedRole,
		"authorized_scope":          w.AuthorizedScope,
		"dependency_candidate_base": w.DependencyCandidateHash,
		"dependency_lineage":        w.DependencyLineage,
		"approved_plan_hash":        w.PlanHash,
	})

	budget := w.BudgetSeconds
	if budget <= 0 {
		budget = 300
	}
	turnCtx, turnCancel := context.WithTimeout(asgRunCtx, time.Duration(budget)*time.Second)
	defer turnCancel()

	turnStart := time.Now()
	memBefore := controlplane.SampleProcessTreeRSSBytes(os.Getpid())
	turnOut, turnErr := prov.ExecuteTurn(turnCtx, provider.TurnInput{
		TaskID:                w.ParentTaskID,
		ChildTaskID:           w.ChildTaskID,
		PlanTaskID:            w.PlanTaskID,
		AgentRole:             string(slotID),
		WorkerRole:            string(assignedRole),
		Phase:                 "worker_execution",
		ReadOnly:              w.ExecutionPermissions.ReadOnly,
		RequireContainment:    w.ExecutionPermissions.RequireContainment,
		SessionID:             fmt.Sprintf("%s-remote-%s-att%d", w.ParentTaskID, w.ChildTaskID, w.AttemptNumber),
		AccountID:             w.AccountID,
		NodeID:                r.getCreds().NodeID,
		Title:                 w.Title,
		Description:           w.Description,
		SpecPayload:           w.SpecPayload,
		StructuredContextJSON: string(ctxPayload),
		WorkspacePath:         wsPath,
		BaselineSHA:           w.BaselineCommit,
		CandidateBaseSHA:      w.DependencyCandidateHash,
		AuthorizedScope:       w.AuthorizedScope,
		ReworkFeedback:        w.ReworkFeedback,
		Round:                 w.AttemptNumber,
	})
	turnDurMs := time.Since(turnStart).Milliseconds()
	memAfter := controlplane.SampleProcessTreeRSSBytes(os.Getpid())
	obsMem = memAfter
	if memBefore > obsMem {
		obsMem = memBefore
	}

	if asgRunCtx.Err() != nil {
		// Parent context or server lease cancellation stopped execution.
		r.reportFailed(context.Background(), w, "assignment cancelled or timed out during execution", "")
		return
	}
	if turnErr != nil {
		r.reportFailed(asgRunCtx, w, r.redactor.Redact(turnErr.Error()), "")
		return
	}
	if turnOut != nil && !turnOut.ClaimedComplete {
		r.reportFailed(asgRunCtx, w, "worker turn did not claim completion", "")
		return
	}

	var execBackend string
	var aggEnforced bool
	var verifOp string
	if statuses := r.compute.SandboxStatus(asgRunCtx); len(statuses) > 0 {
		for _, st := range statuses {
			if st.Available {
				execBackend = string(st.Kind)
				aggEnforced = st.AggregateLimitsEnforced
				break
			}
		}
	}
	if execBackend == "" {
		execBackend = string(execsec.BackendUnavailable)
	}

	if strings.TrimSpace(w.VerifyCommand) != "" {
		op, opArgs, parseErr := execsec.ParseLegacyVerificationCommand(w.VerifyCommand)
		if parseErr != nil {
			r.reportFailed(asgRunCtx, w, r.redactor.Redact(parseErr.Error()), execBackend)
			return
		}
		verifOp = string(op)
		sbxRes, runErr := r.compute.RunSandboxed(asgRunCtx, execsec.ExecutionRequest{
			Version:                execsec.ContractVersion,
			OperationID:            op,
			Args:                   opArgs,
			WorkDir:                wsPath,
			WorkspaceRoot:          wsPath,
			TrustClass:             execsec.TrustUntrustedRepo,
			NetworkPolicy:          execsec.NetworkNone,
			ReadOnlyWorkspace:      true,
			RequireAggregateLimits: w.ExecutionPermissions.RequireAggregateLimits,
			Timeout:                time.Duration(budget) * time.Second,
			AllowNonZero:           true,
		})
		if sbxRes != nil && sbxRes.Backend != "" {
			execBackend = string(sbxRes.Backend)
			aggEnforced = sbxRes.AggregateLimitsEnforced
		}
		if runErr != nil || (sbxRes != nil && (sbxRes.Blocked || sbxRes.ExitCode != 0)) {
			errMsg := "child verification command failed"
			if runErr != nil {
				errMsg = runErr.Error()
			} else if sbxRes != nil {
				errMsg = fmt.Sprintf("verification exited with %d: %s", sbxRes.ExitCode, strings.TrimSpace(sbxRes.Stderr))
			}
			r.reportFailed(asgRunCtx, w, r.redactor.Redact(errMsg), execBackend)
			return
		}
	} else if w.ExecutionPermissions.RequireAggregateLimits && !aggEnforced {
		r.reportFailed(asgRunCtx, w, execsec.ErrAggregateLimitsRequired.Error(), execBackend)
		return
	}

	// Extract verified clean unified diff safely without leaving wsPath.
	patchBytes, changedFiles, err := extractLocalDiff(asgRunCtx, wsPath, w.DependencyCandidateHash, w.AuthorizedScope, w.ExecutionPermissions.ReadOnly)
	if err != nil {
		r.reportFailed(asgRunCtx, w, fmt.Sprintf("extract diff failed: %v", err), execBackend)
		return
	}
	maxArt := w.MaxArtifactBytes
	if maxArt <= 0 {
		maxArt = nodeproto.DefaultMaxArtifactBytes
	}
	if int64(len(patchBytes)) > maxArt {
		r.reportFailed(asgRunCtx, w, fmt.Sprintf("patch artifact size %d exceeds max %d", len(patchBytes), maxArt), execBackend)
		return
	}
	sum := sha256.Sum256(patchBytes)
	artHash := hex.EncodeToString(sum[:])

	if err := r.uploadArtifactChunked(asgRunCtx, w.AssignmentID, w.LeaseToken, artHash, "patch", patchBytes); err != nil {
		r.reportFailed(asgRunCtx, w, fmt.Sprintf("upload artifact failed: %v", err), execBackend)
		return
	}

	creds := r.getCreds()
	manifest := &domain.ArtifactManifest{
		Version:                 nodeproto.ArtifactManifestVersion,
		ProducingNodeID:         creds.NodeID,
		ParentTaskID:            w.ParentTaskID,
		ChildTaskID:             w.ChildTaskID,
		AssignmentID:            w.AssignmentID,
		AttemptNumber:           w.AttemptNumber,
		LeaseToken:              w.LeaseToken,
		PlanHash:                w.PlanHash,
		BaselineCommit:          w.BaselineCommit,
		DependencyCandidateHash: w.DependencyCandidateHash,
		DependencyLineage:       w.DependencyLineage,
		ExecutionBackend:        execBackend,
		VerificationOp:          verifOp,
		AggregateLimitsEnforced: aggEnforced,
		ArtifactFormat:          "patch",
		ArtifactHash:            artHash,
		DiffHash:                artHash,
		ArtifactBytes:           int64(len(patchBytes)),
		ChangedFiles:            changedFiles,
		ExecutionDurationMs:     turnDurMs,
		ObservedMemBytes:        obsMem,
		CreatedAt:               time.Now().UTC(),
	}

	contract := domain.WorkerResultContract{
		Version:                 domain.WorkerResultContractVersion,
		ParentTaskID:            w.ParentTaskID,
		ChildTaskID:             w.ChildTaskID,
		PlanTaskID:              w.PlanTaskID,
		AttemptID:               "att-" + w.AssignmentID,
		AttemptNumber:           w.AttemptNumber,
		WorkerID:                domain.AgentRole("remote-" + creds.NodeID),
		WorkerRole:              assignedRole,
		ProviderID:              w.ProviderID,
		AccountID:               w.AccountID,
		WorkspaceID:             w.WorkspaceID,
		OriginalBaseline:        w.BaselineCommit,
		DependencyCandidateBase: w.DependencyCandidateHash,
		DependencyLineage:       w.DependencyLineage,
		ApprovedPlanHash:        w.PlanHash,
		LeaseToken:              w.LeaseToken,
		ChangedFiles:            changedFiles,
		DiffHash:                artHash,
		ArtifactHash:            artHash,
		ExecutionBackend:        execBackend,
		ObservedMemBytes:        obsMem,
		DurationMs:              turnDurMs,
		ClaimedComplete:         true,
		CompletedAt:             time.Now().UTC(),
	}
	resBytes, _ := json.Marshal(contract)

	submitReq := nodeproto.AssignmentResultRequest{
		ProtocolVersion:         nodeproto.ProtocolVersion,
		NodeID:                  creds.NodeID,
		LeaseToken:              w.LeaseToken,
		AttemptNumber:           w.AttemptNumber,
		PlanHash:                w.PlanHash,
		BaselineCommit:          w.BaselineCommit,
		DependencyCandidateHash: w.DependencyCandidateHash,
		Status:                  "SUCCEEDED",
		ExecutionBackend:        execBackend,
		AggregateLimitsEnforced: aggEnforced,
		Manifest:                manifest,
		ResultJSON:              string(resBytes),
		ChangedFiles:            changedFiles,
		ArtifactHash:            artHash,
		DiffHash:                artHash,
		ArtifactBytes:           int64(len(patchBytes)),
		ObservedMemBytes:        obsMem,
		DurationMs:              turnDurMs,
	}
	var submitResp nodeproto.AssignmentResultResponse
	_, _ = r.doNodeJSON(asgRunCtx, http.MethodPost, fmt.Sprintf("/api/v1/node/v1/assignments/%s/result", w.AssignmentID), submitReq, &submitResp)
}

func (r *Runner) reportFailed(ctx context.Context, w nodeproto.WorkAssignment, errMsg, backend string) {
	creds := r.getCreds()
	req := nodeproto.AssignmentResultRequest{
		ProtocolVersion:         nodeproto.ProtocolVersion,
		NodeID:                  creds.NodeID,
		LeaseToken:              w.LeaseToken,
		AttemptNumber:           w.AttemptNumber,
		PlanHash:                w.PlanHash,
		BaselineCommit:          w.BaselineCommit,
		DependencyCandidateHash: w.DependencyCandidateHash,
		Status:                  "FAILED",
		ExecutionBackend:        backend,
		ErrorMessage:            errMsg,
	}
	shortCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = r.doNodeJSON(shortCtx, http.MethodPost, fmt.Sprintf("/api/v1/node/v1/assignments/%s/result", w.AssignmentID), req, nil)
}

func (r *Runner) leaseRenewLoop(ctx context.Context, w nodeproto.WorkAssignment, cancelAsg context.CancelFunc) {
	ttl := time.Until(w.LeaseExpiresAt)
	if ttl < 900*time.Millisecond {
		ttl = 3 * time.Second
	}
	interval := ttl / 3
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	if interval > 10*time.Second {
		interval = 10 * time.Second
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			creds := r.getCreds()
			req := nodeproto.RenewLeaseRequest{
				ProtocolVersion: nodeproto.ProtocolVersion,
				NodeID:          creds.NodeID,
				LeaseToken:      w.LeaseToken,
			}
			var resp nodeproto.RenewLeaseResponse
			code, err := r.doNodeJSON(ctx, http.MethodPost, fmt.Sprintf("/api/v1/node/v1/assignments/%s/lease/renew", w.AssignmentID), req, &resp)
			if err != nil {
				if code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusConflict || code == http.StatusNotFound {
					cancelAsg()
					return
				}
				continue
			}
			if resp.CancelRequested {
				cancelAsg()
				return
			}
		}
	}
}

func (r *Runner) sendProgressEvent(ctx context.Context, asgID string, leaseTok int64, step, msg string, obsMem uint64) error {
	creds := r.getCreds()
	req := nodeproto.ProgressEventRequest{
		ProtocolVersion:  nodeproto.ProtocolVersion,
		NodeID:           creds.NodeID,
		LeaseToken:       leaseTok,
		Step:             step,
		Message:          msg,
		ObservedMemBytes: obsMem,
	}
	_, err := r.doNodeJSON(ctx, http.MethodPost, fmt.Sprintf("/api/v1/node/v1/assignments/%s/events", asgID), req, nil)
	return err
}

func (r *Runner) downloadAndVerifySourceBundle(ctx context.Context, w nodeproto.WorkAssignment, bundlePath string) error {
	creds := r.getCreds()
	url := fmt.Sprintf("%s/api/v1/node/v1/assignments/%s/source", creds.ControlPlaneURL, w.AssignmentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+creds.NodeToken)
	req.Header.Set(nodeproto.HeaderNodeID, creds.NodeID)
	req.Header.Set(nodeproto.HeaderProtocolVersion, nodeproto.ProtocolVersion)
	req.Header.Set(nodeproto.HeaderArtifactLeaseToken, strconv.FormatInt(w.LeaseToken, 10))

	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("download bundle HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	out, err := os.OpenFile(bundlePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	mw := io.MultiWriter(out, h)
	n, copyErr := io.Copy(mw, io.LimitReader(resp.Body, nodeproto.DefaultMaxSourceBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n > nodeproto.DefaultMaxSourceBytes {
		return nodeproto.ErrArtifactTooLarge
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if w.SourceBundleHash != "" && actual != w.SourceBundleHash {
		return fmt.Errorf("source bundle SHA-256 mismatch (got=%s want=%s)", actual, w.SourceBundleHash)
	}
	return nil
}

func unpackSourceBundle(ctx context.Context, bundlePath, wsPath, targetSHA string) error {
	_ = os.RemoveAll(wsPath)
	if err := os.MkdirAll(wsPath, 0o700); err != nil {
		return err
	}
	if out, err := provider.NewHardenedGitCmd(ctx, wsPath, "init", "--quiet").CombinedOutput(); err != nil {
		return fmt.Errorf("git init: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := provider.NewHardenedGitCmd(ctx, wsPath, "bundle", "unbundle", bundlePath).CombinedOutput(); err != nil {
		return fmt.Errorf("git bundle unbundle: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if out, err := provider.NewHardenedGitCmd(ctx, wsPath, "checkout", "--detach", "--quiet", targetSHA).CombinedOutput(); err != nil {
		return fmt.Errorf("git checkout %s: %v (%s)", targetSHA, err, strings.TrimSpace(string(out)))
	}
	_ = provider.NewHardenedGitCmd(ctx, wsPath, "config", "user.name", "HAISE Runner").Run()
	_ = provider.NewHardenedGitCmd(ctx, wsPath, "config", "user.email", "haise-runner@local").Run()
	return nil
}

func extractLocalDiff(ctx context.Context, wsPath, baseSHA string, scope []string, readOnly bool) ([]byte, []string, error) {
	var symlinkErr error
	_ = filepath.WalkDir(wsPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, lErr := os.Lstat(p)
		if lErr == nil && info.Mode()&os.ModeSymlink != 0 {
			symlinkErr = fmt.Errorf("forbidden symlink created in workspace: %s", p)
			return filepath.SkipAll
		}
		return nil
	})
	if symlinkErr != nil {
		return nil, nil, symlinkErr
	}

	_ = provider.NewHardenedGitCmd(ctx, wsPath, "add", "-N", ".").Run()
	statusOut, err := provider.NewHardenedGitCmd(ctx, wsPath, "status", "--porcelain", "-z").CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("git status: %v", err)
	}

	changedSet := make(map[string]bool)
	tokens := strings.Split(string(statusOut), "\x00")
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 {
			continue
		}
		xy := tok[:2]
		rel := tok[3:]
		if (xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C') && i+1 < len(tokens) {
			i++
		}
		clean := filepath.ToSlash(path.Clean(strings.TrimSpace(rel)))
		if clean == "" || clean == "." {
			continue
		}
		if strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/.git/") || clean == ".git" {
			return nil, nil, fmt.Errorf("unsafe changed path %q", rel)
		}
		changedSet[clean] = true
	}
	var changed []string
	for f := range changedSet {
		changed = append(changed, f)
	}
	sort.Strings(changed)
	if readOnly && len(changed) > 0 {
		return nil, nil, fmt.Errorf("read-only child modified files %v", changed)
	}

	targetRef := baseSHA
	if targetRef == "" {
		targetRef = "HEAD"
	}
	patchBytes, err := provider.NewHardenedGitCmd(ctx, wsPath, "diff", "--binary", targetRef).CombinedOutput()
	if err != nil {
		return nil, nil, fmt.Errorf("git diff: %v", err)
	}
	return patchBytes, changed, nil
}

func (r *Runner) uploadArtifactChunked(ctx context.Context, asgID string, leaseTok int64, sha256Hex, format string, data []byte) error {
	chunkSize := r.cfg.UploadChunkSize
	if chunkSize <= 0 {
		chunkSize = 256 * 1024
	}
	total := len(data)
	creds := r.getCreds()
	url := fmt.Sprintf("%s/api/v1/node/v1/assignments/%s/artifact", creds.ControlPlaneURL, asgID)

	if total == 0 {
		return r.putChunk(ctx, url, creds, leaseTok, 0, true, sha256Hex, format, nil)
	}
	for off := 0; off < total; off += chunkSize {
		end := off + chunkSize
		if end > total {
			end = total
		}
		isFinal := end == total
		if err := r.putChunk(ctx, url, creds, leaseTok, int64(off), isFinal, sha256Hex, format, data[off:end]); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) putChunk(ctx context.Context, url string, creds Credentials, leaseTok, offset int64, final bool, sha256Hex, format string, chunk []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(chunk))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+creds.NodeToken)
	req.Header.Set(nodeproto.HeaderNodeID, creds.NodeID)
	req.Header.Set(nodeproto.HeaderProtocolVersion, nodeproto.ProtocolVersion)
	req.Header.Set(nodeproto.HeaderArtifactLeaseToken, strconv.FormatInt(leaseTok, 10))
	req.Header.Set(nodeproto.HeaderArtifactOffset, strconv.FormatInt(offset, 10))
	if final {
		req.Header.Set(nodeproto.HeaderArtifactFinal, "true")
		req.Header.Set(nodeproto.HeaderArtifactSHA256, sha256Hex)
	} else {
		req.Header.Set(nodeproto.HeaderArtifactFinal, "false")
	}
	req.Header.Set(nodeproto.HeaderArtifactFormat, format)
	req.ContentLength = int64(len(chunk))

	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("artifact chunk HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
}
