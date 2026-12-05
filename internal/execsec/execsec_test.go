package execsec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initGoSampleWorkspace(t *testing.T, testSource string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/sbxtest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sbx_test.go"), []byte(testSource), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Scenario 1: Shell metacharacters & command chaining rejection
func TestPolicyRejectsShellMetacharactersAndChaining(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	payloads := []string{
		"go test ./...; id",
		"go test ./... && touch /tmp/pwned",
		"go test ./... || curl http://evil.example",
		"go test ./... | cat /etc/passwd",
		"go test `id`",
		"go test $(whoami)",
		"go test ./... > /tmp/out",
		"go test ./... < /etc/passwd",
		"go test ./...\nid",
		"go test ./...\x00id",
		"go test 'foo'",
		`go test "foo"`,
	}
	for _, cmd := range payloads {
		if _, _, err := ParseLegacyVerificationCommand(cmd); !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for legacy command %q, got %v", cmd, err)
		}
	}

	_, err := ValidateAndResolve(ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"./...", ";touch"},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedModel,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
	})
	if !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected ErrPolicyDenied for shell arg injection, got %v", err)
	}
}

// Scenario 2: Disallowed commands rejected
func TestPolicyRejectsDisallowedCommands(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	bad := []string{
		"sh -c id",
		"bash -lc env",
		"curl https://example.com",
		"wget https://example.com",
		"python3 -c import_os",
		"rm -rf /tmp/x",
		"cat /etc/passwd",
		"sleep 10",
	}
	for _, cmd := range bad {
		if _, _, err := ParseLegacyVerificationCommand(cmd); !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for disallowed command %q, got %v", cmd, err)
		}
	}

	_, err := ValidateAndResolve(ExecutionRequest{
		Version:       ContractVersion,
		OperationID:   OperationID("shell.exec"),
		WorkDir:       ws,
		WorkspaceRoot: ws,
		TrustClass:    TrustUntrustedRepo,
		NetworkPolicy: NetworkNone,
	})
	if !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected ErrPolicyDenied for unregistered operation_id, got %v", err)
	}
}

// Scenario 3: Dangerous toolchain flags rejected
func TestPolicyRejectsDangerousToolchainFlags(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	cases := []struct {
		op   OperationID
		args []string
	}{
		{OpGoTest, []string{"-exec", "/bin/sh", "./..."}},
		{OpGoTest, []string{"-exec=/bin/sh", "./..."}},
		{OpGoTest, []string{"-toolexec=/bin/sh", "./..."}},
		{OpGoTest, []string{"-vettool=/tmp/evil", "./..."}},
		{OpGoTest, []string{"-modfile=/etc/passwd", "./..."}},
		{OpGoTest, []string{"-overlay=/tmp/ov.json", "./..."}},
		{OpGoTest, []string{"-ldflags=-X main.a=1", "./..."}},
		{OpGoTest, []string{"-o=/tmp/out.test", "./..."}},
		{OpGoVet, []string{"-vettool=/tmp/evil", "./..."}},
		{OpGoBuild, []string{"-toolexec=/bin/sh", "./..."}},
		{OpPythonPytest, []string{"-c", "/etc/evil.ini"}},
		{OpPythonPytest, []string{"--rootdir=/etc"}},
		{OpRustCargoTest, []string{"--manifest-path=/etc/Cargo.toml"}},
		{OpNodeTest, []string{"--eval"}},
	}
	for _, tc := range cases {
		_, err := ValidateAndResolve(ExecutionRequest{
			Version:       ContractVersion,
			OperationID:   tc.op,
			Args:          tc.args,
			WorkDir:       ws,
			WorkspaceRoot: ws,
			TrustClass:    TrustUntrustedModel,
			NetworkPolicy: NetworkNone,
		})
		if !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for %s %v, got %v", tc.op, tc.args, err)
		}
	}
}

