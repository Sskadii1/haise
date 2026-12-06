package execsec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Static shell bootstrap with zero Go interpolation. All dynamic inputs are passed strictly via positional argv ($1..$10 + "$@").
const linuxSandboxBootstrap = `
set -eu
if [ "$#" -lt 10 ]; then
	echo "haise linux-ns bootstrap: invalid arg count" >&2
	exit 125
fi
ROOT="$1"
WS="$2"
SUBDIR="$3"
RO="$4"
MEM_DATA="$5"
CPU_SEC="$6"
FSIZE="$7"
NOFILE="$8"
STDCACHE="$9"
shift 9

ORIG_PATH="${PATH:-/usr/local/go/bin:/usr/bin:/bin}"
export PATH="/usr/sbin:/sbin:/usr/bin:/bin:$ORIG_PATH"

mount --make-rprivate /
chmod 0755 "$ROOT"
mount --bind "$ROOT" "$ROOT"

mkdir -p "$ROOT/usr" "$ROOT/etc" "$ROOT/tmp" "$ROOT/dev" "$ROOT/proc" "$ROOT/workspace" "$ROOT/old_root" "$ROOT/opt"

mount --rbind /usr "$ROOT/usr"
mount -o remount,bind,ro "$ROOT/usr"

if [ -L /bin ]; then
	ln -s usr/bin "$ROOT/bin"
elif [ -d /bin ]; then
	mkdir -p "$ROOT/bin"
	mount --rbind /bin "$ROOT/bin"
	mount -o remount,bind,ro "$ROOT/bin"
fi

if [ -L /sbin ]; then
	ln -s usr/sbin "$ROOT/sbin"
elif [ -d /sbin ]; then
	mkdir -p "$ROOT/sbin"
	mount --rbind /sbin "$ROOT/sbin"
	mount -o remount,bind,ro "$ROOT/sbin"
fi

if [ -L /lib ]; then
	ln -s usr/lib "$ROOT/lib"
elif [ -d /lib ]; then
	mkdir -p "$ROOT/lib"
	mount --rbind /lib "$ROOT/lib"
	mount -o remount,bind,ro "$ROOT/lib"
fi

if [ -L /lib64 ]; then
	ln -s usr/lib64 "$ROOT/lib64"
elif [ -d /lib64 ]; then
	mkdir -p "$ROOT/lib64"
	mount --rbind /lib64 "$ROOT/lib64"
	mount -o remount,bind,ro "$ROOT/lib64"
fi

if [ -f /etc/ld.so.cache ]; then
	: > "$ROOT/etc/ld.so.cache"
	mount --bind /etc/ld.so.cache "$ROOT/etc/ld.so.cache"
	mount -o remount,bind,ro "$ROOT/etc/ld.so.cache"
fi

if [ -d /etc/alternatives ]; then
	mkdir -p "$ROOT/etc/alternatives"
	mount --rbind /etc/alternatives "$ROOT/etc/alternatives"
	mount -o remount,bind,ro "$ROOT/etc/alternatives"
fi

if [ -d /go ]; then
	mkdir -p "$ROOT/go"
	mount --rbind /go "$ROOT/go"
	mount -o remount,bind,ro "$ROOT/go"
fi

for optdir in pyenv nvm cargo rustup; do
	if [ -d "/opt/$optdir" ]; then
		mkdir -p "$ROOT/opt/$optdir"
		mount --rbind "/opt/$optdir" "$ROOT/opt/$optdir"
		mount -o remount,bind,ro "$ROOT/opt/$optdir"
	fi
done

if [ -n "$STDCACHE" ] && [ -d "$STDCACHE" ]; then
	mkdir -p "$ROOT/ro_gocache"
	mount --rbind "$STDCACHE" "$ROOT/ro_gocache"
	mount -o remount,bind,ro "$ROOT/ro_gocache"
fi

mount --bind "$WS" "$ROOT/workspace"
if [ "$RO" = "1" ]; then
	mount -o remount,bind,ro "$ROOT/workspace"
fi

mount -t tmpfs -o size=128m,nodev,nosuid tmpfs "$ROOT/tmp"
mkdir -p "$ROOT/tmp/gocache" "$ROOT/tmp/gopath"
chmod 1777 "$ROOT/tmp" "$ROOT/tmp/gocache" "$ROOT/tmp/gopath"

for devnode in null zero urandom; do
	: > "$ROOT/dev/$devnode"
	mount --bind "/dev/$devnode" "$ROOT/dev/$devnode"
done

cd "$ROOT"
pivot_root . old_root
mount -t proc proc /proc
umount -l /old_root
rmdir /old_root

if [ -d /ro_gocache ]; then
	mkdir -p /tmp/gc_u /tmp/gc_w
	chmod 1777 /tmp/gc_u /tmp/gc_w /tmp/gocache
	mount -t overlay overlay -o "lowerdir=/ro_gocache,upperdir=/tmp/gc_u,workdir=/tmp/gc_w" /tmp/gocache || true
	chmod 1777 /tmp/gocache || true
fi

TARGET_DIR="/workspace"
if [ -n "$SUBDIR" ] && [ "$SUBDIR" != "." ]; then
	TARGET_DIR="/workspace/$SUBDIR"
fi
cd "$TARGET_DIR"
export PATH="$ORIG_PATH"
unset OLDPWD ORIG_PATH

exec unshare --user --map-user=65534 --map-group=65534 -- \
	setpriv --no-new-privs --inh-caps -all --ambient-caps -all -- \
	prlimit --data="$MEM_DATA" --cpu="$CPU_SEC" --fsize="$FSIZE" --nofile="$NOFILE" -- \
	"$@"
`

