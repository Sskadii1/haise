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

func TestSSEReconnectReplayAndTaskWorkflow(t *testing.T) {
	srv, _, repoDir := setupAPIServer(t, "")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Create project via API.
	projBody, _ := json.Marshal(domain.Project{
		Name:            "api-demo",
		RepoPath:        repoDir,
		DefaultBranch:   "main",
		RequireApproval: true,
	})
	resp, err := http.Post(ts.URL+"/api/v1/projects", "application/json", bytes.NewReader(projBody))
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
	resp, err = http.Post(ts.URL+"/api/v1/tasks", "application/json", bytes.NewReader(taskBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("submit task failed: resp=%v err=%v", resp, err)
	}
	var task domain.Task
	_ = json.NewDecoder(resp.Body).Decode(&task)
	_ = resp.Body.Close()

	// Wait for AWAITING_APPROVAL.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, err := http.Get(ts.URL + "/api/v1/tasks/" + task.ID)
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
	resp, err = http.Post(ts.URL+"/api/v1/tasks/"+task.ID+"/approve", "application/json", strings.NewReader(`{"actor":"test","reason":"ok"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Test SSE Last-Event-ID replay starting after event 1.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, "GET", ts.URL+"/api/v1/events", nil)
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