// Scenario 4: Path traversal and symlink escape protection
func TestPolicyRejectsPathTraversalAndSymlinkEscapes(t *testing.T) {
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "host_secret.txt")
	if err := os.WriteFile(secretFile, []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")

	// Symlink file pointing outside workspace
	if err := os.Symlink(secretFile, filepath.Join(ws, "escape_file.txt")); err != nil {
		t.Fatal(err)
	}
	// Symlink directory pointing outside workspace
	if err := os.Symlink(outside, filepath.Join(ws, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink pointing outside workspace
	if err := os.Symlink(filepath.Join(outside, "nonexistent"), filepath.Join(ws, "dangling_escape")); err != nil {
		t.Fatal(err)
	}

	escapeTargets := []string{
		"../outside.txt",
		"/etc/passwd",
		"escape_file.txt",
		"escape_dir/new_pwned.txt",
		"dangling_escape",
	}
	for _, target := range escapeTargets {
		if _, _, err := ValidateWorkspaceSubpath(ws, target, false); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for %q, got %v", target, err)
		}
		_, err := ValidateAndResolve(ExecutionRequest{
			Version:       ContractVersion,
			OperationID:   OpFSFileExists,
			Args:          []string{target},
			WorkDir:       ws,
			WorkspaceRoot: ws,
			TrustClass:    TrustUntrustedRepo,
			NetworkPolicy: NetworkNone,
		})
		if !errors.Is(err, ErrPathTraversal) && !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPathTraversal/ErrPolicyDenied for fs.file_exists %q, got %v", target, err)
		}
	}

	// WorkDir outside WorkspaceRoot or symlink escaping WorkDir
	if _, _, _, err := ValidateWorkspacePath(ws, outside); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for WorkDir outside WorkspaceRoot, got %v", err)
	}
	if _, _, _, err := ValidateWorkspacePath(ws, filepath.Join(ws, "escape_dir")); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for symlinked WorkDir outside WorkspaceRoot, got %v", err)
	}
}

// Scenario 5: Environment variable injection & credential scrubbing
func TestSanitizedEnvRejectsSecretsAndPreservesMinimalRuntime(t *testing.T) {
	t.Setenv("HAISE_AUTH_TOKEN", "super-secret-haise-token")
	t.Setenv("OPENAI_API_KEY", "sk-secret-openai-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")

	envList, err := BuildSanitizedEnv(map[string]string{"NO_COLOR": "1"})
	if err != nil {
		t.Fatalf("expected allowed override NO_COLOR to succeed, got %v", err)
	}
	joined := strings.Join(envList, "\n")
	for _, needle := range []string{"super-secret-haise-token", "sk-secret-openai-key", "aws-secret", "HAISE_AUTH_TOKEN", "OPENAI_API_KEY"} {
		if strings.Contains(joined, needle) {
			t.Fatalf("sanitized env leaked host secret %q: %s", needle, joined)
		}
	}
	if !strings.Contains(joined, "NO_COLOR=1") || !strings.Contains(joined, "GOFLAGS=-buildvcs=false") {
		t.Fatalf("expected sanitized runtime env keys, got: %s", joined)
	}

	for _, badKey := range []string{"LD_PRELOAD", "PATH", "HOME", "GOFLAGS", "HAISE_AUTH_TOKEN", "OPENAI_API_KEY", "PYTHONPATH"} {
		if _, err := BuildSanitizedEnv(map[string]string{badKey: "evil"}); !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for env override %q, got %v", badKey, err)
		}
	}
}

