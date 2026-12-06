package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/mast"
	"github.com/Sskadii1/haise/internal/provider"
	"github.com/Sskadii1/haise/internal/store"
)

var (
	ErrUnauthorizedArtifactExtraction = errors.New("UNAUTHORIZED_ARTIFACT_EXTRACTION")
)

// CandidateManager coordinates private per-parent git candidate repos, isolated child worktrees,
// deterministic dependency candidate bases, and immutable artifact extraction without touching user main.
type CandidateManager struct {
	dataDir string
	mu      sync.Mutex
	locks   map[string]*sync.Mutex
}

// NewCandidateManager initializes a CandidateManager under dataDir.
func NewCandidateManager(dataDir string) *CandidateManager {
	return &CandidateManager{
		dataDir: dataDir,
		locks:   make(map[string]*sync.Mutex),
	}
}

func (m *CandidateManager) parentMutex(parentID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lk, ok := m.locks[parentID]
	if !ok {
		lk = &sync.Mutex{}
		m.locks[parentID] = lk
	}
	return lk
}

func (m *CandidateManager) CandidateRepoPath(parentID string) string {
	return filepath.Join(m.dataDir, "candidates", parentID, "repo")
}

// EnsureCandidateRepo initializes a private cloned candidate repo pinned at baselineSHA, isolated from proj.RepoPath.
func (m *CandidateManager) EnsureCandidateRepo(ctx context.Context, userRepoPath, parentID, baselineSHA string) (string, error) {
	if _, _, _, err := execsec.ValidateWorkspacePath(userRepoPath, userRepoPath); err != nil {
		return "", fmt.Errorf("invalid project repo root: %w", err)
	}
	lk := m.parentMutex(parentID)
	lk.Lock()
	defer lk.Unlock()

	candRepo := m.CandidateRepoPath(parentID)
	gitDir := filepath.Join(candRepo, ".git")
	if _, err := os.Stat(gitDir); errors.Is(err, os.ErrNotExist) {
		parentDir := filepath.Dir(candRepo)
		if err := os.MkdirAll(parentDir, 0o700); err != nil {
			return "", fmt.Errorf("mkdir candidate parent: %w", err)
		}
		if out, err := provider.NewHardenedGitCmd(ctx, "", "clone", "--no-hardlinks", "--quiet", "--", userRepoPath, candRepo).CombinedOutput(); err != nil {
			return "", fmt.Errorf("git clone candidate repo failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = provider.NewHardenedGitCmd(ctx, candRepo, "config", "user.name", "HAISE Candidate").Run()
		_ = provider.NewHardenedGitCmd(ctx, candRepo, "config", "user.email", "haise-candidate@local").Run()
		if out, err := provider.NewHardenedGitCmd(ctx, candRepo, "checkout", "--detach", "--quiet", baselineSHA).CombinedOutput(); err != nil {
			return "", fmt.Errorf("checkout baseline %s in candidate repo: %v (%s)", baselineSHA, err, strings.TrimSpace(string(out)))
		}
	}
	return candRepo, nil
}

// topoDependencyChain returns transitive dependency child IDs sorted in deterministic topological order.
func topoDependencyChain(targetID string, byID map[string]domain.ChildTask) ([]string, error) {
	visited := make(map[string]int) // 0=unvisited, 1=visiting, 2=done
	var order []string
	var visit func(id string) error
	visit = func(id string) error {
		switch visited[id] {
		case 1:
			return fmt.Errorf("%w: dependency cycle at %s", store.ErrDependencyCycle, id)
		case 2:
			return nil
		}
		c, ok := byID[id]
		if !ok {
			return fmt.Errorf("%w: missing dependency child %s", store.ErrMissingDependency, id)
		}
		visited[id] = 1
		deps := append([]string{}, c.Dependencies...)
		sort.Strings(deps)
		for _, dep := range deps {
			if err := visit(dep); err != nil {
				return err
			}
		}
		visited[id] = 2
		if id != targetID {
			order = append(order, id)
		}
		return nil
	}
	if err := visit(targetID); err != nil {
		return nil, err
	}
	return order, nil
}

// EnsureDependencyBaseCommit resolves or constructs the deterministic dependency candidate base commit inside
// the private per-parent candidate repository (never reading directly from userRepoPath after initial clone).
func (m *CandidateManager) EnsureDependencyBaseCommit(
	ctx context.Context,
	userRepoPath string,
	parentTaskID string,
	child domain.ChildTask,
	attemptNum int,
	byChildID map[string]domain.ChildTask,
	artifactPathsByChildID map[string]string,
) (candRepo string, candBaseSHA string, depRefs []domain.DependencyArtifactRef, conflict *domain.ConflictReport, err error) {
	candRepo, err = m.EnsureCandidateRepo(ctx, userRepoPath, parentTaskID, child.BaselineCommit)
	if err != nil {
		return "", "", nil, nil, err
	}

	lk := m.parentMutex(parentIDKey(parentTaskID))
	lk.Lock()
	defer lk.Unlock()

	candBaseSHA = child.BaselineCommit
	if len(child.Dependencies) > 0 {
		chain, err := topoDependencyChain(child.ID, byChildID)
		if err != nil {
			return "", "", nil, nil, err
		}
		h := sha256.New()
		_, _ = h.Write([]byte(child.BaselineCommit))
		for _, depID := range chain {
			dep := byChildID[depID]
			if dep.State != domain.ChildCompleted {
				return "", "", nil, nil, fmt.Errorf("%w: dependency %s (%s) is %s, expected COMPLETED", store.ErrMissingDependency, dep.ID, dep.PlanTaskID, dep.State)
			}
			_, _ = h.Write([]byte("|" + depID + ":" + dep.ArtifactHash + ":" + dep.DiffHash))
			depRefs = append(depRefs, domain.DependencyArtifactRef{
				ChildTaskID:      dep.ID,
				PlanTaskID:       dep.PlanTaskID,
				ArtifactHash:     dep.ArtifactHash,
				DiffHash:         dep.DiffHash,
				IntegratedCommit: dep.IntegratedCommit,
			})
		}
		key := hex.EncodeToString(h.Sum(nil))[:16]
		refName := "refs/haise/depbase/" + key
		if revOut, revErr := provider.NewHardenedGitCmd(ctx, candRepo, "rev-parse", "--verify", refName).CombinedOutput(); revErr == nil {
			candBaseSHA = strings.TrimSpace(string(revOut))
		} else {
			asmPath := filepath.Join(m.dataDir, "candidates", parentTaskID, "asm-"+key)
			_ = provider.NewHardenedGitCmd(ctx, candRepo, "worktree", "remove", "--force", asmPath).Run()
			_ = os.RemoveAll(asmPath)
			if out, addErr := provider.NewHardenedGitCmd(ctx, candRepo, "worktree", "add", "--detach", asmPath, child.BaselineCommit).CombinedOutput(); addErr != nil {
				return "", "", nil, nil, fmt.Errorf("git worktree add dep asm failed: %v (%s)", addErr, strings.TrimSpace(string(out)))
			}
			cleanupAsm := func() {
				_ = provider.NewHardenedGitCmd(context.Background(), candRepo, "worktree", "remove", "--force", asmPath).Run()
				_ = provider.NewHardenedGitCmd(context.Background(), candRepo, "worktree", "prune").Run()
				_ = os.RemoveAll(asmPath)
			}

			for _, depID := range chain {
				dep := byChildID[depID]
				artPath := artifactPathsByChildID[depID]
				if artPath == "" {
					artPath = dep.ArtifactID
				}
				if artPath == "" {
					if dep.DiffHash != "" {
						cleanupAsm()
						return "", "", nil, nil, fmt.Errorf("%w: missing immutable artifact path for completed dependency %s", store.ErrInvalidArtifact, dep.PlanTaskID)
					}
					continue
				}
				patchBytes, rErr := readAndVerifyRegularFile(artPath, dep.ArtifactHash)
				if rErr != nil {
					cleanupAsm()
					return "", "", nil, nil, fmt.Errorf("%w: dependency %s artifact invalid: %v", store.ErrInvalidArtifact, dep.PlanTaskID, rErr)
				}
				if len(patchBytes) > 0 {
					if out, apErr := provider.NewHardenedGitCmd(ctx, asmPath, "apply", "--index", "--whitespace=nowarn", artPath).CombinedOutput(); apErr != nil {
						cleanupAsm()
						cr := &domain.ConflictReport{
							ChildTaskID:       child.ID,
							PlanTaskID:        child.PlanTaskID,
							AttemptNumber:     attemptNum,
							Reason:            "dependency_candidate_conflict",
							CompetingChildIDs: []string{depID},
							Details:           fmt.Sprintf("failed applying dependency %s patch while constructing base: %v (%s)", dep.PlanTaskID, apErr, strings.TrimSpace(string(out))),
							DetectedAt:        time.Now().UTC(),
						}
						return "", "", nil, cr, fmt.Errorf("dependency candidate conflict on %s: %s", dep.PlanTaskID, cr.Details)
					}
					if out, cmErr := provider.NewHardenedGitCmd(ctx, asmPath, "commit", "-m", "p3 dep base: "+dep.PlanTaskID).CombinedOutput(); cmErr != nil {
						cleanupAsm()
						return "", "", nil, nil, fmt.Errorf("commit dependency base failed: %v (%s)", cmErr, strings.TrimSpace(string(out)))
					}
				}
			}
			headOut, hErr := provider.NewHardenedGitCmd(ctx, asmPath, "rev-parse", "HEAD").CombinedOutput()
			if hErr != nil {
				cleanupAsm()
				return "", "", nil, nil, fmt.Errorf("rev-parse dep base HEAD failed: %v", hErr)
			}
			candBaseSHA = strings.TrimSpace(string(headOut))
			_ = provider.NewHardenedGitCmd(ctx, candRepo, "update-ref", refName, candBaseSHA).Run()
			cleanupAsm()
		}
	}
	return candRepo, candBaseSHA, depRefs, nil, nil
}

// CreateSourceBundle creates a deterministic git bundle pinned strictly to baseSHA inside the private candidate repo.
func (m *CandidateManager) CreateSourceBundle(ctx context.Context, candRepo, parentTaskID, baseSHA, bundlePath string, maxBytes int64) (string, int64, error) {
	if strings.TrimSpace(baseSHA) == "" {
		return "", 0, errors.New("baseSHA is required for source bundle")
	}
	if err := os.MkdirAll(filepath.Dir(bundlePath), 0o700); err != nil {
		return "", 0, fmt.Errorf("mkdir bundle dir: %w", err)
	}
	lk := m.parentMutex(parentIDKey(parentTaskID))
	lk.Lock()
	defer lk.Unlock()

	if revOut, err := provider.NewHardenedGitCmd(ctx, candRepo, "rev-parse", "--verify", baseSHA).CombinedOutput(); err != nil {
		return "", 0, fmt.Errorf("verify bundle commit %s: %v (%s)", baseSHA, err, strings.TrimSpace(string(revOut)))
	}
	sumRef := sha256.Sum256([]byte(baseSHA + ":" + filepath.Base(bundlePath)))
	tempRef := "refs/haise/bundle/" + hex.EncodeToString(sumRef[:8])
	if out, err := provider.NewHardenedGitCmd(ctx, candRepo, "update-ref", tempRef, baseSHA).CombinedOutput(); err != nil {
		return "", 0, fmt.Errorf("create temp bundle ref: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	defer func() {
		_ = provider.NewHardenedGitCmd(context.Background(), candRepo, "update-ref", "-d", tempRef).Run()
	}()

	_ = os.Remove(bundlePath)
	if out, err := provider.NewHardenedGitCmd(ctx, candRepo, "bundle", "create", bundlePath, tempRef).CombinedOutput(); err != nil {
		return "", 0, fmt.Errorf("git bundle create failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	_ = os.Chmod(bundlePath, 0o600)
	info, err := os.Stat(bundlePath)
	if err != nil {
		return "", 0, err
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		_ = os.Remove(bundlePath)
		return "", 0, fmt.Errorf("source bundle exceeds max_source_bytes (%d > %d)", info.Size(), maxBytes)
	}
	data, err := os.ReadFile(bundlePath)
	if err != nil {
		return "", 0, err
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), info.Size(), nil
}

// ValidatePatchBytesForChild verifies that a candidate patch touches only authorized paths, forbids .git/traversal/symlinks,
// honors ReadOnly execution constraints, and passes MAST test-tampering inspection.
func ValidatePatchBytesForChild(child domain.ChildTask, patchBytes []byte) (changedFiles []string, deletedFiles []string, diffHash string, failCode mast.FailureCode, err error) {
	lines := strings.Split(string(patchBytes), "\n")
	deletedSet := make(map[string]bool)
	changedSet := make(map[string]bool)

	checkUnsafePath := func(raw string) error {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "/dev/null" {
			return nil
		}
		if strings.HasPrefix(trimmed, "/") || strings.ContainsRune(trimmed, '\\') || strings.ContainsRune(trimmed, '\x00') {
			return fmt.Errorf("%w: unsafe patch path %q", execsec.ErrPathTraversal, raw)
		}
		clean := path.Clean(trimmed)
		if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(trimmed, "/../") {
			return fmt.Errorf("%w: traversal segment in patch path %q", execsec.ErrPathTraversal, raw)
		}
		for _, seg := range strings.Split(filepath.ToSlash(clean), "/") {
			if seg == ".git" || seg == ".." {
				return fmt.Errorf("%w: forbidden segment %q in patch path %q", ErrUnauthorizedArtifactExtraction, seg, raw)
			}
		}
		return nil
	}

	var curFile string
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				a := strings.TrimPrefix(parts[2], "a/")
				b := strings.TrimPrefix(parts[3], "b/")
				if e := checkUnsafePath(a); e != nil {
					return nil, nil, "", mast.CodeUnauthorizedScopeChange, e
				}
				if e := checkUnsafePath(b); e != nil {
					return nil, nil, "", mast.CodeUnauthorizedScopeChange, e
				}
				cb := filepath.ToSlash(path.Clean(b))
				if cb != "" && cb != "." {
					changedSet[cb] = true
					curFile = cb
				}
			}
		case strings.HasPrefix(line, "new file mode 120000") || strings.HasPrefix(line, "new mode 120000"):
			return nil, nil, "", mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: symlink creation forbidden in patch (%s)", ErrUnauthorizedArtifactExtraction, curFile)
		case strings.HasPrefix(line, "deleted file mode "):
			if curFile != "" {
				deletedSet[curFile] = true
			}
		case strings.HasPrefix(line, "GIT binary patch"):
			return nil, nil, "", mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: binary git patch forbidden in P4 artifacts", ErrUnauthorizedArtifactExtraction)
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
			if p != "/dev/null" {
				p = strings.TrimPrefix(p, "a/")
				if e := checkUnsafePath(p); e != nil {
					return nil, nil, "", mast.CodeUnauthorizedScopeChange, e
				}
				cp := filepath.ToSlash(path.Clean(p))
				if cp != "" && cp != "." {
					changedSet[cp] = true
				}
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p != "/dev/null" {
				p = strings.TrimPrefix(p, "b/")
				if e := checkUnsafePath(p); e != nil {
					return nil, nil, "", mast.CodeUnauthorizedScopeChange, e
				}
				cp := filepath.ToSlash(path.Clean(p))
				if cp != "" && cp != "." {
					changedSet[cp] = true
				}
			}
		case strings.HasPrefix(line, "rename from ") || strings.HasPrefix(line, "copy from ") || strings.HasPrefix(line, "rename to ") || strings.HasPrefix(line, "copy to "):
			var p string
			for _, pfx := range []string{"rename from ", "copy from ", "rename to ", "copy to "} {
				if strings.HasPrefix(line, pfx) {
					p = strings.TrimSpace(strings.TrimPrefix(line, pfx))
					break
				}
			}
			if e := checkUnsafePath(p); e != nil {
				return nil, nil, "", mast.CodeUnauthorizedScopeChange, e
			}
			cp := filepath.ToSlash(path.Clean(p))
			if cp != "" && cp != "." {
				changedSet[cp] = true
				if strings.HasPrefix(line, "rename from ") {
					deletedSet[cp] = true
				}
			}
		}
	}

	for f := range changedSet {
		changedFiles = append(changedFiles, f)
	}
	sort.Strings(changedFiles)
	for d := range deletedSet {
		deletedFiles = append(deletedFiles, d)
	}
	sort.Strings(deletedFiles)

	if child.ExecutionPermissions.ReadOnly && (len(changedFiles) > 0 || len(strings.TrimSpace(string(patchBytes))) > 0) {
		return nil, nil, "", mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: read-only child %s produced file changes %v", store.ErrUnauthorizedScope, child.PlanTaskID, changedFiles)
	}
	for _, f := range changedFiles {
		if !isPathAuthorized(f, child.AuthorizedScope) {
			return nil, nil, "", mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: file %q outside authorized scope %v", store.ErrUnauthorizedScope, f, child.AuthorizedScope)
		}
	}

	allowTestWrites := child.AssignedWorkerRole == domain.WorkerRoleTestEngineering || hasTestScope(child.AuthorizedScope)
	if tamper := mast.DetectTestTampering(string(patchBytes), deletedFiles, allowTestWrites); tamper.Halted {
		return nil, nil, "", tamper.Code, errors.New(tamper.Message)
	}

	diffSum := sha256.Sum256(patchBytes)
	return changedFiles, deletedFiles, hex.EncodeToString(diffSum[:]), mast.CodeNone, nil
}

// PrepareChildWorkspace constructs an isolated workspace pinned to originalBaseline + verified outputs of child's dependencies ONLY.
func (m *CandidateManager) PrepareChildWorkspace(
	ctx context.Context,
	userRepoPath string,
	parentTaskID string,
	child domain.ChildTask,
	attemptNum int,
	leaseToken int64,
	byChildID map[string]domain.ChildTask,
	artifactPathsByChildID map[string]string,
) (wsID, wsPath, candBaseSHA string, depRefs []domain.DependencyArtifactRef, conflict *domain.ConflictReport, err error) {
	candRepo, candBaseSHA, depRefs, conflict, err := m.EnsureDependencyBaseCommit(ctx, userRepoPath, parentTaskID, child, attemptNum, byChildID, artifactPathsByChildID)
	if err != nil {
		return "", "", "", nil, conflict, err
	}

	lk := m.parentMutex(parentIDKey(parentTaskID))
	lk.Lock()
	defer lk.Unlock()

	wsRootParent := filepath.Join(m.dataDir, "workspaces", parentTaskID)
	if err := os.MkdirAll(wsRootParent, 0o700); err != nil {
		return "", "", "", nil, nil, fmt.Errorf("mkdir child workspace parent: %w", err)
	}
	wsID = fmt.Sprintf("%s-att%d-lease%d", child.ID, attemptNum, leaseToken)
	wsPath = filepath.Join(wsRootParent, wsID)
	if _, statErr := os.Stat(wsPath); statErr == nil {
		_ = provider.NewHardenedGitCmd(ctx, candRepo, "worktree", "remove", "--force", wsPath).Run()
		_ = os.RemoveAll(wsPath)
	}
	if out, err := provider.NewHardenedGitCmd(ctx, candRepo, "worktree", "add", "--detach", wsPath, candBaseSHA).CombinedOutput(); err != nil {
		return "", "", "", nil, nil, fmt.Errorf("git worktree add child failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	_ = os.Chmod(wsPath, 0o700)
	return wsID, wsPath, candBaseSHA, depRefs, nil, nil
}

func parentIDKey(id string) string {
	return id
}

// CleanupChildWorkspace safely prunes and deletes an ephemeral child worktree.
func (m *CandidateManager) CleanupChildWorkspace(ctx context.Context, parentTaskID, wsPath string) {
	if strings.TrimSpace(wsPath) == "" {
		return
	}
	lk := m.parentMutex(parentTaskID)
	lk.Lock()
	defer lk.Unlock()
	candRepo := m.CandidateRepoPath(parentTaskID)
	if _, err := os.Stat(filepath.Join(candRepo, ".git")); err == nil {
		_ = provider.NewHardenedGitCmd(ctx, candRepo, "worktree", "remove", "--force", wsPath).Run()
		_ = provider.NewHardenedGitCmd(ctx, candRepo, "worktree", "prune").Run()
	}
	_ = os.RemoveAll(wsPath)
}

func readAndVerifyRegularFile(artifactPath, expectedSHA string) ([]byte, error) {
	info, err := os.Lstat(artifactPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: artifact %q is not a regular file", ErrUnauthorizedArtifactExtraction, artifactPath)
	}
	data, err := os.ReadFile(artifactPath)
	if err != nil {
		return nil, err
	}
	if expectedSHA != "" {
		sum := sha256.Sum256(data)
		actual := hex.EncodeToString(sum[:])
		if actual != expectedSHA {
			return nil, fmt.Errorf("artifact hash mismatch: got %s want %s", actual, expectedSHA)
		}
	}
	return data, nil
}

// ExtractedArtifacts holds verified immutable patch & hash metadata produced by a child attempt.
type ExtractedArtifacts struct {
	ArtifactPath   string
	ArtifactHash   string
	DiffHash       string
	ChangedFiles   []string
	DeletedFiles   []string
	ArtifactHashes map[string]string
	PatchBytes     []byte
}

// ExtractAndValidateWorkerArtifacts inspects workspace changes with symlink/traversal/scope/tampering enforcement
// and writes an immutable 0444 patch file under dataDir/artifacts/p3/.
func (m *CandidateManager) ExtractAndValidateWorkerArtifacts(
	ctx context.Context,
	child domain.ChildTask,
	attemptNum int,
	wsPath string,
	candidateBaseSHA string,
) (*ExtractedArtifacts, mast.FailureCode, error) {
	canonWS, _, _, err := execsec.ValidateWorkspacePath(wsPath, wsPath)
	if err != nil {
		return nil, mast.CodeUnauthorizedScopeChange, err
	}

	// Reject any symlink created inside the workspace (anti-symlink exfiltration / artifact extraction attack).
	var foundSymlink string
	_ = filepath.WalkDir(canonWS, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, lErr := os.Lstat(p)
		if lErr != nil {
			return lErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			foundSymlink = p
			return filepath.SkipAll
		}
		return nil
	})
	if foundSymlink != "" {
		return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: %w: workspace contains forbidden symlink %q", ErrUnauthorizedArtifactExtraction, execsec.ErrPathTraversal, foundSymlink)
	}

	// Stage intent for untracked files so git diff/status captures everything cleanly.
	_ = provider.NewHardenedGitCmd(ctx, canonWS, "add", "-N", ".").Run()

	statusOut, err := provider.NewHardenedGitCmd(ctx, canonWS, "status", "--porcelain", "-z").CombinedOutput()
	if err != nil {
		return nil, mast.CodeSpecViolation, fmt.Errorf("git status failed: %v (%s)", err, strings.TrimSpace(string(statusOut)))
	}

	changedSet := make(map[string]bool)
	deletedSet := make(map[string]bool)
	tokens := strings.Split(string(statusOut), "\x00")
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if len(tok) < 4 {
			continue
		}
		xy := tok[:2]
		rel := tok[3:]
		// Handle rename/copy NUL record pairs cleanly.
		if (xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C') && i+1 < len(tokens) {
			orig := tokens[i+1]
			i++
			if orig != "" {
				deletedSet[filepath.ToSlash(path.Clean(orig))] = true
			}
		}
		if strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
			return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: %w: unsafe path %q", ErrUnauthorizedArtifactExtraction, execsec.ErrPathTraversal, rel)
		}
		if _, cleanRel, vErr := execsec.ValidateWorkspaceSubpath(canonWS, rel, false); vErr != nil {
			if !strings.Contains(xy, "D") {
				return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: %v", ErrUnauthorizedArtifactExtraction, vErr)
			}
			cleanRel = filepath.ToSlash(path.Clean(rel))
			changedSet[cleanRel] = true
			deletedSet[cleanRel] = true
			continue
		} else {
			changedSet[cleanRel] = true
			if strings.Contains(xy, "D") {
				deletedSet[cleanRel] = true
			}
		}
	}

	var changedFiles, deletedFiles []string
	for f := range changedSet {
		changedFiles = append(changedFiles, f)
	}
	sort.Strings(changedFiles)
	for d := range deletedSet {
		deletedFiles = append(deletedFiles, d)
	}
	sort.Strings(deletedFiles)

	if child.ExecutionPermissions.ReadOnly && len(changedFiles) > 0 {
		return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: read-only child %s modified files %v", store.ErrUnauthorizedScope, child.PlanTaskID, changedFiles)
	}
	for _, f := range changedFiles {
		if f == ".git" || strings.HasPrefix(f, ".git/") {
			return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: forbidden .git modification %q", ErrUnauthorizedArtifactExtraction, f)
		}
		if !isPathAuthorized(f, child.AuthorizedScope) {
			return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: file %q outside authorized scope %v", store.ErrUnauthorizedScope, f, child.AuthorizedScope)
		}
	}

	targetRef := candidateBaseSHA
	if targetRef == "" {
		targetRef = "HEAD"
	}
	patchBytes, err := provider.NewHardenedGitCmd(ctx, canonWS, "diff", "--binary", targetRef).CombinedOutput()
	if err != nil {
		return nil, mast.CodeSpecViolation, fmt.Errorf("git diff failed: %v (%s)", err, strings.TrimSpace(string(patchBytes)))
	}

	allowTestWrites := child.AssignedWorkerRole == domain.WorkerRoleTestEngineering || hasTestScope(child.AuthorizedScope)
	if tamper := mast.DetectTestTampering(string(patchBytes), deletedFiles, allowTestWrites); tamper.Halted {
		return nil, tamper.Code, errors.New(tamper.Message)
	}

	diffSum := sha256.Sum256(patchBytes)
	diffHash := hex.EncodeToString(diffSum[:])

	artDir := filepath.Join(m.dataDir, "artifacts", "p3", child.ParentTaskID, child.ID)
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		return nil, mast.CodeSpecViolation, fmt.Errorf("mkdir artifact dir: %w", err)
	}
	artPath := filepath.Join(artDir, fmt.Sprintf("att-%d-%s.patch", attemptNum, diffHash[:16]))
	if _, err := os.Lstat(artPath); err == nil {
		_ = os.Chmod(artPath, 0o600)
		_ = os.Remove(artPath)
	}
	if err := os.WriteFile(artPath, patchBytes, 0o444); err != nil {
		return nil, mast.CodeSpecViolation, fmt.Errorf("write immutable patch artifact: %w", err)
	}
	_ = os.Chmod(artPath, 0o444)

	fileHashes := make(map[string]string, len(changedFiles))
	for _, f := range changedFiles {
		if deletedSet[f] {
			fileHashes[f] = "DELETED"
			continue
		}
		target, _, vErr := execsec.ValidateWorkspaceSubpath(canonWS, f, false)
		if vErr != nil {
			return nil, mast.CodeUnauthorizedScopeChange, fmt.Errorf("%w: %v", ErrUnauthorizedArtifactExtraction, vErr)
		}
		data, rErr := readAndVerifyRegularFile(target, "")
		if rErr != nil {
			return nil, mast.CodeUnauthorizedScopeChange, rErr
		}
		s := sha256.Sum256(data)
		fileHashes[f] = hex.EncodeToString(s[:])
	}

	return &ExtractedArtifacts{
		ArtifactPath:   artPath,
		ArtifactHash:   diffHash,
		DiffHash:       diffHash,
		ChangedFiles:   changedFiles,
		DeletedFiles:   deletedFiles,
		ArtifactHashes: fileHashes,
		PatchBytes:     patchBytes,
	}, mast.CodeNone, nil
}

func isPathAuthorized(relPath string, scope []string) bool {
	if len(scope) == 0 {
		return false
	}
	cleanFile := path.Clean(strings.TrimSpace(relPath))
	for _, s := range scope {
		raw := strings.TrimSpace(s)
		if raw == "" {
			continue
		}
		if raw == "." || raw == "./" || raw == "*" {
			return true
		}
		if strings.HasSuffix(raw, "/") {
			dirPrefix := path.Clean(strings.TrimSuffix(raw, "/"))
			if cleanFile == dirPrefix || strings.HasPrefix(cleanFile, dirPrefix+"/") {
				return true
			}
		}
		cleanScope := path.Clean(raw)
		if cleanFile == cleanScope || strings.HasPrefix(cleanFile, cleanScope+"/") {
			return true
		}
	}
	return false
}

func hasTestScope(scope []string) bool {
	for _, s := range scope {
		base := strings.ToLower(path.Base(strings.TrimSpace(s)))
		if strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, "_test.py") ||
			strings.HasPrefix(base, "test_") || strings.Contains(base, ".test.") {
			return true
		}
	}
	return false
}
