package runner_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/Sskadii1/haise/internal/transport"
)

var (
	builtBinOnce sync.Once
	builtBinPath string
	builtBinErr  error
)

func buildTestHaiseBinary(t *testing.T) string {
	t.Helper()
	builtBinOnce.Do(func() {
		tmpDir, err := os.MkdirTemp("", "haise-mp-bin-*")
		if err != nil {
			builtBinErr = err
			return
		}
		bin := filepath.Join(tmpDir, "haise")
		cmd := exec.Command("go", "build", "-o", bin, "../../cmd/haise")
		out, err := cmd.CombinedOutput()
		if err != nil {
			builtBinErr = fmt.Errorf("go build haise binary: %v (%s)", err, string(out))
			return
		}
		builtBinPath = bin
	})
	if builtBinErr != nil {
		t.Fatal(builtBinErr)
	}
	return builtBinPath
}

func getFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

type managedProc struct {
	name string
	cmd  *exec.Cmd
	log  string
}

func startManagedProc(t *testing.T, bin string, logPath string, env []string, args ...string) *managedProc {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.Env = append(os.Environ(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("start %s: %v", args[0], err)
	}
	_ = f.Close()

	mp := &managedProc{name: args[0], cmd: cmd, log: logPath}
	t.Cleanup(func() { mp.stop() })
	return mp
}

func (m *managedProc) stop() {
	if m == nil || m.cmd == nil || m.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-m.cmd.Process.Pid, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- m.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-m.cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}

func (m *managedProc) sigkill() {
	if m == nil || m.cmd == nil || m.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-m.cmd.Process.Pid, syscall.SIGKILL)
	_ = m.cmd.Wait()
}

func newTLSHTTPClient(t *testing.T, caPath string) *http.Client {
	t.Helper()
	cfg, err := transport.BuildClientTLSConfig(caPath, "", "", "localhost")
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: cfg},
	}
}