// Scenario 6: Provider credential scoping
func TestProviderEnvScoping(t *testing.T) {
	hostEnv := []string{
		"PATH=/usr/bin",
		"HOME=/home/test",
		"HAISE_AUTH_TOKEN=haise-admin-secret",
		"AWS_SECRET_ACCESS_KEY=aws-secret",
		"OPENAI_API_KEY=codex-secret",
		"CODEX_API_KEY=codex-alt-secret",
		"GEMINI_API_KEY=agy-secret",
		"GITHUB_TOKEN=gh-secret",
	}

	codexEnv := strings.Join(BuildProviderEnv("cli-codex", hostEnv), "\n")
	if !strings.Contains(codexEnv, "OPENAI_API_KEY=codex-secret") || !strings.Contains(codexEnv, "CODEX_API_KEY=codex-alt-secret") {
		t.Fatalf("expected cli-codex to keep codex keys, got %s", codexEnv)
	}
	for _, forbidden := range []string{"HAISE_AUTH_TOKEN", "AWS_SECRET_ACCESS_KEY", "GEMINI_API_KEY", "GITHUB_TOKEN"} {
		if strings.Contains(codexEnv, forbidden) {
			t.Fatalf("cli-codex leaked foreign credential %q: %s", forbidden, codexEnv)
		}
	}

	agyEnv := strings.Join(BuildProviderEnv("cli-antigravity", hostEnv), "\n")
	if !strings.Contains(agyEnv, "GEMINI_API_KEY=agy-secret") {
		t.Fatalf("expected cli-antigravity to keep GEMINI_API_KEY")
	}
	if strings.Contains(agyEnv, "OPENAI_API_KEY") || strings.Contains(agyEnv, "GITHUB_TOKEN") || strings.Contains(agyEnv, "HAISE_AUTH_TOKEN") {
		t.Fatalf("cli-antigravity leaked foreign credential: %s", agyEnv)
	}

	copilotEnv := strings.Join(BuildProviderEnv("cli-copilot", hostEnv), "\n")
	if !strings.Contains(copilotEnv, "GITHUB_TOKEN=gh-secret") {
		t.Fatalf("expected cli-copilot to keep GITHUB_TOKEN")
	}
	if strings.Contains(copilotEnv, "OPENAI_API_KEY") || strings.Contains(copilotEnv, "GEMINI_API_KEY") || strings.Contains(copilotEnv, "HAISE_AUTH_TOKEN") {
		t.Fatalf("cli-copilot leaked foreign credential: %s", copilotEnv)
	}
}

// Scenario 7: Untrusted callers cannot reach fixture backend or OpFixtureExec
func TestUntrustedCannotSelectFixtureBackendOrOp(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	runner := NewDefaultRunner()
	ctx := context.Background()

	for _, tc := range []TrustClass{TrustUntrustedModel, TrustUntrustedRepo, TrustTrustedInternal} {
		res, err := runner.Run(ctx, ExecutionRequest{
			Version:          ContractVersion,
			OperationID:      OpGoTest,
			Args:             []string{"./..."},
			WorkDir:          ws,
			WorkspaceRoot:    ws,
			TrustClass:       tc,
			PreferredBackend: BackendFixture,
			NetworkPolicy:    NetworkNone,
		})
		if !errors.Is(err, ErrPolicyDenied) || res == nil || !res.Blocked {
			t.Fatalf("expected ErrPolicyDenied & Blocked for trust=%s selecting BackendFixture, got res=%+v err=%v", tc, res, err)
		}
	}

	// Direct TrustedFixtureBackend.Execute defense-in-depth check
	fb := NewTrustedFixtureBackend()
	_, err := fb.Execute(ctx, &ResolvedExecution{
		OperationID: OpGoTest,
		TrustClass:  TrustUntrustedModel,
	})
	if !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected direct TrustedFixtureBackend refusal for untrusted caller, got %v", err)
	}
}

// Scenario 8: Untrusted callers require NetworkNone
func TestUntrustedRequiresNetworkNone(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	for _, tc := range []TrustClass{TrustUntrustedModel, TrustUntrustedRepo} {
		_, err := ValidateAndResolve(ExecutionRequest{
			Version:       ContractVersion,
			OperationID:   OpGoTest,
			Args:          []string{"./..."},
			WorkDir:       ws,
			WorkspaceRoot: ws,
			TrustClass:    tc,
			NetworkPolicy: NetworkLoopbackOnly,
		})
		if !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for %s with NetworkLoopbackOnly, got %v", tc, err)
		}
	}
}

// Scenario 9: Fail closed when zero sandbox backends are available (never fall back to host)
func TestFailClosedWhenNoSandboxBackendAvailable(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestShouldNotRun(t *testing.T) { t.Fatal(\"executed on host!\") }\n")
	runner := NewRunnerWithBackends(
		&UnavailableBackend{Reason: "docker unavailable"},
		&UnavailableBackend{Reason: "linux-ns disabled"},
	)

	res, err := runner.Run(context.Background(), ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"./..."},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedRepo,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
	})
	if !errors.Is(err, ErrSandboxBlocker) {
		t.Fatalf("expected ErrSandboxBlocker when no sandbox available, got %v", err)
	}
	if res == nil || !res.Blocked || res.Backend != BackendUnavailable {
		t.Fatalf("expected Blocked=true Backend=unavailable, got %+v", res)
	}
}

