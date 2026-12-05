package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/nodeproto"
	"github.com/Sskadii1/haise/internal/redact"
	"github.com/Sskadii1/haise/internal/transport"
)

func doReq(t *testing.T, client *http.Client, method, url, bearer string, headers map[string]string, body any) (*http.Response, []byte) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		if raw, ok := body.([]byte); ok {
			rdr = bytes.NewReader(raw)
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rdr = bytes.NewReader(b)
		}
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	return resp, buf.Bytes()
}

func apiEnrollHelper(t *testing.T, tsURL, opToken, nodeName string, role domain.NodeRole) nodeproto.RegisterResponse {
	t.Helper()
	resp, raw := doReq(t, nil, http.MethodPost, tsURL+"/api/v1/cluster/enrollment-tokens", opToken, nil, map[string]any{
		"node_name":    nodeName,
		"allowed_role": role,
		"ttl_seconds":  600,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create enrollment token status=%d body=%s", resp.StatusCode, string(raw))
	}
	var tokResp struct {
		EnrollmentToken string `json:"enrollment_token"`
	}
	_ = json.Unmarshal(raw, &tokResp)

	regResp, regRaw := doReq(t, nil, http.MethodPost, tsURL+"/api/v1/node/v1/register", "", nil, nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: tokResp.EnrollmentToken,
		NodeName:        nodeName,
		Role:            role,
		Telemetry:       &domain.NodeCapabilityReport{OS: "linux", Arch: "amd64", CPUCores: 2, TotalRAMMB: 4096, AvailRAMMB: 3000},
	})
	if regResp.StatusCode != http.StatusCreated {
		t.Fatalf("register node status=%d body=%s", regResp.StatusCode, string(regRaw))
	}
	var out nodeproto.RegisterResponse
	if err := json.Unmarshal(regRaw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestP4_01_SingleUseEnrollmentTokenAndReplayRejected(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, raw := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/cluster/enrollment-tokens", "op-token-secret", nil, map[string]any{
		"node_name":    "runner-1",
		"allowed_role": "worker",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d %s", resp.StatusCode, string(raw))
	}
	var tok struct {
		EnrollmentToken string `json:"enrollment_token"`
	}
	_ = json.Unmarshal(raw, &tok)

	r1, b1 := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/register", "", nil, nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: tok.EnrollmentToken,
		NodeName:        "runner-1",
		Role:            domain.NodeRoleWorker,
	})
	if r1.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 on first enrollment, got %d %s", r1.StatusCode, string(b1))
	}

	// Single-use token replay MUST be rejected.
	r2, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/register", "", nil, nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: tok.EnrollmentToken,
		NodeName:        "runner-1",
		Role:            domain.NodeRoleWorker,
	})
	if r2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on enrollment token replay, got %d", r2.StatusCode)
	}
}

func TestP4_02_ExpiredEnrollmentTokenRejected(t *testing.T) {
	srv, eng, _ := setupAPIServer(t, "op-token-secret")
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	eng.Store().SetNowFunc(func() time.Time { return now })
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, raw := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/cluster/enrollment-tokens", "op-token-secret", nil, map[string]any{
		"node_name":   "runner-exp",
		"ttl_seconds": 30,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d %s", resp.StatusCode, string(raw))
	}
	var tok struct {
		EnrollmentToken string `json:"enrollment_token"`
	}
	_ = json.Unmarshal(raw, &tok)

	now = now.Add(60 * time.Second)
	rExp, bExp := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/register", "", nil, nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: tok.EnrollmentToken,
		NodeName:        "runner-exp",
		Role:            domain.NodeRoleWorker,
	})
	if rExp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired enrollment token, got %d %s", rExp.StatusCode, string(bExp))
	}
}

