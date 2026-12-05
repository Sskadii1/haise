package execsec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultExecTimeout    = 60 * time.Second
	maxExecTimeout        = 15 * time.Minute
	defaultMaxOutputBytes = 32 * 1024
	maxAllowedOutputBytes = 1024 * 1024
	defaultMemLimitBytes  = int64(2) << 30 // 2 GiB RLIMIT_DATA
	defaultCPULimitSecs   = int64(120)
	defaultFSizeLimit     = int64(128) << 20 // 128 MiB RLIMIT_FSIZE (fits -race test binaries)
	defaultMaxOpenFiles   = int64(256)
)

var allowedUntrustedEnvOverrides = map[string]bool{
	"NO_COLOR": true,
	"TZ":       true,
}

var providerEnvCredentialMap = map[string][]string{
	"cli-codex":       {"OPENAI_API_KEY", "CODEX_API_KEY"},
	"cli-antigravity": {"ANTIGRAVITY_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"},
	"cli-copilot":     {"GITHUB_TOKEN", "GH_TOKEN", "COPILOT_GITHUB_TOKEN"},
}

var baseProviderEnvKeys = map[string]bool{
	"PATH":            true,
	"HOME":            true,
	"TMPDIR":          true,
	"TMP":             true,
	"TEMP":            true,
	"USER":            true,
	"LANG":            true,
	"LC_ALL":          true,
	"TERM":            true,
	"SSL_CERT_FILE":   true,
	"SSL_CERT_DIR":    true,
	"XDG_CONFIG_HOME": true,
	"XDG_STATE_HOME":  true,
	"XDG_DATA_HOME":   true,
	"XDG_CACHE_HOME":  true,
}

// ValidateWorkspacePath canonicalizes workspaceRoot and workDir via EvalSymlinks and rejects any escape outside workspaceRoot.
func ValidateWorkspacePath(workspaceRoot, workDir string) (canonRoot string, canonWork string, subDir string, err error) {
	if strings.TrimSpace(workspaceRoot) == "" {
		return "", "", "", fmt.Errorf("%w: workspace_root is required", ErrPolicyDenied)
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %w: invalid workspace_root: %v", ErrPolicyDenied, ErrPathTraversal, err)
	}
	infoRoot, err := os.Stat(absRoot)
	if err != nil || !infoRoot.IsDir() {
		return "", "", "", fmt.Errorf("%w: workspace_root %q does not exist or is not a directory", ErrPolicyDenied, workspaceRoot)
	}
	canonRoot, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %w: cannot resolve workspace_root: %v", ErrPolicyDenied, ErrPathTraversal, err)
	}

	targetWork := workDir
	if strings.TrimSpace(targetWork) == "" {
		targetWork = canonRoot
	}
	absWork, err := filepath.Abs(targetWork)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %w: invalid work_dir: %v", ErrPolicyDenied, ErrPathTraversal, err)
	}
	infoWork, err := os.Stat(absWork)
	if err != nil || !infoWork.IsDir() {
		return "", "", "", fmt.Errorf("%w: work_dir %q does not exist or is not a directory", ErrPolicyDenied, workDir)
	}
	canonWork, err = filepath.EvalSymlinks(absWork)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %w: cannot resolve work_dir: %v", ErrPolicyDenied, ErrPathTraversal, err)
	}
	rel, err := filepath.Rel(canonRoot, canonWork)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", "", fmt.Errorf("%w: %w: work_dir %q escapes workspace_root %q", ErrPolicyDenied, ErrPathTraversal, canonWork, canonRoot)
	}
	return canonRoot, canonWork, filepath.ToSlash(rel), nil
}