// LinuxNamespaceBackend provides kernel-level namespace, pivot_root, read-only rootfs, network=none, rlimit, and uid=65534 non-root isolation without Docker.
type LinuxNamespaceBackend struct {
	unshareBin string
	setprivBin string
	prlimitBin string
	shBin      string
}

// NewLinuxNamespaceBackend constructs a LinuxNamespaceBackend using standard host namespace utilities.
func NewLinuxNamespaceBackend() *LinuxNamespaceBackend {
	unshareBin, _ := exec.LookPath("unshare")
	setprivBin, _ := exec.LookPath("setpriv")
	prlimitBin, _ := exec.LookPath("prlimit")
	shBin, _ := exec.LookPath("sh")
	return &LinuxNamespaceBackend{
		unshareBin: unshareBin,
		setprivBin: setprivBin,
		prlimitBin: prlimitBin,
		shBin:      shBin,
	}
}

func (l *LinuxNamespaceBackend) Kind() BackendKind {
	return BackendLinuxNS
}

// Probe verifies that unprivileged user/mount/net/pid namespaces, pivot_root, and privilege drop actually succeed on this kernel.
func (l *LinuxNamespaceBackend) Probe(ctx context.Context) BackendStatus {
	if l.unshareBin == "" || l.setprivBin == "" || l.prlimitBin == "" || l.shBin == "" {
		return BackendStatus{
			Kind:          BackendLinuxNS,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			BlockerReason: "missing required linux-ns binaries (unshare, setpriv, prlimit, sh)",
		}
	}

	probeWS, err := os.MkdirTemp("", "haise-ns-probe-ws-*")
	if err != nil {
		return BackendStatus{
			Kind:          BackendLinuxNS,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			BlockerReason: fmt.Sprintf("probe temp workspace failed: %v", err),
		}
	}
	defer os.RemoveAll(probeWS)

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	trueBin, err := exec.LookPath("true")
	if err != nil {
		trueBin = "/usr/bin/true"
	}
	envList, _ := BuildSanitizedEnv(nil)
	res, runErr := l.executeInternal(probeCtx, &ResolvedExecution{
		OperationID:        OpFSFileExists,
		DisplayCommand:     "true",
		Executable:         trueBin,
		Argv:               nil,
		WorkDir:            probeWS,
		WorkspaceRoot:      probeWS,
		WorkSubdir:         ".",
		ReadOnlyWorkspace:  true,
		Timeout:            5 * time.Second,
		MaxOutputBytes:     4096,
		MemoryLimitBytes:   defaultMemLimitBytes,
		CPUQuotaSeconds:    10,
		FileSizeLimitBytes: 16 << 20,
		MaxOpenFiles:       64,
		Env:                envList,
	})
	if runErr != nil || res == nil || res.ExitCode != 0 {
		detail := ""
		if res != nil {
			detail = strings.TrimSpace(res.Stderr)
		}
		if runErr != nil && detail == "" {
			detail = runErr.Error()
		}
		return BackendStatus{
			Kind:          BackendLinuxNS,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			BlockerReason: "linux-ns probe failed: " + detail,
		}
	}

	enforcer := NewCgroupV2DelegatedEnforcer("")
	if cgOK, cgNote := enforcer.Available(ctx); cgOK {
		return BackendStatus{
			Kind:                    BackendLinuxNS,
			Available:               true,
			Readiness:               "READY",
			IsolationDetail:         "unshare(user,mount,uts,ipc,net,pid) + pivot_root + ro rootfs + non-root uid=65534 + no-new-privs + prlimit + delegated cgroup v2",
			AggregateLimitsEnforced: true,
			LimitScopeNote:          "delegated cgroup v2 tree limits (memory.max, cpu.max, pids.max, cgroup.kill) + per-process prlimit (" + cgNote + ")",
		}
	}

	return BackendStatus{
		Kind:                    BackendLinuxNS,
		Available:               true,
		Readiness:               "READY",
		IsolationDetail:         "unshare(user,mount,uts,ipc,net,pid) + pivot_root + ro rootfs + non-root uid=65534 + no-new-privs + prlimit",
		AggregateLimitsEnforced: false,
		LimitScopeNote:          "per-process prlimit (RLIMIT_DATA/CPU/FSIZE/NOFILE); aggregate tree memory/PID caps require cgroup v2 delegation (Delegate=yes) or Docker",
	}
}