func TestP4_03_EnrollmentNodeNameAndRoleBindingEnforced(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, raw := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/cluster/enrollment-tokens", "op-token-secret", nil, map[string]any{
		"node_name":    "runner-bound",
		"allowed_role": "worker",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(string(raw))
	}
	var tok struct {
		EnrollmentToken string `json:"enrollment_token"`
	}
	_ = json.Unmarshal(raw, &tok)

	// Disallowed client_only role rejected.
	rRole, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/register", "", nil, nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: tok.EnrollmentToken,
		NodeName:        "runner-bound",
		Role:            domain.NodeRoleClientOnly,
	})
	if rRole.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on disallowed role, got %d", rRole.StatusCode)
	}

	// Mismatched node_name rejected.
	rName, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/register", "", nil, nodeproto.RegisterRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		EnrollmentToken: tok.EnrollmentToken,
		NodeName:        "rogue-node",
		Role:            domain.NodeRoleWorker,
	})
	if rName.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong node name, got %d", rName.StatusCode)
	}
}

func TestP4_04_TLS13AndMTLSHandshakeEnforcementAndUntrustedCARejected(t *testing.T) {
	pki, err := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1", "localhost"}, []string{"worker-mtls"})
	if err != nil {
		t.Fatal(err)
	}
	srvTLS, err := transport.BuildServerTLSConfig(pki.ServerCertPath, pki.ServerKeyPath, pki.CACertPath)
	if err != nil {
		t.Fatal(err)
	}
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewUnstartedServer(srv)
	ts.TLS = srvTLS
	ts.StartTLS()
	defer ts.Close()

	validTLS, err := transport.BuildClientTLSConfig(pki.CACertPath, pki.ClientCerts["worker-mtls"], pki.ClientKeys["worker-mtls"], "localhost")
	if err != nil {
		t.Fatal(err)
	}
	if validTLS.InsecureSkipVerify || validTLS.MinVersion != tls.VersionTLS13 {
		t.Fatalf("client TLS config violated strict TLS 1.3 verification policy: %+v", validTLS)
	}
	cli := &http.Client{Transport: &http.Transport{TLSClientConfig: validTLS}}
	resp, _ := doReq(t, cli, http.MethodGet, ts.URL+"/api/v1/cluster", "op-token-secret", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 over verified mTLS, got %d", resp.StatusCode)
	}

	otherPKI, _ := transport.GenerateTestPKI(t.TempDir(), []string{"127.0.0.1"}, nil)
	wrongCA, _ := transport.BuildClientTLSConfig(otherPKI.CACertPath, pki.ClientCerts["worker-mtls"], pki.ClientKeys["worker-mtls"], "localhost")
	badCli := &http.Client{Transport: &http.Transport{TLSClientConfig: wrongCA}}
	if _, err := badCli.Get(ts.URL + "/api/v1/health"); err == nil {
		t.Fatalf("expected untrusted CA TLS handshake failure")
	}
}

func TestP4_05_StrictOperatorVsNodeTokenSeparation(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reg := apiEnrollHelper(t, ts.URL, "op-token-secret", "runner-sep", domain.NodeRoleWorker)

	// Node token CANNOT access any operator endpoints.
	for _, path := range []string{"/api/v1/health", "/api/v1/cluster", "/api/v1/cluster/enrollment-tokens", "/api/v1/projects"} {
		resp, _ := doReq(t, nil, http.MethodGet, ts.URL+path, reg.NodeToken, nil, nil)
		if path == "/api/v1/cluster/enrollment-tokens" {
			resp, _ = doReq(t, nil, http.MethodPost, ts.URL+path, reg.NodeToken, nil, map[string]string{"node_name": "x"})
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("node token unexpectedly accepted on operator endpoint %s (status=%d)", path, resp.StatusCode)
		}
	}

	// Operator token CANNOT access node wire endpoints.
	nodeHdrs := map[string]string{
		nodeproto.HeaderNodeID:          reg.NodeID,
		nodeproto.HeaderProtocolVersion: nodeproto.ProtocolVersion,
	}
	rHB, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", "op-token-secret", nodeHdrs, nodeproto.HeartbeatRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          reg.NodeID,
	})
	if rHB.StatusCode != http.StatusUnauthorized {
		t.Fatalf("operator token unexpectedly accepted on node heartbeat (status=%d)", rHB.StatusCode)
	}
	rPoll, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/poll", "op-token-secret", nodeHdrs, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          reg.NodeID,
		RequestID:       "req-op",
		FreeSlots:       1,
	})
	if rPoll.StatusCode != http.StatusUnauthorized {
		t.Fatalf("operator token unexpectedly accepted on node poll (status=%d)", rPoll.StatusCode)
	}
}