// ValidateWorkspaceSubpath verifies a workspace-relative path (existing or to-be-created) never escapes workspaceRoot, including via symlinks or intermediate directory symlinks.
func ValidateWorkspaceSubpath(workspaceRoot, candidate string, allowDot bool) (canonTarget string, relClean string, err error) {
	if err := validateSafeRelPathSyntax(candidate, allowDot); err != nil {
		return "", "", err
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w: invalid workspace root", ErrPolicyDenied, ErrPathTraversal)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w: invalid workspace root", ErrPolicyDenied, ErrPathTraversal)
	}

	cleanRel := filepath.Clean(candidate)
	if cleanRel == "." {
		return canonRoot, ".", nil
	}

	// Walk every existing prefix component to catch both directory symlinks and dangling symlinks.
	parts := strings.Split(cleanRel, string(filepath.Separator))
	cur := canonRoot
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", "", fmt.Errorf("%w: %w: path traversal component %q", ErrPolicyDenied, ErrPathTraversal, candidate)
		}
		next := filepath.Join(cur, part)
		fi, statErr := os.Lstat(next)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				// No deeper path exists on disk yet; verify deepest existing prefix stays inside root.
				canonCur, err := filepath.EvalSymlinks(cur)
				if err != nil || !isWithinBase(canonRoot, canonCur) {
					return "", "", fmt.Errorf("%w: %w: symlink prefix escapes workspace for %q", ErrPolicyDenied, ErrPathTraversal, candidate)
				}
				rem := filepath.Join(parts[i:]...)
				return filepath.Join(canonCur, rem), filepath.ToSlash(cleanRel), nil
			}
			return "", "", fmt.Errorf("%w: %w: lstat %q: %v", ErrPolicyDenied, ErrPathTraversal, candidate, statErr)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, evalErr := filepath.EvalSymlinks(next)
			if evalErr != nil {
				return "", "", fmt.Errorf("%w: %w: dangling or unresolvable symlink %q", ErrPolicyDenied, ErrPathTraversal, candidate)
			}
			if !isWithinBase(canonRoot, resolved) {
				return "", "", fmt.Errorf("%w: %w: symlink %q escapes workspace root", ErrPolicyDenied, ErrPathTraversal, candidate)
			}
			cur = resolved
			continue
		}
		cur = next
	}

	canonFinal, err := filepath.EvalSymlinks(cur)
	if err != nil || !isWithinBase(canonRoot, canonFinal) {
		return "", "", fmt.Errorf("%w: %w: resolved path escapes workspace root for %q", ErrPolicyDenied, ErrPathTraversal, candidate)
	}
	return canonFinal, filepath.ToSlash(cleanRel), nil
}

func isWithinBase(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// BuildSanitizedEnv creates a minimal deterministic environment for sandboxed execution with zero host secrets.
func BuildSanitizedEnv(overrides map[string]string) ([]string, error) {
	base := map[string]string{
		"PATH":                    "/usr/local/go/bin:/usr/bin:/bin:/opt/cargo/bin:/opt/nvm/current/bin:/opt/pyenv/shims",
		"HOME":                    "/tmp",
		"TMPDIR":                  "/tmp",
		"TMP":                     "/tmp",
		"TEMP":                    "/tmp",
		"LANG":                    "C.UTF-8",
		"LC_ALL":                  "C.UTF-8",
		"GIT_TERMINAL_PROMPT":     "0",
		"GOTOOLCHAIN":             "local",
		"GOFLAGS":                 "-buildvcs=false",
		"GOPROXY":                 "off",
		"GOSUMDB":                 "off",
		"GOCACHE":                 "/tmp/gocache",
		"GOPATH":                  "/tmp/gopath",
		"GOMODCACHE":              "/go/pkg/mod",
		"PYTHONDONTWRITEBYTECODE": "1",
	}
	if _, err := os.Stat("/go"); err != nil {
		delete(base, "GOMODCACHE")
	}
	for k, v := range overrides {
		if !allowedUntrustedEnvOverrides[k] {
			return nil, fmt.Errorf("%w: env override %q is forbidden", ErrPolicyDenied, k)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return nil, fmt.Errorf("%w: invalid control chars in env override %q", ErrPolicyDenied, k)
		}
		base[k] = v
	}
	keys := make([]string, 0, len(base))
	for k := range base {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+base[k])
	}
	return out, nil
}