// Execute runs resolved cleanly inside a fresh ephemeral Linux namespace + pivot_root sandbox with zero shell string interpolation.
func (l *LinuxNamespaceBackend) Execute(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error) {
	if resolved == nil {
		return nil, fmt.Errorf("%w: nil ResolvedExecution", ErrPolicyDenied)
	}
	if resolved.TrustClass == TrustSyntheticFixture && resolved.OperationID == OpFixtureExec {
		return nil, fmt.Errorf("%w: fixture.exec cannot execute inside linux-ns backend", ErrPolicyDenied)
	}
	if l.unshareBin == "" || l.setprivBin == "" || l.prlimitBin == "" || l.shBin == "" {
		return &ExecutionResult{
			OperationID:    resolved.OperationID,
			DisplayCommand: resolved.DisplayCommand,
			Backend:        BackendLinuxNS,
			SpecSHA256:     resolved.SpecSHA256,
			ExitCode:       -1,
			Blocked:        true,
			DenialReason:   "missing linux-ns runtime utilities",
		}, fmt.Errorf("%w: missing linux-ns runtime utilities", ErrSandboxBlocker)
	}
	return l.executeInternal(ctx, resolved)
}

func (l *LinuxNamespaceBackend) executeInternal(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error) {
	enforcer := NewCgroupV2DelegatedEnforcer("")
	cgAvailable, cgReason := enforcer.Available(ctx)
	if resolved.RequireAggregateLimits && !cgAvailable {
		reason := fmt.Sprintf("linux-ns aggregate resource limits required but cgroup v2 delegation unavailable: %s", cgReason)
		return &ExecutionResult{
			OperationID:             resolved.OperationID,
			DisplayCommand:          resolved.DisplayCommand,
			Backend:                 BackendLinuxNS,
			SpecSHA256:              resolved.SpecSHA256,
			ExitCode:                -1,
			Blocked:                 true,
			DenialReason:            reason,
			AggregateLimitsEnforced: false,
		}, fmt.Errorf("%w: %s", ErrAggregateLimitsRequired, reason)
	}

	var cgHandle *CgroupJobHandle
	if cgAvailable {
		var cgErr error
		cgHandle, cgErr = enforcer.CreateJobCgroup(ctx, string(resolved.OperationID), resolved.MemoryLimitBytes, resolved.CPUQuotaSeconds, resolved.PIDsLimit)
		if cgErr != nil {
			if resolved.RequireAggregateLimits {
				return &ExecutionResult{
					OperationID:    resolved.OperationID,
					DisplayCommand: resolved.DisplayCommand,
					Backend:        BackendLinuxNS,
					SpecSHA256:     resolved.SpecSHA256,
					ExitCode:       -1,
					Blocked:        true,
					DenialReason:   cgErr.Error(),
				}, cgErr
			}
			cgHandle = nil
		}
	}

	sbxRoot, err := os.MkdirTemp("", "haise-sbx-root-*")
	if err != nil {
		if cgHandle != nil {
			cgHandle.KillAndCleanup()
		}
		return &ExecutionResult{
			OperationID:    resolved.OperationID,
			DisplayCommand: resolved.DisplayCommand,
			Backend:        BackendLinuxNS,
			SpecSHA256:     resolved.SpecSHA256,
			ExitCode:       -1,
			Blocked:        true,
			DenialReason:   fmt.Sprintf("create sandbox rootfs: %v", err),
		}, fmt.Errorf("%w: create sandbox rootfs: %v", ErrSandboxBlocker, err)
	}
	defer os.RemoveAll(sbxRoot)

	roFlag := "0"
	if resolved.ReadOnlyWorkspace {
		roFlag = "1"
	}
	subDir := filepath.ToSlash(resolved.WorkSubdir)
	if subDir == "" {
		subDir = "."
	}

	stdCache := ""
	switch resolved.OperationID {
	case OpGoTest, OpGoVet, OpGoBuild:
		stdCache = ensureGoStdlibCache(ctx, resolved.Executable)
	}

	args := []string{
		"--mount", "--uts", "--ipc", "--net", "--pid", "--fork", "--map-root-user",
		l.shBin, "-c", linuxSandboxBootstrap, "haise-sbx",
		sbxRoot,
		resolved.WorkspaceRoot,
		subDir,
		roFlag,
		strconv.FormatInt(resolved.MemoryLimitBytes, 10),
		strconv.FormatInt(resolved.CPUQuotaSeconds, 10),
		strconv.FormatInt(resolved.FileSizeLimitBytes, 10),
		strconv.FormatInt(resolved.MaxOpenFiles, 10),
		stdCache,
		resolved.Executable,
	}
	args = append(args, resolved.Argv...)

	cmd := exec.Command(l.unshareBin, args...)
	cmd.Env = resolved.Env

	res, err := runBoundedProcessWithCgroup(ctx, cmd, resolved, BackendLinuxNS, cgHandle)
	if err != nil && !errors.Is(err, ErrExecTimeout) && res != nil && res.ExitCode == 125 {
		res.Blocked = true
		res.DenialReason = strings.TrimSpace(res.Stderr)
		return res, fmt.Errorf("%w: linux-ns bootstrap failed: %s", ErrSandboxBlocker, res.DenialReason)
	}
	return res, err
}