func TestP4_06_ProtocolVersionMismatchAndMissingHeadersRejected(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reg := apiEnrollHelper(t, ts.URL, "op-token-secret", "runner-ver", domain.NodeRoleWorker)

	// Missing X-HAISE-Protocol-Version rejected.
	r1, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", reg.NodeToken, map[string]string{
		nodeproto.HeaderNodeID: reg.NodeID,
	}, nodeproto.HeartbeatRequest{ProtocolVersion: nodeproto.ProtocolVersion, NodeID: reg.NodeID})
	if r1.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing protocol version header, got %d", r1.StatusCode)
	}

	// Mismatched protocol version rejected.
	r2, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", reg.NodeToken, map[string]string{
		nodeproto.HeaderNodeID:          reg.NodeID,
		nodeproto.HeaderProtocolVersion: "haise.node.v99",
	}, nodeproto.HeartbeatRequest{ProtocolVersion: nodeproto.ProtocolVersion, NodeID: reg.NodeID})
	if r2.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on version mismatch header, got %d", r2.StatusCode)
	}
}

func TestP4_07_MalformedAndOversizedControlPayloadsRejected(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reg := apiEnrollHelper(t, ts.URL, "op-token-secret", "runner-sz", domain.NodeRoleWorker)
	hdrs := map[string]string{
		nodeproto.HeaderNodeID:          reg.NodeID,
		nodeproto.HeaderProtocolVersion: nodeproto.ProtocolVersion,
	}

	// Invalid free_slots.
	rPoll, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/poll", reg.NodeToken, hdrs, nodeproto.PollWorkRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          reg.NodeID,
		RequestID:       "req-bad",
		FreeSlots:       12,
	})
	if rPoll.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid free_slots=12, got %d", rPoll.StatusCode)
	}

	// Oversized JSON payload > MaxControlBodyBytes (1 MiB).
	oversized := append([]byte(`{"protocol_version":"haise.node.v1","node_id":"`+reg.NodeID+`","pad":"`), bytes.Repeat([]byte("A"), int(nodeproto.MaxControlBodyBytes)+1024)...)
	oversized = append(oversized, []byte(`"}`)...)
	rBig, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", reg.NodeToken, hdrs, oversized)
	if rBig.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized control body, got %d", rBig.StatusCode)
	}
}

func TestP4_08_NodeTokenRotationInvalidatesPreviousToken(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reg := apiEnrollHelper(t, ts.URL, "op-token-secret", "runner-rot", domain.NodeRoleWorker)
	hdrs := map[string]string{
		nodeproto.HeaderNodeID:          reg.NodeID,
		nodeproto.HeaderProtocolVersion: nodeproto.ProtocolVersion,
	}

	rRot, raw := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/cluster/nodes/"+reg.NodeID+"/rotate-token", "op-token-secret", nil, map[string]string{"actor": "test"})
	if rRot.StatusCode != http.StatusOK {
		t.Fatalf("rotate-token status=%d %s", rRot.StatusCode, string(raw))
	}
	var rotBody struct {
		NodeToken string `json:"node_token"`
	}
	_ = json.Unmarshal(raw, &rotBody)
	if rotBody.NodeToken == "" || rotBody.NodeToken == reg.NodeToken {
		t.Fatalf("expected distinct new node token")
	}

	rOld, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", reg.NodeToken, hdrs, nodeproto.HeartbeatRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          reg.NodeID,
	})
	if rOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with old node token after rotation, got %d", rOld.StatusCode)
	}

	rNew, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", rotBody.NodeToken, hdrs, nodeproto.HeartbeatRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          reg.NodeID,
	})
	if rNew.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with rotated token, got %d", rNew.StatusCode)
	}
}

