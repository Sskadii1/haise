package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

func setupAPIServer(t *testing.T, authToken string) (*Server, *controlplane.Engine, string) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.OpenSQLite(filepath.Join(dataDir, "haise.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	compute := provider.NewLocalComputeProvider("node-api-test", dataDir)
	mockProv := provider.NewMockIntelligenceProvider()
	eng, err := controlplane.NewEngine(controlplane.Config{
		DataDir:      dataDir,
		NodeID:       "node-api-test",
		MaxWorkers:   1,
		PollInterval: 30 * time.Millisecond,
	}, st, compute, []provider.IntelligenceProvider{mockProv})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		eng.Stop()
	})
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}

	repoDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# demo\n"), 0o644)
	for _, c := range [][]string{
		{"git", "-C", repoDir, "init", "-b", "main"},
		{"git", "-C", repoDir, "config", "user.name", "Test"},
		{"git", "-C", repoDir, "config", "user.email", "test@example.com"},
		{"git", "-C", repoDir, "add", "."},
		{"git", "-C", repoDir, "commit", "-m", "init"},
	} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v (%s)", c, err, string(out))
		}
	}

	return NewServer(eng, authToken), eng, repoDir
}

func TestAPIAuthAndDashboardServing(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "top-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Dashboard HTML must load cleanly at /.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /, got %d", resp.StatusCode)
	}

	// API without bearer token must return 401.
	resp, err = http.Get(ts.URL + "/api/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// API with valid bearer token succeeds.
	req, _ := http.NewRequest("GET", ts.URL+"/api/v1/health", nil)
	req.Header.Set("Authorization", "Bearer top-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with token, got %d", resp.StatusCode)
	}
}

func authedDo(method, url, token string, body []byte) (*http.Response, error) {
	var r *bytes.Reader
	if body != nil {
		r = bytes.NewReader(body)
	} else {
		r = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return http.DefaultClient.Do(req)
}

func TestSSEReconnectReplayAndTaskWorkflow(t *testing.T) {
	const token = "workflow-secret"
	srv, _, repoDir := setupAPIServer(t, token)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Create project via API.
	projBody, _ := json.Marshal(domain.Project{
		Name:            "api-demo",
		RepoPath:        repoDir,
		DefaultBranch:   "main",
		RequireApproval: true,
	})
	resp, err := authedDo("POST", ts.URL+"/api/v1/projects", token, projBody)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project failed: resp=%v err=%v", resp, err)
	}
	var proj domain.Project
	_ = json.NewDecoder(resp.Body).Decode(&proj)
	_ = resp.Body.Close()

	// Submit task via API.
	taskBody, _ := json.Marshal(submitTaskReq{
		ProjectID:       proj.ID,
		Title:           "Create file via API",
		ProviderID:      "mock",
		RequireApproval: true,
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks", token, taskBody)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit task failed: resp=%v err=%v", resp, err)
	}
	var task domain.Task
	_ = json.NewDecoder(resp.Body).Decode(&task)
	_ = resp.Body.Close()

	// Wait for AWAITING_APPROVAL.
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		r, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+task.ID, token, nil)
		if err == nil {
			var detail struct {
				Task domain.Task `json:"task"`
			}
			_ = json.NewDecoder(r.Body).Decode(&detail)
			_ = r.Body.Close()
			if detail.Task.State == domain.StateAwaitingApproval {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}

	// Approve task via API.
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks/"+task.ID+"/approve", token, []byte(`{"actor":"test","reason":"ok"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Test SSE Last-Event-ID replay starting after event 1.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, "GET", ts.URL+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", "1")
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	sc := bufio.NewScanner(sseResp.Body)
	var seenIDs []string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "id: ") {
			idStr := strings.TrimPrefix(line, "id: ")
			if idStr == "1" {
				t.Fatalf("did not expect already-seen event id: 1 to be replayed")
			}
			seenIDs = append(seenIDs, idStr)
			if len(seenIDs) >= 2 {
				break
			}
		}
	}
	if len(seenIDs) < 2 {
		t.Fatalf("expected replayed SSE events after Last-Event-ID: 1, got %v", seenIDs)
	}
}