func httpJSON(t *testing.T, cli *http.Client, method, url, bearer string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func waitHealthy(t *testing.T, cli *http.Client, apiURL, token, logPath string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, apiURL+"/api/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if resp, err := cli.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	b, _ := os.ReadFile(logPath)
	t.Fatalf("control plane %s failed health check; log:\n%s", apiURL, string(b))
}

func createSampleGoRepo(t *testing.T) (repoPath string, baselineSHA string, goModSHA string) {
	t.Helper()
	repoPath = t.TempDir()
	_ = os.WriteFile(filepath.Join(repoPath, "go.mod"), []byte("module example.com/p4mp\n\ngo 1.24\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoPath, "base.go"), []byte("package p4mp\n"), 0o644)
	for _, args := range [][]string{
		{"git", "-C", repoPath, "init", "-b", "main"},
		{"git", "-C", repoPath, "config", "user.name", "P4 Test"},
		{"git", "-C", repoPath, "config", "user.email", "p4test@example.com"},
		{"git", "-C", repoPath, "add", "."},
		{"git", "-C", repoPath, "commit", "-m", "init"},
	} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v %s", args, err, string(out))
		}
	}
	out, _ := exec.Command("git", "-C", repoPath, "rev-parse", "HEAD").CombinedOutput()
	baselineSHA = strings.TrimSpace(string(out))
	goModRaw, _ := os.ReadFile(filepath.Join(repoPath, "go.mod"))
	sum := providerHashSHA256(goModRaw)
	return repoPath, baselineSHA, sum
}

func providerHashSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func runHaiseCLI(t *testing.T, caCert string, args ...string) string {
	t.Helper()
	out, err := runHaiseCLIAllowErr(t, caCert, args...)
	if err != nil {
		t.Fatalf("haise %v failed: %v\noutput:\n%s", args, err, out)
	}
	return out
}

func runHaiseCLIAllowErr(t *testing.T, caCert string, args ...string) (string, error) {
	t.Helper()
	bin := buildTestHaiseBinary(t)
	cmd := exec.Command(bin, args...)
	env := append([]string{}, os.Environ()...)
	if caCert != "" {
		env = append(env, "HAISE_CA_CERT="+caCert)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func waitForTokenFile(t *testing.T, tokenPath string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(tokenPath)
		if err == nil && len(bytes.TrimSpace(raw)) > 0 {
			st, statErr := os.Stat(tokenPath)
			if statErr != nil {
				t.Fatal(statErr)
			}
			if st.Mode().Perm() != 0o600 {
				t.Fatalf("expected auth.token mode 0600, got %o", st.Mode().Perm())
			}
			return strings.TrimSpace(string(raw))
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for auth.token at %s", tokenPath)
	return ""
}

func waitForCPHealth(t *testing.T, cli *http.Client, apiURL, authToken string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, apiURL+"/api/v1/health", nil)
		req.Header.Set("Authorization", "Bearer "+authToken)
		resp, err := cli.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s/api/v1/health", apiURL)
}

func startRealControlPlane(t *testing.T, logPath, dataDir string, port int, pki *transport.TestPKIPaths, extraArgs ...string) (*managedProc, string, string) {
	t.Helper()
	bin := buildTestHaiseBinary(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	apiURL := "https://" + addr
	args := []string{
		"serve",
		"--listen", addr,
		"--data-dir", dataDir,
		"--workers", "4",
		"--local-workers", "0",
		"--tls-cert", pki.ServerCertPath,
		"--tls-key", pki.ServerKeyPath,
	}
	args = append(args, extraArgs...)
	mp := startManagedProc(t, bin, logPath, nil, args...)
	tok := waitForTokenFile(t, filepath.Join(dataDir, "auth.token"))
	cli := newTLSHTTPClient(t, pki.CACertPath)
	waitForCPHealth(t, cli, apiURL, tok)
	return mp, apiURL, tok
}

type enrolledRunnerInfo struct {
	Name      string
	NodeID    string
	NodeToken string
	DataDir   string
	CredsPath string
}

func enrollRealRunner(t *testing.T, apiURL, opToken, caCert, name string, maxWorkers int) enrolledRunnerInfo {
	t.Helper()
	out := runHaiseCLI(t, caCert,
		"node", "enroll-token",
		"--api", apiURL,
		"--token", opToken,
		"--ca-cert", caCert,
		"--name", name,
		"--max-workers", strconv.Itoa(maxWorkers),
	)
	var tokResp struct {
		EnrollmentToken string `json:"enrollment_token"`
	}
	if err := json.Unmarshal([]byte(out), &tokResp); err != nil || tokResp.EnrollmentToken == "" {
		t.Fatalf("parse enroll-token output failed: err=%v out=%s", err, out)
	}

	rDataDir := t.TempDir()
	credsPath := filepath.Join(rDataDir, "credentials.json")
	_ = runHaiseCLI(t, caCert,
		"node", "enroll",
		"--control-plane", apiURL,
		"--enrollment-token", tokResp.EnrollmentToken,
		"--name", name,
		"--data-dir", rDataDir,
		"--credentials", credsPath,
		"--ca-cert", caCert,
	)

	st, err := os.Stat(credsPath)
	if err != nil {
		t.Fatalf("stat runner credentials: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("expected runner credentials mode 0600, got %o", st.Mode().Perm())
	}
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		t.Fatalf("read credentials: %v", err)
	}
	var creds struct {
		NodeID    string `json:"node_id"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil || creds.NodeID == "" || creds.NodeToken == "" {
		t.Fatalf("unexpected credentials format (%v): %s", err, string(raw))
	}
	return enrolledRunnerInfo{
		Name:      name,
		NodeID:    creds.NodeID,
		NodeToken: creds.NodeToken,
		DataDir:   rDataDir,
		CredsPath: credsPath,
	}
}

func startRealRunner(t *testing.T, info enrolledRunnerInfo, workers int, extraArgs ...string) *managedProc {
	t.Helper()
	bin := buildTestHaiseBinary(t)
	args := []string{
		"node", "run",
		"--data-dir", info.DataDir,
		"--credentials", info.CredsPath,
		"--workers", strconv.Itoa(workers),
		"--heartbeat-interval", "400ms",
		"--poll-interval", "40ms",
	}
	args = append(args, extraArgs...)
	return startManagedProc(t, bin, filepath.Join(info.DataDir, "runner.log"), nil, args...)
}

func fetchClusterSnapshot(t *testing.T, cli *http.Client, apiURL, opToken string) domain.ClusterSnapshot {
	t.Helper()
	status, raw := httpJSON(t, cli, http.MethodGet, apiURL+"/api/v1/cluster", opToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/cluster status=%d body=%s", status, string(raw))
	}
	var snap domain.ClusterSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("decode cluster snapshot: %v (%s)", err, string(raw))
	}
	return snap
}

func fetchClusterAssignments(t *testing.T, cli *http.Client, apiURL, opToken string) []domain.NodeAssignment {
	t.Helper()
	status, raw := httpJSON(t, cli, http.MethodGet, apiURL+"/api/v1/cluster/assignments", opToken, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/v1/cluster/assignments status=%d body=%s", status, string(raw))
	}
	var out []domain.NodeAssignment
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode cluster assignments: %v (%s)", err, string(raw))
	}
	return out
}

func waitForOnlineNodes(t *testing.T, cli *http.Client, apiURL, opToken string, want int) domain.ClusterSnapshot {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var last domain.ClusterSnapshot
	for time.Now().Before(deadline) {
		last = fetchClusterSnapshot(t, cli, apiURL, opToken)
		workersOnline := 0
		for _, n := range last.Nodes {
			if n.Role == domain.NodeRoleWorker && n.Status == string(domain.NodeStatusOnline) {
				workersOnline++
			}
		}
		if workersOnline == want {
			return last
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d online worker nodes; last=%+v", want, last)
	return last
}

func waitForTaskStateHTTP(t *testing.T, cli *http.Client, apiURL, opToken, taskID string, timeout time.Duration, targets ...domain.TaskState) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastState string
	var lastBody string
	for time.Now().Before(deadline) {
		status, raw := httpJSON(t, cli, http.MethodGet, apiURL+"/api/v1/tasks/"+taskID, opToken, nil)
		if status == http.StatusOK {
			var doc struct {
				Task struct {
					State        string `json:"state"`
					ErrorMessage string `json:"error_message"`
				} `json:"task"`
			}
			_ = json.Unmarshal(raw, &doc)
			lastState = doc.Task.State
			lastBody = string(raw)
			for _, tgt := range targets {
				if lastState == string(tgt) {
					return lastState
				}
			}
			if lastState == string(domain.StateFailed) || lastState == string(domain.StateEscalated) {
				t.Fatalf("task %s entered terminal failure state %s: %s", taskID, lastState, lastBody)
			}
		}
		time.Sleep(80 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s states %v; last=%s body=%s", taskID, targets, lastState, lastBody)
	return ""
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func makeSubleadAgreementScripts(baselineSHA, goModSHA string, planTasks []map[string]any, summary string) map[string]any {
	plan := map[string]any{
		"plan_id":                 "plan-p4-mp",
		"objectives":              []string{summary},
		"explicit_requirements":   []string{"go test -v ./... passes"},
		"non_goals":               []string{"Leave go.mod unchanged"},
		"tasks":                   planTasks,
		"regression_requirements": []string{"baseline builds cleanly"},
		"risk_classification":     "low",
		"unresolved_assumptions":  []string{},
	}
	claims := []map[string]any{
		{
			"claim_id":  "cA1",
			"category":  "architecture",
			"target":    "go.mod",
			"statement": "Baseline Go module definition is verified",
			"material":  true,
			"references": []map[string]any{
				{"commit_sha": baselineSHA, "file_path": "go.mod", "sha256": goModSHA},
			},
		},
	}
	sub := map[string]any{
		"version":         "haise.p2.v1",
		"summary":         summary,
		"claims":          claims,
		"proposed_plan":   plan,
		"agree_with_peer": true,
	}
	return map[string]any{
		"sublead_a:0": sub,
		"sublead_b:0": sub,
		"sublead_a:1": sub,
		"sublead_b:1": sub,
	}
}

func TestP4_35_MultiProcessHTTPSDistributedDiamondDAGAcrossTwoRunners(t *testing.T) {
	pkiDir := t.TempDir()
	pki, err := transport.GenerateTestPKI(pkiDir, []string{"127.0.0.1", "localhost"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cpData := t.TempDir()
	port := getFreePort(t)
	_, apiURL, opToken := startRealControlPlane(t, filepath.Join(cpData, "cp.log"), cpData, port, pki,
		"--heartbeat-timeout", "5s",
		"--lease-ttl", "8s",
	)
	cli := newTLSHTTPClient(t, pki.CACertPath)

	runnerA := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-a", 2)
	runnerB := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-b", 2)
	startRealRunner(t, runnerA, 2)
	startRealRunner(t, runnerB, 2)

	snap := waitForOnlineNodes(t, cli, apiURL, opToken, 2)
	workerCount := 0
	for _, n := range snap.Nodes {
		if n.Role == domain.NodeRoleWorker {
			workerCount++
		}
	}
	if snap.GlobalMaxWorkers != 4 || snap.LocalWorkersCap != 0 || workerCount != 2 {
		t.Fatalf("expected GlobalMaxWorkers=4, LocalWorkersCap=0, 2 worker nodes, got %+v", snap)
	}

	repoPath, baselineSHA, goModSHA := createSampleGoRepo(t)
	projJSON := runHaiseCLI(t, pki.CACertPath,
		"project", "add",
		"--api", apiURL,
		"--data-dir", cpData,
		"--name", "p4-mp-diamond",
		"--repo", repoPath,
		"--verify-cmd", "go test -v ./...",
		"--require-approval",
	)
	var proj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(projJSON), &proj); err != nil || proj.ID == "" {
		t.Fatalf("parse project add output (%v): %s", err, projJSON)
	}

	planTasks := []map[string]any{
		{"id": "root", "title": "Create root package", "owned_files": []string{"pkg/root.go"}, "acceptance_tests": []string{}},
		{"id": "left", "title": "Create left branch", "owned_files": []string{"pkg/left.go"}, "depends_on": []string{"root"}, "acceptance_tests": []string{}},
		{"id": "right", "title": "Create right branch", "owned_files": []string{"pkg/right.go"}, "depends_on": []string{"root"}, "acceptance_tests": []string{}},
		{"id": "join", "title": "Join and test", "owned_files": []string{"pkg/join.go", "pkg/join_test.go"}, "depends_on": []string{"left", "right"}, "acceptance_tests": []string{"TestJoin"}},
	}
	spec := map[string]any{
		"summary":         "Distributed diamond DAG across runner-a and runner-b",
		"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks, "Diamond DAG distributed plan"),
		"p3_child_configs": map[string]any{
			"left":  map[string]any{"target_node_id": runnerA.NodeID, "memory_mb": 256, "cpu_milli": 500},
			"right": map[string]any{"target_node_id": runnerB.NodeID, "memory_mb": 256, "cpu_milli": 500},
		},
		"child_specs": map[string]any{
			"root": map[string]any{
				"files": []map[string]string{
					{"path": "pkg/root.go", "content": "package pkg\n\nfunc RootVal() int { return 10 }\n"},
				},
			},
			"left": map[string]any{
				"require_files_present": []string{"pkg/root.go"},
				"files": []map[string]string{
					{"path": "pkg/left.go", "content": "package pkg\n\nfunc LeftVal() int { return RootVal() + 1 }\n"},
				},
			},
			"right": map[string]any{
				"require_files_present": []string{"pkg/root.go"},
				"files": []map[string]string{
					{"path": "pkg/right.go", "content": "package pkg\n\nfunc RightVal() int { return RootVal() + 2 }\n"},
				},
			},
			"join": map[string]any{
				"require_files_present": []string{"pkg/root.go", "pkg/left.go", "pkg/right.go"},
				"files": []map[string]string{
					{"path": "pkg/join.go", "content": "package pkg\n\nfunc JoinVal() int { return LeftVal() + RightVal() }\n"},
					{"path": "pkg/join_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestJoin(t *testing.T) {\n\tif JoinVal() != 23 {\n\t\tt.Fatalf(\"expected 23, got %d\", JoinVal())\n\t}\n}\n"},
				},
			},
		},
	}

	taskJSON := runHaiseCLI(t, pki.CACertPath,
		"task", "submit",
		"--api", apiURL,
		"--data-dir", cpData,
		"--project", proj.ID,
		"--title", "Diamond DAG Over HTTPS",
		"--complexity", "complex",
		"--provider", "mock",
		"--sublead-a-provider", "mock",
		"--sublead-b-provider", "mock",
		"--require-approval",
		"--spec", mustMarshalJSON(t, spec),
	)
	var taskDoc struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(taskJSON), &taskDoc); err != nil || taskDoc.ID == "" {
		t.Fatalf("parse task submit (%v): %s", err, taskJSON)
	}

	waitForTaskStateHTTP(t, cli, apiURL, opToken, taskDoc.ID, 30*time.Second, domain.StateAwaitingApproval)

	// Confirm both distinct remote runners executed work and succeeded.
	asgs := fetchClusterAssignments(t, cli, apiURL, opToken)
	seenNodes := map[string]bool{}
	completedCount := 0
	for _, a := range asgs {
		if a.ParentTaskID == taskDoc.ID && a.State == domain.AssignmentCompleted {
			seenNodes[a.NodeID] = true
			completedCount++
		}
	}
	if completedCount != 4 || !seenNodes[runnerA.NodeID] || !seenNodes[runnerB.NodeID] {
		t.Fatalf("expected 4 completed assignments across runner-a and runner-b, got count=%d seen=%v asgs=%+v", completedCount, seenNodes, asgs)
	}

	// Verify user repository was NOT dirtied prior to approval.
	gitStatusOut, err := exec.Command("git", "-C", repoPath, "status", "--porcelain").CombinedOutput()
	if err != nil || strings.TrimSpace(string(gitStatusOut)) != "" {
		t.Fatalf("expected clean user repo before approval, got err=%v out=%q", err, string(gitStatusOut))
	}

	// Verify diff & evidence & bound approval enforcement.
	diffOut := runHaiseCLI(t, pki.CACertPath, "task", "diff", "--api", apiURL, "--data-dir", cpData, taskDoc.ID)
	for _, sym := range []string{"RootVal", "LeftVal", "RightVal", "JoinVal", "TestJoin"} {
		if !strings.Contains(diffOut, sym) {
			t.Fatalf("expected integrated diff to contain %q, got:\n%s", sym, diffOut)
		}
	}
	evOut := runHaiseCLI(t, pki.CACertPath, "task", "evidence", "--api", apiURL, "--data-dir", cpData, taskDoc.ID)
	var evRows []struct {
		Step         string `json:"step"`
		ArtifactHash string `json:"artifact_hash"`
	}
	if err := json.Unmarshal([]byte(evOut), &evRows); err != nil {
		t.Fatalf("decode evidence: %v (%s)", err, evOut)
	}
	var verifyHash string
	for _, row := range evRows {
		if row.Step == "verify" && row.ArtifactHash != "" {
			verifyHash = row.ArtifactHash
			break
		}
	}
	if verifyHash == "" {
		t.Fatalf("missing verify artifact_hash in evidence: %s", evOut)
	}

	if _, err := runHaiseCLIAllowErr(t, pki.CACertPath,
		"task", "approve", "--api", apiURL, "--data-dir", cpData, taskDoc.ID,
		"--expected-commit", "deadbeef00000000", "--reason", "wrong commit",
	); err == nil {
		t.Fatalf("expected mismatched expected-commit approval to fail")
	}

	approvedOut := runHaiseCLI(t, pki.CACertPath,
		"task", "approve", "--api", apiURL, "--data-dir", cpData, taskDoc.ID,
		"--expected-commit", baselineSHA,
		"--expected-artifact-hash", verifyHash,
		"--reason", "P4 multi-process bound approval",
	)
	var appRes struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal([]byte(approvedOut), &appRes)
	if appRes.State != string(domain.StateCompleted) {
		t.Fatalf("expected COMPLETED after bound approval, got %s", approvedOut)
	}
}

func TestP4_36_MultiProcessRunnerSIGKILLFailoverAndStaleResultRejection(t *testing.T) {
	pki, err := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1", "localhost"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cpData := t.TempDir()
	port := getFreePort(t)
	_, apiURL, opToken := startRealControlPlane(t, filepath.Join(cpData, "cp.log"), cpData, port, pki,
		"--heartbeat-timeout", "3s",
		"--lease-ttl", "4s",
	)
	cli := newTLSHTTPClient(t, pki.CACertPath)

	runnerA := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-kill-a", 1)
	runnerB := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-kill-b", 1)
	procA := startRealRunner(t, runnerA, 1)
	procB := startRealRunner(t, runnerB, 1)

	waitForOnlineNodes(t, cli, apiURL, opToken, 2)

	repoPath, baselineSHA, goModSHA := createSampleGoRepo(t)
	projJSON := runHaiseCLI(t, pki.CACertPath,
		"project", "add", "--api", apiURL, "--data-dir", cpData,
		"--name", "p4-mp-sigkill", "--repo", repoPath, "--verify-cmd", "go test -v ./...",
	)
	var proj struct{ ID string }
	_ = json.Unmarshal([]byte(projJSON), &proj)

	planTasks := []map[string]any{
		{"id": "slow1", "title": "Failover task", "owned_files": []string{"pkg/failover.go", "pkg/failover_test.go"}, "acceptance_tests": []string{"TestFailover"}},
	}
	spec := map[string]any{
		"summary":         "SIGKILL mid-task failover verification",
		"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks, "SIGKILL failover plan"),
		"p3_child_configs": map[string]any{
			"slow1": map[string]any{"max_retries": 2},
		},
		"child_specs": map[string]any{
			"slow1": map[string]any{
				"delay_ms": 2200,
				"files": []map[string]string{
					{"path": "pkg/failover.go", "content": "package pkg\n\nfunc FailoverOK() bool { return true }\n"},
					{"path": "pkg/failover_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestFailover(t *testing.T) {\n\tif !FailoverOK() { t.Fatal(\"fail\") }\n}\n"},
				},
			},
		},
	}

	taskJSON := runHaiseCLI(t, pki.CACertPath,
		"task", "submit", "--api", apiURL, "--data-dir", cpData,
		"--project", proj.ID, "--title", "Failover On SIGKILL",
		"--complexity", "complex", "--provider", "mock",
		"--sublead-a-provider", "mock", "--sublead-b-provider", "mock",
		"--spec", mustMarshalJSON(t, spec),
	)
	var taskDoc struct{ ID string }
	_ = json.Unmarshal([]byte(taskJSON), &taskDoc)

	// Wait until attempt 1 assignment is active on one of the two runners, then SIGKILL that runner.
	var firstAsg domain.NodeAssignment
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, a := range fetchClusterAssignments(t, cli, apiURL, opToken) {
			if a.ParentTaskID == taskDoc.ID && a.AttemptNumber == 1 {
				firstAsg = a
				break
			}
		}
		if firstAsg.ID != "" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if firstAsg.ID == "" {
		t.Fatalf("timed out waiting for attempt 1 assignment")
	}

	killedRunner := runnerA
	survivorID := runnerB.NodeID
	if firstAsg.NodeID == runnerB.NodeID {
		killedRunner = runnerB
		survivorID = runnerA.NodeID
		procB.sigkill()
	} else {
		procA.sigkill()
	}

	// Lease expiry (~4s) triggers failover onto surviving runner, completing task.
	waitForTaskStateHTTP(t, cli, apiURL, opToken, taskDoc.ID, 30*time.Second, domain.StateCompleted)

	asgs := fetchClusterAssignments(t, cli, apiURL, opToken)
	var attempt2 *domain.NodeAssignment
	for i := range asgs {
		if asgs[i].ParentTaskID == taskDoc.ID && asgs[i].AttemptNumber == 2 && asgs[i].State == domain.AssignmentCompleted {
			attempt2 = &asgs[i]
		}
	}
	if attempt2 == nil || attempt2.NodeID != survivorID {
		t.Fatalf("expected attempt 2 completed on survivor %s, got %+v", survivorID, asgs)
	}

	// Stale submission against attempt 1 on killed runner MUST be rejected.
	staleBody := nodeproto.AssignmentResultRequest{
		ProtocolVersion:         nodeproto.ProtocolVersion,
		NodeID:                  killedRunner.NodeID,
		LeaseToken:              firstAsg.LeaseToken,
		AttemptNumber:           firstAsg.AttemptNumber,
		PlanHash:                firstAsg.PlanHash,
		BaselineCommit:          firstAsg.BaselineCommit,
		DependencyCandidateHash: firstAsg.DependencyCandidateHash,
		Status:                  "SUCCEEDED",
	}
	reqBytes, _ := json.Marshal(staleBody)
	req, _ := http.NewRequest(http.MethodPost, apiURL+"/api/v1/node/v1/assignments/"+firstAsg.ID+"/result", bytes.NewReader(reqBytes))
	req.Header.Set("Authorization", "Bearer "+killedRunner.NodeToken)
	req.Header.Set(nodeproto.HeaderNodeID, killedRunner.NodeID)
	req.Header.Set(nodeproto.HeaderProtocolVersion, nodeproto.ProtocolVersion)
	req.Header.Set("Content-Type", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("stale request HTTP error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		t.Fatalf("expected non-2xx rejection for stale late result on %s, got %d", firstAsg.ID, resp.StatusCode)
	}
}

func TestP4_37_MultiProcessControlPlaneRestartRunnerReconnectAndCompletion(t *testing.T) {
	pki, err := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1", "localhost"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cpData := t.TempDir()
	port := getFreePort(t)
	cp1, apiURL, opToken := startRealControlPlane(t, filepath.Join(cpData, "cp1.log"), cpData, port, pki,
		"--heartbeat-timeout", "10s",
		"--lease-ttl", "12s",
	)
	cli := newTLSHTTPClient(t, pki.CACertPath)

	runnerA := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-restart-a", 1)
	startRealRunner(t, runnerA, 1)
	waitForOnlineNodes(t, cli, apiURL, opToken, 1)

	repoPath, baselineSHA, goModSHA := createSampleGoRepo(t)
	projJSON := runHaiseCLI(t, pki.CACertPath,
		"project", "add", "--api", apiURL, "--data-dir", cpData,
		"--name", "p4-mp-cprestart", "--repo", repoPath, "--verify-cmd", "go test -v ./...",
	)
	var proj struct{ ID string }
	_ = json.Unmarshal([]byte(projJSON), &proj)

	planTasks := []map[string]any{
		{"id": "surv", "title": "Survive CP restart", "owned_files": []string{"pkg/restart.go", "pkg/restart_test.go"}, "acceptance_tests": []string{"TestRestart"}},
	}
	spec := map[string]any{
		"summary":         "CP restart recovery with live runner",
		"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks, "CP restart recovery plan"),
		"child_specs": map[string]any{
			"surv": map[string]any{
				"delay_ms": 2200,
				"files": []map[string]string{
					{"path": "pkg/restart.go", "content": "package pkg\n\nfunc RestartVal() int { return 7 }\n"},
					{"path": "pkg/restart_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestRestart(t *testing.T) {\n\tif RestartVal() != 7 { t.Fatal(\"fail\") }\n}\n"},
				},
			},
		},
	}

	taskJSON := runHaiseCLI(t, pki.CACertPath,
		"task", "submit", "--api", apiURL, "--data-dir", cpData,
		"--project", proj.ID, "--title", "Mid-Flight CP Restart",
		"--complexity", "complex", "--provider", "mock",
		"--sublead-a-provider", "mock", "--sublead-b-provider", "mock",
		"--spec", mustMarshalJSON(t, spec),
	)
	var taskDoc struct{ ID string }
	_ = json.Unmarshal([]byte(taskJSON), &taskDoc)

	// Wait until runner-a holds an active assignment, then terminate CP1 and start CP2 cleanly.
	deadline := time.Now().Add(15 * time.Second)
	activeSeen := false
	for time.Now().Before(deadline) {
		for _, a := range fetchClusterAssignments(t, cli, apiURL, opToken) {
			if a.ParentTaskID == taskDoc.ID && a.NodeID == runnerA.NodeID {
				activeSeen = true
				break
			}
		}
		if activeSeen {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if !activeSeen {
		t.Fatalf("timed out waiting for runner-a assignment before CP restart")
	}

	cp1.stop()

	_, _, opToken2 := startRealControlPlane(t, filepath.Join(cpData, "cp2.log"), cpData, port, pki,
		"--heartbeat-timeout", "10s",
		"--lease-ttl", "12s",
	)
	if opToken2 != opToken {
		t.Fatalf("expected persisted auth.token across restart")
	}

	waitForTaskStateHTTP(t, cli, apiURL, opToken2, taskDoc.ID, 30*time.Second, domain.StateCompleted)

	snap := waitForOnlineNodes(t, cli, apiURL, opToken2, 1)
	workerCount := 0
	for _, n := range snap.Nodes {
		if n.Role == domain.NodeRoleWorker {
			workerCount++
		}
	}
	if workerCount != 1 {
		t.Fatalf("expected runner reconnect without re-enrollment (1 worker node), got %+v", snap)
	}
}

func TestP4_38_MultiProcessDrainAndSingleRunnerGracefulFallback(t *testing.T) {
	pki, err := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1", "localhost"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	cpData := t.TempDir()
	port := getFreePort(t)
	_, apiURL, opToken := startRealControlPlane(t, filepath.Join(cpData, "cp.log"), cpData, port, pki,
		"--heartbeat-timeout", "5s",
		"--lease-ttl", "8s",
	)
	cli := newTLSHTTPClient(t, pki.CACertPath)

	runnerA := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-drain-a", 2)
	runnerB := enrollRealRunner(t, apiURL, opToken, pki.CACertPath, "runner-drain-b", 2)
	startRealRunner(t, runnerA, 2)
	startRealRunner(t, runnerB, 2)
	waitForOnlineNodes(t, cli, apiURL, opToken, 2)

	// Drain runner-a cleanly; cluster gracefully falls back to single remaining runner (runner-b).
	stDrain, bodyDrain := httpJSON(t, cli, http.MethodPost, apiURL+"/api/v1/cluster/nodes/"+runnerA.NodeID+"/drain", opToken, map[string]string{"reason": "maintenance"})
	if stDrain != http.StatusOK {
		t.Fatalf("drain runner-a status=%d body=%s", stDrain, string(bodyDrain))
	}

	repoPath, baselineSHA, goModSHA := createSampleGoRepo(t)
	projJSON := runHaiseCLI(t, pki.CACertPath,
		"project", "add", "--api", apiURL, "--data-dir", cpData,
		"--name", "p4-mp-drain", "--repo", repoPath, "--verify-cmd", "go test -v ./...",
	)
	var proj struct{ ID string }
	_ = json.Unmarshal([]byte(projJSON), &proj)

	planTasks1 := []map[string]any{
		{"id": "d1", "title": "Drained fallback part 1", "owned_files": []string{"pkg/d1.go"}, "acceptance_tests": []string{}},
		{"id": "d2", "title": "Drained fallback part 2", "owned_files": []string{"pkg/d2.go", "pkg/d2_test.go"}, "depends_on": []string{"d1"}, "acceptance_tests": []string{"TestDrain"}},
	}
	spec1 := map[string]any{
		"summary":         "Single runner graceful fallback while runner-a is draining",
		"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks1, "Fallback to runner-b"),
		"child_specs": map[string]any{
			"d1": map[string]any{
				"files": []map[string]string{
					{"path": "pkg/d1.go", "content": "package pkg\n\nfunc DrainVal() int { return 9 }\n"},
				},
			},
			"d2": map[string]any{
				"require_files_present": []string{"pkg/d1.go"},
				"files": []map[string]string{
					{"path": "pkg/d2.go", "content": "package pkg\n\nfunc DrainDouble() int { return DrainVal() * 2 }\n"},
					{"path": "pkg/d2_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestDrain(t *testing.T) {\n\tif DrainDouble() != 18 { t.Fatal(\"fail\") }\n}\n"},
				},
			},
		},
	}

	task1JSON := runHaiseCLI(t, pki.CACertPath,
		"task", "submit", "--api", apiURL, "--data-dir", cpData,
		"--project", proj.ID, "--title", "Drain Single Runner Fallback",
		"--complexity", "complex", "--provider", "mock",
		"--sublead-a-provider", "mock", "--sublead-b-provider", "mock",
		"--spec", mustMarshalJSON(t, spec1),
	)
	var task1 struct{ ID string }
	_ = json.Unmarshal([]byte(task1JSON), &task1)

	waitForTaskStateHTTP(t, cli, apiURL, opToken, task1.ID, 30*time.Second, domain.StateCompleted)

	for _, a := range fetchClusterAssignments(t, cli, apiURL, opToken) {
		if a.ParentTaskID == task1.ID && a.NodeID != runnerB.NodeID {
			t.Fatalf("drained runner-a unexpectedly received assignment %+v", a)
		}
	}

	// Resume runner-a and confirm it returns to online scheduling pool.
	stRes, bodyRes := httpJSON(t, cli, http.MethodPost, apiURL+"/api/v1/cluster/nodes/"+runnerA.NodeID+"/resume", opToken, map[string]string{"actor": "test"})
	if stRes != http.StatusOK {
		t.Fatalf("resume runner-a status=%d body=%s", stRes, string(bodyRes))
	}
	waitForOnlineNodes(t, cli, apiURL, opToken, 2)

	planTasks2 := []map[string]any{
		{"id": "res1", "title": "Verify resumed runner", "owned_files": []string{"pkg/resumed.go", "pkg/resumed_test.go"}, "acceptance_tests": []string{"TestResumed"}},
	}
	spec2 := map[string]any{
		"summary":         "Pinned task to resumed runner-a",
		"sublead_scripts": makeSubleadAgreementScripts(baselineSHA, goModSHA, planTasks2, "Resumed runner verification"),
		"p3_child_configs": map[string]any{
			"res1": map[string]any{"target_node_id": runnerA.NodeID},
		},
		"child_specs": map[string]any{
			"res1": map[string]any{
				"files": []map[string]string{
					{"path": "pkg/resumed.go", "content": "package pkg\n\nfunc ResumedOK() bool { return true }\n"},
					{"path": "pkg/resumed_test.go", "content": "package pkg\n\nimport \"testing\"\n\nfunc TestResumed(t *testing.T) {\n\tif !ResumedOK() { t.Fatal(\"fail\") }\n}\n"},
				},
			},
		},
	}
	task2JSON := runHaiseCLI(t, pki.CACertPath,
		"task", "submit", "--api", apiURL, "--data-dir", cpData,
		"--project", proj.ID, "--title", "Post-Resume Execution",
		"--complexity", "complex", "--provider", "mock",
		"--sublead-a-provider", "mock", "--sublead-b-provider", "mock",
		"--spec", mustMarshalJSON(t, spec2),
	)
	var task2 struct{ ID string }
	_ = json.Unmarshal([]byte(task2JSON), &task2)

	waitForTaskStateHTTP(t, cli, apiURL, opToken, task2.ID, 25*time.Second, domain.StateCompleted)
	var ranOnA bool
	for _, a := range fetchClusterAssignments(t, cli, apiURL, opToken) {
		if a.ParentTaskID == task2.ID && a.NodeID == runnerA.NodeID && a.State == domain.AssignmentCompleted {
			ranOnA = true
		}
	}
	if !ranOnA {
		t.Fatalf("expected task2 to execute on resumed runner-a")
	}
}