func TestP4_09_NodeRevocationBlocksAuthAndCancelsActiveLease(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reg := apiEnrollHelper(t, ts.URL, "op-token-secret", "runner-rev", domain.NodeRoleWorker)
	hdrs := map[string]string{
		nodeproto.HeaderNodeID:          reg.NodeID,
		nodeproto.HeaderProtocolVersion: nodeproto.ProtocolVersion,
	}

	rRev, raw := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/cluster/nodes/"+reg.NodeID+"/revoke", "op-token-secret", nil, map[string]string{"reason": "compromised"})
	if rRev.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d %s", rRev.StatusCode, string(raw))
	}

	rHB, _ := doReq(t, nil, http.MethodPost, ts.URL+"/api/v1/node/v1/heartbeat", reg.NodeToken, hdrs, nodeproto.HeartbeatRequest{
		ProtocolVersion: nodeproto.ProtocolVersion,
		NodeID:          reg.NodeID,
	})
	if rHB.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for revoked node, got %d", rHB.StatusCode)
	}
}

func TestP4_10_SafeArchiveExtractionRejectsTraversalSymlinkHardlinkGitAndBomb(t *testing.T) {
	mkArchive := func(fn func(*tar.Writer)) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		fn(tw)
		_ = tw.Close()
		_ = gz.Close()
		return buf.Bytes()
	}

	attacks := []struct {
		name  string
		bytes []byte
	}{
		{"traversal", mkArchive(func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "../evil", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("x"))
		})},
		{"symlink", mkArchive(func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "sym", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
		})},
		{"hardlink", mkArchive(func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "hard", Linkname: "a", Typeflag: tar.TypeLink})
		})},
		{"gitdir", mkArchive(func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "sub/.git/config", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("x"))
		})},
		{"bomb", mkArchive(func(tw *tar.Writer) {
			data := bytes.Repeat([]byte("z"), 4096)
			_ = tw.WriteHeader(&tar.Header{Name: "bomb.bin", Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg})
			_, _ = tw.Write(data)
		})},
	}

	for _, a := range attacks {
		_, err := nodeproto.ExtractSafeTarGz(bytes.NewReader(a.bytes), t.TempDir(), 512, 10)
		if err == nil {
			t.Fatalf("attack %s unexpectedly succeeded extraction", a.name)
		}
	}
}

func TestP4_11_PatchValidatorRejectsSymlinkBinaryTraversalAndGitDir(t *testing.T) {
	child := domain.ChildTask{
		ID:              "ch-1",
		PlanTaskID:      "T1",
		AuthorizedScope: []string{"pkg/"},
	}

	patches := []struct {
		name  string
		patch string
	}{
		{"symlink mode", "diff --git a/pkg/link b/pkg/link\nnew file mode 120000\n--- /dev/null\n+++ b/pkg/link\n@@ -0,0 +1 @@\n+/etc/passwd\n"},
		{"binary patch", "diff --git a/pkg/bin b/pkg/bin\nGIT binary patch\nliteral 0\n"},
		{"traversal", "diff --git a/../escape.txt b/../escape.txt\n--- /dev/null\n+++ b/../escape.txt\n@@ -0,0 +1 @@\n+x\n"},
		{"git dir", "diff --git a/.git/hooks/x b/.git/hooks/x\n--- /dev/null\n+++ b/.git/hooks/x\n@@ -0,0 +1 @@\n+sh\n"},
		{"out of scope", "diff --git a/other/bad.go b/other/bad.go\n--- /dev/null\n+++ b/other/bad.go\n@@ -0,0 +1 @@\n+package x\n"},
	}

	for _, tc := range patches {
		if _, _, _, _, err := controlplane.ValidatePatchBytesForChild(child, []byte(tc.patch)); err == nil {
			t.Fatalf("malicious patch %s unexpectedly validated cleanly", tc.name)
		}
	}

	valid := "diff --git a/pkg/ok.go b/pkg/ok.go\nnew file mode 100644\n--- /dev/null\n+++ b/pkg/ok.go\n@@ -0,0 +1 @@\n+package pkg\n"
	files, _, sum, _, err := controlplane.ValidatePatchBytesForChild(child, []byte(valid))
	wantSum := sha256.Sum256([]byte(valid))
	if err != nil || len(files) != 1 || files[0] != "pkg/ok.go" || sum != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("valid patch failed validation: files=%v sum=%s err=%v", files, sum, err)
	}
}