func TestAPIDebateEndpointAndBoundApprovalMismatch(t *testing.T) {
	const token = "debate-secret"
	srv, _, repoDir := setupAPIServer(t, token)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Add README check and create project.
	projBody, _ := json.Marshal(domain.Project{
		Name:            "p2-api-demo",
		RepoPath:        repoDir,
		DefaultBranch:   "main",
		VerifyCommand:   "test -f note.txt",
		RequireApproval: true,
	})
	resp, err := authedDo("POST", ts.URL+"/api/v1/projects", token, projBody)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project failed: resp=%v err=%v", resp, err)
	}
	var proj domain.Project
	_ = json.NewDecoder(resp.Body).Decode(&proj)
	_ = resp.Body.Close()

	spec := `{"summary":"Create note.txt","files":[{"path":"note.txt","content":"hello p2\n"}]}`
	taskBody, _ := json.Marshal(submitTaskReq{
		ProjectID:          proj.ID,
		Title:              "Dual-sublead note",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        spec,
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks", token, taskBody)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit task failed: resp=%v err=%v", resp, err)
	}
	var submitted domain.Task
	_ = json.NewDecoder(resp.Body).Decode(&submitted)
	_ = resp.Body.Close()

	var current domain.Task
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		r, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+submitted.ID, token, nil)
		if err == nil {
			var detail struct {
				Task domain.Task `json:"task"`
			}
			_ = json.NewDecoder(r.Body).Decode(&detail)
			_ = r.Body.Close()
			current = detail.Task
			if current.State == domain.StateAwaitingApproval || domain.IsTerminal(current.State) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if current.State != domain.StateAwaitingApproval {
		t.Fatalf("expected AWAITING_APPROVAL, got %s (err=%s)", current.State, current.ErrorMessage)
	}

	// Verify GET /api/v1/tasks/{id}/debate returns structured rounds, plan, decision, and telemetry.
	debResp, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+submitted.ID+"/debate", token, nil)
	if err != nil || debResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debate failed: resp=%v err=%v", debResp, err)
	}
	var debOut struct {
		TaskID             string `json:"task_id"`
		Submissions        []any  `json:"submissions"`
		Rounds             []any  `json:"rounds"`
		PlanSHA256         string `json:"plan_sha256"`
		Validated          bool   `json:"validated"`
		ResolutionDecision struct {
			Accepted bool   `json:"accepted"`
			Outcome  string `json:"outcome"`
		} `json:"resolution_decision"`
		Telemetry struct {
			ObservableTokenUsage string `json:"observable_token_usage"`
		} `json:"telemetry"`
	}
	_ = json.NewDecoder(debResp.Body).Decode(&debOut)
	_ = debResp.Body.Close()
	if !debOut.Validated || !debOut.ResolutionDecision.Accepted || debOut.PlanSHA256 == "" || len(debOut.Submissions) < 2 || len(debOut.Rounds) < 1 {
		t.Fatalf("unexpected /debate output: %+v", debOut)
	}
	if debOut.Telemetry.ObservableTokenUsage != "UNKNOWN" {
		t.Fatalf("expected observable_token_usage=UNKNOWN, got %q", debOut.Telemetry.ObservableTokenUsage)
	}

	// Fetch exact evidence artifact hash.
	evResp, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+submitted.ID+"/evidence", token, nil)
	if err != nil || evResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /evidence failed: resp=%v err=%v", evResp, err)
	}
	var evList []domain.EvidenceRecord
	_ = json.NewDecoder(evResp.Body).Decode(&evList)
	_ = evResp.Body.Close()
	if len(evList) == 0 || evList[0].ArtifactHash == "" {
		t.Fatalf("expected non-empty evidence artifact hash, got %+v", evList)
	}

	// Mismatched expected_commit_sha must return 409 Conflict.
	badCommitBody, _ := json.Marshal(actionReq{
		Actor:             "op",
		Reason:            "wrong commit",
		ExpectedCommitSHA: "deadbeef000000",
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks/"+submitted.ID+"/approve", token, badCommitBody)
	if err != nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for mismatched commit, got resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Mismatched expected_artifact_hash must return 409 Conflict.
	badArtBody, _ := json.Marshal(actionReq{
		Actor:                "op",
		Reason:               "wrong artifact",
		ExpectedCommitSHA:    current.BaselineCommit,
		ExpectedArtifactHash: "0000badartifact",
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks/"+submitted.ID+"/approve", token, badArtBody)
	if err != nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for mismatched artifact hash, got resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Exact bound approval must succeed -> COMPLETED.
	goodBody, _ := json.Marshal(actionReq{
		Actor:                "op",
		Reason:               "exact bound approval",
		ExpectedCommitSHA:    current.BaselineCommit,
		ExpectedArtifactHash: evList[0].ArtifactHash,
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks/"+submitted.ID+"/approve", token, goodBody)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for exact bound approval, got resp=%v err=%v", resp, err)
	}
	var approved domain.Task
	_ = json.NewDecoder(resp.Body).Decode(&approved)
	_ = resp.Body.Close()
	if approved.State != domain.StateCompleted {
		t.Fatalf("expected COMPLETED after bound approve, got %s", approved.State)
	}
}

func TestAPIFailClosedAuthAndSecretRedaction(t *testing.T) {
	// Empty server token must fail closed with 401.
	srvEmpty, _, _ := setupAPIServer(t, "")
	tsEmpty := httptest.NewServer(srvEmpty)
	defer tsEmpty.Close()
	resp, err := http.Get(tsEmpty.URL + "/api/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected fail-closed 401 with empty authToken, got %d", resp.StatusCode)
	}

	// Secret patterns echoed in errors must be redacted.
	const token = "redact-secret"
	srv, _, _ := setupAPIServer(t, token)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	body, _ := json.Marshal(submitTaskReq{
		ProjectName: "missing sk-1234567890abcdefghijklmnop ghp_1234567890abcdefghijklmnop",
		Title:       "redact test",
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks", token, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var errOut struct {
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&errOut)
	if strings.Contains(errOut.Error, "sk-123456") || strings.Contains(errOut.Error, "ghp_123456") || !strings.Contains(errOut.Error, "[REDACTED]") {
		t.Fatalf("expected secret patterns to be scrubbed in error response, got %q", errOut.Error)
	}
}

func TestAPIP3PoolAndChildGraphEndpoints(t *testing.T) {
	const token = "p3-api-secret"
	srv, _, repoDir := setupAPIServer(t, token)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Unauthenticated request to /api/v1/pool must fail closed with 401.
	unauthResp, err := http.Get(ts.URL + "/api/v1/pool")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated GET /api/v1/pool, got %d", unauthResp.StatusCode)
	}

	// Verify /api/v1/health contains P3 pool + sandbox_backends fields.
	hResp, err := authedDo("GET", ts.URL+"/api/v1/health", token, nil)
	if err != nil || hResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/health failed: resp=%v err=%v", hResp, err)
	}
	var healthOut map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&healthOut)
	_ = hResp.Body.Close()
	if _, ok := healthOut["pool"]; !ok {
		t.Fatalf("expected pool summary in /api/v1/health, got %+v", healthOut)
	}
	if _, ok := healthOut["sandbox_backends"]; !ok {
		t.Fatalf("expected sandbox_backends in /api/v1/health, got %+v", healthOut)
	}

	// Verify GET /api/v1/pool decodes valid 4-slot PoolSnapshot.
	pResp, err := authedDo("GET", ts.URL+"/api/v1/pool", token, nil)
	if err != nil || pResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/pool failed: resp=%v err=%v", pResp, err)
	}
	var poolOut domain.PoolSnapshot
	_ = json.NewDecoder(pResp.Body).Decode(&poolOut)
	_ = pResp.Body.Close()
	if len(poolOut.Slots) != 4 {
		t.Fatalf("expected 4 logical worker slots in /api/v1/pool, got %d", len(poolOut.Slots))
	}

	// Register project and submit a complex Dual-Sublead task producing a multi-child DAG.
	projBody, _ := json.Marshal(domain.Project{
		Name:            "p3-api-graph",
		RepoPath:        repoDir,
		DefaultBranch:   "main",
		RequireApproval: true,
	})
	resp, err := authedDo("POST", ts.URL+"/api/v1/projects", token, projBody)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create project failed: resp=%v err=%v", resp, err)
	}
	var proj domain.Project
	_ = json.NewDecoder(resp.Body).Decode(&proj)
	_ = resp.Body.Close()

	spec := `{
		"summary": "Implement two independent modules via P3 children",
		"files": [
			{"path": "mod_a.txt", "content": "alpha\n"},
			{"path": "mod_b.txt", "content": "beta\n"}
		]
	}`
	taskBody, _ := json.Marshal(submitTaskReq{
		ProjectID:          proj.ID,
		Title:              "P3 API Child Graph Verification",
		Complexity:         domain.ComplexityComplex,
		ProviderID:         "mock",
		SubleadAProviderID: "mock",
		SubleadBProviderID: "mock",
		RequireApproval:    true,
		SpecPayload:        spec,
	})
	resp, err = authedDo("POST", ts.URL+"/api/v1/tasks", token, taskBody)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit task failed: resp=%v err=%v", resp, err)
	}
	var submitted domain.Task
	_ = json.NewDecoder(resp.Body).Decode(&submitted)
	_ = resp.Body.Close()

	deadline := time.Now().Add(45 * time.Second)
	var current domain.Task
	for time.Now().Before(deadline) {
		r, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+submitted.ID, token, nil)
		if err == nil {
			var detail struct {
				Task domain.Task `json:"task"`
			}
			_ = json.NewDecoder(r.Body).Decode(&detail)
			_ = r.Body.Close()
			current = detail.Task
			if current.State == domain.StateAwaitingApproval || domain.IsTerminal(current.State) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	if current.State != domain.StateAwaitingApproval {
		t.Fatalf("expected AWAITING_APPROVAL, got %s (err=%q)", current.State, current.ErrorMessage)
	}

	cResp, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+submitted.ID+"/children", token, nil)
	if err != nil || cResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /children failed: resp=%v err=%v", cResp, err)
	}
	var childGraph struct {
		TaskID    string                           `json:"task_id"`
		Children  []domain.ChildTask               `json:"children"`
		Attempts  map[string][]domain.ChildAttempt `json:"attempts"`
		Telemetry *domain.P3Telemetry              `json:"telemetry"`
	}
	_ = json.NewDecoder(cResp.Body).Decode(&childGraph)
	_ = cResp.Body.Close()
	if len(childGraph.Children) == 0 {
		t.Fatalf("expected materialized child tasks in GET /children")
	}
	for _, ch := range childGraph.Children {
		if ch.State != domain.ChildCompleted {
			t.Fatalf("expected child %s COMPLETED, got %s", ch.PlanTaskID, ch.State)
		}
		if len(childGraph.Attempts[ch.ID]) == 0 {
			t.Fatalf("expected child attempts recorded for %s", ch.ID)
		}
	}
	if childGraph.Telemetry == nil || childGraph.Telemetry.CompletedChildren != len(childGraph.Children) {
		t.Fatalf("expected valid P3 telemetry, got %+v", childGraph.Telemetry)
	}

	iResp, err := authedDo("GET", ts.URL+"/api/v1/tasks/"+submitted.ID+"/integration", token, nil)
	if err != nil || iResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /integration failed: resp=%v err=%v", iResp, err)
	}
	var intOut struct {
		TaskID     string                        `json:"task_id"`
		Checkpoint *domain.IntegrationCheckpoint `json:"checkpoint"`
		Queue      []domain.IntegrationItem      `json:"queue"`
	}
	_ = json.NewDecoder(iResp.Body).Decode(&intOut)
	_ = iResp.Body.Close()
	if intOut.Checkpoint == nil || len(intOut.Queue) != len(childGraph.Children) {
		t.Fatalf("expected valid checkpoint and integration items, got %+v", intOut)
	}
	for _, it := range intOut.Queue {
		if it.State != domain.IntegrationAccepted {
			t.Fatalf("expected integration item ACCEPTED, got %s", it.State)
		}
	}
}

func TestSSERejectsQueryStringTokenAndRequiresHeaderAuth(t *testing.T) {
	const token = "sse-header-only-secret"
	srv, _, _ := setupAPIServer(t, token)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Query-string bearer token MUST be rejected with 401 so long-lived secrets never leak in URLs/logs.
	resp, err := http.Get(ts.URL + "/api/v1/events?token=" + token)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 when token supplied only via query string, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on error response, got %q", got)
	}

	// Authorization: Bearer header MUST succeed with text/event-stream.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with Authorization header on /api/v1/events, got %d", sseResp.StatusCode)
	}
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("expected text/event-stream content-type, got %q", ct)
	}
}