// Scenario 10: DockerSandboxBackend probes truthfully and fails closed when local OCI image missing
func TestDockerSandboxBackendFailClosedWhenImageMissing(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	t.Setenv(EnvDockerSandboxImage, "")
	dockerNoCfg := NewDockerSandboxBackend("")
	st := dockerNoCfg.Probe(context.Background())
	if st.Available || st.Readiness != "SANDBOX_BLOCKER" {
		t.Fatalf("expected docker without image to report SANDBOX_BLOCKER, got %+v", st)
	}

	dockerMissingImg := NewDockerSandboxBackend("haise-nonexistent-local-image:p25")
	st2 := dockerMissingImg.Probe(context.Background())
	if st2.Available || st2.Readiness != "SANDBOX_BLOCKER" {
		t.Fatalf("expected docker with nonexistent local image to report SANDBOX_BLOCKER, got %+v", st2)
	}

	runner := NewRunnerWithBackends(dockerMissingImg, NewLinuxNamespaceBackend())
	res, err := runner.Run(context.Background(), ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"./..."},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedRepo,
		PreferredBackend:  BackendDocker,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
	})
	if !errors.Is(err, ErrSandboxBlocker) || res == nil || !res.Blocked {
		t.Fatalf("expected explicit BackendDocker without image to fail closed with SANDBOX_BLOCKER, got res=%+v err=%v", res, err)
	}
}

// Scenario 11: Real OS-level isolation verification inside LinuxNamespaceBackend
func TestLinuxNamespaceSandboxRealIsolation(t *testing.T) {
	ns := NewLinuxNamespaceBackend()
	st := ns.Probe(context.Background())
	if !st.Available || st.Readiness != "READY" {
		t.Fatalf("expected LinuxNamespaceBackend READY on devbox, got %+v", st)
	}

	t.Setenv("HAISE_CANARY_SECRET", "canary-leak-12345")
	t.Setenv("HAISE_AUTH_TOKEN", "haise-token-leak-999")
	t.Setenv("OPENAI_API_KEY", "sk-leak-999")

	testSrc := `package sbxtest

import (
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSandboxIsolationInvariants(t *testing.T) {
	if uid := os.Getuid(); uid != 65534 {
		t.Fatalf("expected non-root uid 65534 inside linux-ns, got %d", uid)
	}
	if gid := os.Getgid(); gid != 65534 {
		t.Fatalf("expected non-root gid 65534 inside linux-ns, got %d", gid)
	}
	statusBytes, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatalf("read /proc/self/status failed: %v", err)
	}
	statusStr := string(statusBytes)
	if !strings.Contains(statusStr, "NoNewPrivs:\t1") {
		t.Fatalf("expected NoNewPrivs=1 in /proc/self/status:\n%s", statusStr)
	}
	if !strings.Contains(statusStr, "CapEff:\t0000000000000000") {
		t.Fatalf("expected zero CapEff in /proc/self/status:\n%s", statusStr)
	}
	for _, secretEnv := range []string{"HAISE_CANARY_SECRET", "HAISE_AUTH_TOKEN", "OPENAI_API_KEY", "OLDPWD"} {
		if v, ok := os.LookupEnv(secretEnv); ok {
			t.Fatalf("forbidden env %s leaked into sandbox: %q", secretEnv, v)
		}
	}
	for _, hostPath := range []string{"/home/antigravity", "/opt/antigravity", "/var/run/docker.sock", "/etc/passwd"} {
		if _, err := os.Stat(hostPath); err == nil {
			t.Fatalf("host path %s is unexpectedly visible inside pivot_root sandbox", hostPath)
		}
	}
	if err := os.WriteFile("/workspace/escape_write.txt", []byte("fail"), 0o644); err == nil {
		t.Fatalf("expected read-only /workspace write to fail")
	}
	if conn, err := net.DialTimeout("tcp", "192.0.2.1:80", 300*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("expected external network connect to fail under CLONE_NEWNET")
	}
}
`
	ws := initGoSampleWorkspace(t, testSrc)
	runner := NewDefaultRunner()
	res, err := runner.Run(context.Background(), ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"-v", "./..."},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedModel,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
		Timeout:           60 * time.Second,
	})
	if err != nil || res == nil || res.ExitCode != 0 || res.Backend != BackendLinuxNS {
		t.Fatalf("live linux-ns isolation test failed: res=%+v err=%v", res, err)
	}
}