// BuildProviderEnv constructs a scoped host environment for a CLI intelligence provider containing only base runtime keys plus credentials explicitly belonging to providerID.
func BuildProviderEnv(providerID string, hostEnv []string) []string {
	allowedCreds := make(map[string]bool)
	for _, k := range providerEnvCredentialMap[providerID] {
		allowedCreds[k] = true
	}
	var filtered []string
	for _, entry := range hostEnv {
		idx := strings.IndexByte(entry, '=')
		if idx <= 0 {
			continue
		}
		k := entry[:idx]
		if baseProviderEnvKeys[k] || allowedCreds[k] {
			filtered = append(filtered, entry)
		}
	}
	filtered = append(filtered, "GIT_TERMINAL_PROMPT=0", "HAISE_PROVIDER_SCOPED=1")
	sort.Strings(filtered)
	return filtered
}

// ValidateAndResolve verifies a structured haise.exec.v1 ExecutionRequest and emits an immutable ResolvedExecution.
func ValidateAndResolve(req ExecutionRequest) (*ResolvedExecution, error) {
	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = ContractVersion
	}
	if version != ContractVersion {
		return nil, fmt.Errorf("%w: unsupported execution contract version %q", ErrPolicyDenied, version)
	}

	switch req.TrustClass {
	case TrustUntrustedModel, TrustUntrustedRepo, TrustTrustedInternal, TrustSyntheticFixture:
	default:
		return nil, fmt.Errorf("%w: invalid or missing trust_class %q", ErrPolicyDenied, req.TrustClass)
	}

	netPolicy := req.NetworkPolicy
	if netPolicy == "" {
		netPolicy = NetworkNone
	}
	if netPolicy != NetworkNone && netPolicy != NetworkLoopbackOnly {
		return nil, fmt.Errorf("%w: invalid network_policy %q", ErrPolicyDenied, netPolicy)
	}
	if (req.TrustClass == TrustUntrustedModel || req.TrustClass == TrustUntrustedRepo) && netPolicy != NetworkNone {
		return nil, fmt.Errorf("%w: untrusted trust_class %q requires network_policy=none", ErrPolicyDenied, req.TrustClass)
	}

	if req.PreferredBackend == BackendUnavailable {
		return nil, fmt.Errorf("%w: preferred backend marked unavailable", ErrSandboxBlocker)
	}

	tmpl, ok := LookupOperation(req.OperationID)
	if !ok {
		return nil, fmt.Errorf("%w: operation %q is not registered in allowlist", ErrPolicyDenied, req.OperationID)
	}

	if tmpl.FixtureOnly {
		if req.TrustClass != TrustSyntheticFixture || req.PreferredBackend != BackendFixture {
			return nil, fmt.Errorf("%w: operation %q requires trust_class=synthetic_fixture and preferred_backend=fixture", ErrPolicyDenied, req.OperationID)
		}
	}
	if req.PreferredBackend == BackendFixture && req.TrustClass != TrustSyntheticFixture {
		return nil, fmt.Errorf("%w: fixture backend is forbidden for trust_class=%q", ErrPolicyDenied, req.TrustClass)
	}

	canonRoot, canonWork, subDir, err := ValidateWorkspacePath(req.WorkspaceRoot, req.WorkDir)
	if err != nil {
		return nil, err
	}

	if err := validateOperationArgs(req.OperationID, req.Args, canonRoot); err != nil {
		return nil, err
	}

	execPath, err := resolveTemplateExecutable(tmpl)
	if err != nil {
		return nil, err
	}

	envList, err := BuildSanitizedEnv(req.EnvOverrides)
	if err != nil {
		return nil, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}
	if timeout > maxExecTimeout {
		timeout = maxExecTimeout
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultMaxOutputBytes
	}
	if maxOut > maxAllowedOutputBytes {
		maxOut = maxAllowedOutputBytes
	}
	memLimit := req.MemoryLimitBytes
	if memLimit <= 0 {
		memLimit = defaultMemLimitBytes
	}
	cpuLimit := req.CPUQuotaSeconds
	if cpuLimit <= 0 {
		cpuLimit = defaultCPULimitSecs
	}
	fsizeLimit := req.FileSizeLimitBytes
	if fsizeLimit <= 0 {
		fsizeLimit = defaultFSizeLimit
	}
	nofile := req.MaxOpenFiles
	if nofile <= 0 {
		nofile = defaultMaxOpenFiles
	}

	pidsLimit := req.PIDsLimit
	if pidsLimit <= 0 {
		pidsLimit = 128
	}

	argv := make([]string, 0, len(tmpl.FixedArgs)+len(req.Args))
	argv = append(argv, tmpl.FixedArgs...)
	argv = append(argv, req.Args...)

	displayParts := make([]string, 0, 1+len(argv))
	displayParts = append(displayParts, tmpl.Binary)
	displayParts = append(displayParts, argv...)
	displayCmd := strings.Join(displayParts, " ")

	resolved := &ResolvedExecution{
		Version:                version,
		OperationID:            req.OperationID,
		DisplayCommand:         displayCmd,
		Executable:             execPath,
		Argv:                   argv,
		WorkDir:                canonWork,
		WorkspaceRoot:          canonRoot,
		WorkSubdir:             subDir,
		TrustClass:             req.TrustClass,
		NetworkPolicy:          netPolicy,
		ReadOnlyWorkspace:      req.ReadOnlyWorkspace,
		RequireAggregateLimits: req.RequireAggregateLimits,
		Timeout:                timeout,
		MaxOutputBytes:         maxOut,
		MemoryLimitBytes:       memLimit,
		CPUQuotaSeconds:        cpuLimit,
		FileSizeLimitBytes:     fsizeLimit,
		MaxOpenFiles:           nofile,
		PIDsLimit:              pidsLimit,
		AllowNonZero:           req.AllowNonZero,
		Env:                    envList,
		FixtureHandler:         req.FixtureHandler,
	}
	resolved.SpecSHA256 = computeSpecSHA256(resolved)
	return resolved, nil
}