func TestP4_12_SecretRedactionScrubsEnrollmentAndNodeTokens(t *testing.T) {
	enr := "enr_0123456789abcdef01234567"
	nd := "nd_fedcba9876543210fedcba98"
	r := redact.New("op-super-secret")
	msg := r.Redact("auth failure Bearer abcdef123456 with " + enr + " and " + nd + " and op-super-secret")
	for _, secret := range []string{enr, nd, "abcdef123456", "op-super-secret"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("redactor leaked secret %q in %q", secret, msg)
		}
	}
}

func TestP4_13_RequireAggregateLimitsFailsClosedWhenCgroupUndelegated(t *testing.T) {
	ws := t.TempDir()
	t.Setenv(execsec.EnvCgroupDelegateDir, filepath.Join(ws, "nonexistent-cgroup"))
	runner := execsec.NewDefaultRunner()
	_, err := runner.Run(context.Background(), execsec.ExecutionRequest{
		OperationID:            execsec.OpGoTest,
		WorkspaceRoot:          ws,
		TrustClass:             execsec.TrustUntrustedRepo,
		NetworkPolicy:          execsec.NetworkNone,
		RequireAggregateLimits: true,
		PreferredBackend:       execsec.BackendLinuxNS,
		Args:                   []string{"./..."},
	})
	if !errors.Is(err, execsec.ErrAggregateLimitsRequired) {
		t.Fatalf("expected ErrAggregateLimitsRequired fail-closed error, got %v", err)
	}
}

func TestP4_14_OperatorClusterEndpointsSnapshotInspectPolicyAndAssignments(t *testing.T) {
	srv, _, _ := setupAPIServer(t, "op-token-secret")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	reg := apiEnrollHelper(t, ts.URL, "op-token-secret", "runner-ops", domain.NodeRoleWorker)

	// Invalid policy max_workers=9 rejected.
	rBadPol, _ := doReq(t, nil, http.MethodPut, ts.URL+"/api/v1/cluster/nodes/"+reg.NodeID+"/policy", "op-token-secret", nil, domain.NodeOperatorPolicy{
		Enabled:    true,
		MaxWorkers: 9,
	})
	if rBadPol.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on max_workers=9 policy update, got %d", rBadPol.StatusCode)
	}

	// Valid policy update applied.
	rPol, bPol := doReq(t, nil, http.MethodPut, ts.URL+"/api/v1/cluster/nodes/"+reg.NodeID+"/policy", "op-token-secret", nil, domain.NodeOperatorPolicy{
		Enabled:          true,
		MaxWorkers:       2,
		MaxMemoryMB:      2048,
		AllowedProviders: []string{"mock"},
	})
	if rPol.StatusCode != http.StatusOK || !strings.Contains(string(bPol), `"max_memory_mb":2048`) {
		t.Fatalf("policy update failed: status=%d body=%s", rPol.StatusCode, string(bPol))
	}

	// Cluster snapshot + node inspect + assignments list all return 200 cleanly.
	rSnap, bSnap := doReq(t, nil, http.MethodGet, ts.URL+"/api/v1/cluster", "op-token-secret", nil, nil)
	if rSnap.StatusCode != http.StatusOK {
		t.Fatalf("cluster snapshot status=%d", rSnap.StatusCode)
	}
	var snap domain.ClusterSnapshot
	if err := json.Unmarshal(bSnap, &snap); err != nil || snap.OnlineNodes < 1 {
		t.Fatalf("invalid cluster snapshot: %+v err=%v", snap, err)
	}

	rInsp, _ := doReq(t, nil, http.MethodGet, ts.URL+"/api/v1/cluster/nodes/"+reg.NodeID, "op-token-secret", nil, nil)
	if rInsp.StatusCode != http.StatusOK {
		t.Fatalf("node inspect status=%d", rInsp.StatusCode)
	}
	rAsg, _ := doReq(t, nil, http.MethodGet, ts.URL+"/api/v1/cluster/assignments", "op-token-secret", nil, nil)
	if rAsg.StatusCode != http.StatusOK {
		t.Fatalf("cluster assignments status=%d", rAsg.StatusCode)
	}
}