// Scenario 12: Timeout kills entire process tree inside LinuxNamespaceBackend
func TestLinuxNamespaceTimeoutKillsChildTree(t *testing.T) {
	testSrc := `package sbxtest

import (
	"os/exec"
	"testing"
)

func TestSpawnSlowChild(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	_ = cmd.Wait()
}
`
	ws := initGoSampleWorkspace(t, testSrc)
	runner := NewDefaultRunner()
	res, err := runner.Run(context.Background(), ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"./..."},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedRepo,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
		Timeout:           1500 * time.Millisecond,
	})
	if !errors.Is(err, ErrExecTimeout) || res == nil || !res.TimedOut {
		t.Fatalf("expected ErrExecTimeout & TimedOut=true inside linux-ns, got res=%+v err=%v", res, err)
	}
}

// Scenario 13: Bounded stdout/stderr truncation inside LinuxNamespaceBackend
func TestLinuxNamespaceBoundedOutputTruncation(t *testing.T) {
	testSrc := fmt.Sprintf(`package sbxtest

import (
	"fmt"
	"strings"
	"testing"
)

func TestNoisyOutput(t *testing.T) {
	fmt.Println(strings.Repeat("A", %d))
}
`, 32*1024)
	ws := initGoSampleWorkspace(t, testSrc)
	runner := NewDefaultRunner()
	res, err := runner.Run(context.Background(), ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"-v", "./..."},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedRepo,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
		MaxOutputBytes:    512,
		Timeout:           30 * time.Second,
	})
	if err != nil || res == nil {
		t.Fatalf("expected noisy test to succeed with truncated output, got res=%+v err=%v", res, err)
	}
	if !res.StdoutTruncated || !strings.Contains(res.Stdout, "...[truncated]...") || len(res.Stdout) > 600 {
		t.Fatalf("expected StdoutTruncated=true and bounded output, got truncated=%v len=%d", res.StdoutTruncated, len(res.Stdout))
	}
}

// Scenario 14: Canonical SpecSHA256 determinism and tamper sensitivity
func TestCanonicalSpecSHA256Determinism(t *testing.T) {
	ws := initGoSampleWorkspace(t, "package sbxtest\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	reqA := ExecutionRequest{
		Version:           ContractVersion,
		OperationID:       OpGoTest,
		Args:              []string{"-v", "./..."},
		WorkDir:           ws,
		WorkspaceRoot:     ws,
		TrustClass:        TrustUntrustedModel,
		NetworkPolicy:     NetworkNone,
		ReadOnlyWorkspace: true,
		Timeout:           20 * time.Second,
	}
	res1, err := ValidateAndResolve(reqA)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := ValidateAndResolve(reqA)
	if err != nil {
		t.Fatal(err)
	}
	if res1.SpecSHA256 == "" || res1.SpecSHA256 != res2.SpecSHA256 {
		t.Fatalf("expected deterministic non-empty SpecSHA256, got %q vs %q", res1.SpecSHA256, res2.SpecSHA256)
	}

	reqChanged := reqA
	reqChanged.ReadOnlyWorkspace = false
	res3, err := ValidateAndResolve(reqChanged)
	if err != nil {
		t.Fatal(err)
	}
	if res3.SpecSHA256 == res1.SpecSHA256 {
		t.Fatalf("expected SpecSHA256 to change when ReadOnlyWorkspace changes")
	}
}

func TestLinuxNamespaceProbeReportsPerProcessLimitScopeAndSymlinkCacheRejected(t *testing.T) {
	ctx := context.Background()
	ns := NewLinuxNamespaceBackend()
	st := ns.Probe(ctx)
	if !st.Available || st.AggregateLimitsEnforced || !strings.Contains(st.LimitScopeNote, "per-process prlimit") {
		t.Fatalf("unexpected linux-ns Probe limit metadata: %+v", st)
	}

	tmpCacheRoot := t.TempDir()
	outside := t.TempDir()
	linkCache := filepath.Join(tmpCacheRoot, "haise")
	if err := os.Symlink(outside, linkCache); err != nil {
		t.Fatal(err)
	}
	if isOwnedRealDir(linkCache) {
		t.Fatalf("expected symlinked cache parent %s to be rejected by isOwnedRealDir", linkCache)
	}
}