func computeSpecSHA256(r *ResolvedExecution) string {
	canon := struct {
		Version           string        `json:"version"`
		OperationID       OperationID   `json:"operation_id"`
		Executable        string        `json:"executable"`
		Argv              []string      `json:"argv"`
		WorkDir           string        `json:"work_dir"`
		WorkspaceRoot     string        `json:"workspace_root"`
		TrustClass        TrustClass    `json:"trust_class"`
		NetworkPolicy     NetworkPolicy `json:"network_policy"`
		ReadOnlyWorkspace bool          `json:"read_only_workspace"`
		TimeoutMs         int64         `json:"timeout_ms"`
		MaxOutputBytes    int           `json:"max_output_bytes"`
		MemoryLimitBytes  int64         `json:"memory_limit_bytes"`
		CPUQuotaSeconds   int64         `json:"cpu_quota_seconds"`
		FileSizeLimit     int64         `json:"file_size_limit_bytes"`
		MaxOpenFiles      int64         `json:"max_open_files"`
	}{
		Version:           r.Version,
		OperationID:       r.OperationID,
		Executable:        r.Executable,
		Argv:              r.Argv,
		WorkDir:           r.WorkDir,
		WorkspaceRoot:     r.WorkspaceRoot,
		TrustClass:        r.TrustClass,
		NetworkPolicy:     r.NetworkPolicy,
		ReadOnlyWorkspace: r.ReadOnlyWorkspace,
		TimeoutMs:         r.Timeout.Milliseconds(),
		MaxOutputBytes:    r.MaxOutputBytes,
		MemoryLimitBytes:  r.MemoryLimitBytes,
		CPUQuotaSeconds:   r.CPUQuotaSeconds,
		FileSizeLimit:     r.FileSizeLimitBytes,
		MaxOpenFiles:      r.MaxOpenFiles,
	}
	b, _ := json.Marshal(canon)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