var stdGoCacheMu sync.Mutex

func hashGoCompilerIdentity(goBin string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(goBin))
	_, _ = h.Write([]byte{0})
	if f, err := os.Open(goBin); err == nil {
		_, _ = io.Copy(h, f)
		_ = f.Close()
	} else if st, statErr := os.Stat(goBin); statErr == nil {
		_, _ = fmt.Fprintf(h, "%d:%d", st.Size(), st.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func isOwnedRealDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(os.Getuid())
}

func ensureGoStdlibCache(ctx context.Context, goBin string) string {
	if strings.TrimSpace(goBin) == "" {
		var err error
		goBin, err = exec.LookPath("go")
		if err != nil {
			return ""
		}
	}
	shortHash := hashGoCompilerIdentity(goBin)

	cacheParent := ""
	if userCacheDir, err := os.UserCacheDir(); err == nil && strings.TrimSpace(userCacheDir) != "" {
		cacheParent = filepath.Join(userCacheDir, "haise")
	} else {
		cacheParent = filepath.Join(os.TempDir(), fmt.Sprintf("haise-cache-u%d", os.Getuid()))
	}
	if err := os.MkdirAll(cacheParent, 0o700); err != nil {
		return ""
	}
	if err := os.Chmod(cacheParent, 0o700); err != nil {
		return ""
	}
	if !isOwnedRealDir(cacheParent) {
		return ""
	}

	cacheDir := filepath.Join(cacheParent, "go-stdcache-v2-"+shortHash)
	readyMarker := filepath.Join(cacheDir, ".ready")
	if _, err := os.Stat(readyMarker); err == nil {
		if !isOwnedRealDir(cacheDir) {
			return ""
		}
		return cacheDir
	}

	stdGoCacheMu.Lock()
	defer stdGoCacheMu.Unlock()

	if _, err := os.Stat(readyMarker); err == nil {
		if !isOwnedRealDir(cacheDir) {
			return ""
		}
		return cacheDir
	}

	lockPath := filepath.Join(cacheParent, "go-stdcache-v2-"+shortHash+".lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		if flockErr := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); flockErr == nil {
			defer func() {
				_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
				_ = lockFile.Close()
			}()
		} else {
			_ = lockFile.Close()
		}
	}

	if _, err := os.Stat(readyMarker); err == nil {
		if !isOwnedRealDir(cacheDir) {
			return ""
		}
		return cacheDir
	}

	tmpCache, err := os.MkdirTemp(cacheParent, "go-stdcache-build-*")
	if err != nil {
		return ""
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpCache)
		}
	}()

	buildCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	env := []string{
		"PATH=" + filepath.Dir(goBin) + ":/usr/local/go/bin:/usr/bin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"GOTOOLCHAIN=local",
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOFLAGS=-buildvcs=false",
		"GOPATH=/tmp/gopath",
		"GOCACHE=" + tmpCache,
	}
	if _, err := os.Stat("/go"); err == nil {
		env = append(env, "GOMODCACHE=/go/pkg/mod")
	}

	warmSrc, err := os.MkdirTemp(os.TempDir(), "haise-go-stdwarm-src-*")
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(warmSrc) }()

	if err := os.WriteFile(filepath.Join(warmSrc, "go.mod"), []byte("module example.com/warm\ngo 1.24\n"), 0o644); err != nil {
		return ""
	}
	warmTestSrc := "package warm\nimport (_ \"crypto/sha256\"; _ \"encoding/json\"; _ \"errors\"; _ \"fmt\"; _ \"net\"; _ \"os\"; _ \"os/exec\"; _ \"path/filepath\"; _ \"strconv\"; _ \"strings\"; \"testing\"; _ \"time\")\nfunc TestWarm(t *testing.T){}\n"
	if err := os.WriteFile(filepath.Join(warmSrc, "warm_test.go"), []byte(warmTestSrc), 0o644); err != nil {
		return ""
	}

	cmd := exec.CommandContext(buildCtx, goBin, "test", "-C", warmSrc, "-c", "-o", "/dev/null", ".")
	cmd.Env = env
	if err := cmd.Run(); err != nil {
		return ""
	}

	_ = os.Remove(filepath.Join(tmpCache, "trim.txt"))
	_ = filepath.WalkDir(tmpCache, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o777)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
	if err := os.WriteFile(filepath.Join(tmpCache, ".ready"), []byte("1\n"), 0o644); err != nil {
		return ""
	}

	if err := os.Rename(tmpCache, cacheDir); err != nil {
		if _, statErr := os.Stat(readyMarker); statErr == nil {
			return cacheDir
		}
		return ""
	}
	cleanupTmp = false
	return cacheDir
}
