package execsec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const EnvDockerSandboxImage = "HAISE_SANDBOX_DOCKER_IMAGE"

// DockerSandboxBackend isolates execution inside a pre-built local non-root container with --network=none and read-only rootfs.
// If no local OCI image is configured or present locally, Probe and Execute fail closed with SANDBOX_BLOCKER.
type DockerSandboxBackend struct {
	dockerBin string
	image     string
}

// NewDockerSandboxBackend constructs a DockerSandboxBackend using the given image or HAISE_SANDBOX_DOCKER_IMAGE.
func NewDockerSandboxBackend(image string) *DockerSandboxBackend {
	if strings.TrimSpace(image) == "" {
		image = strings.TrimSpace(os.Getenv(EnvDockerSandboxImage))
	}
	bin, _ := exec.LookPath("docker")
	return &DockerSandboxBackend{
		dockerBin: bin,
		image:     image,
	}
}

func (d *DockerSandboxBackend) Kind() BackendKind {
	return BackendDocker
}

func (d *DockerSandboxBackend) Probe(ctx context.Context) BackendStatus {
	if d.dockerBin == "" {
		return BackendStatus{
			Kind:          BackendDocker,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			BlockerReason: "docker CLI not installed on PATH",
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	verOut, err := exec.CommandContext(probeCtx, d.dockerBin, "info", "--format", "{{.ServerVersion}}").CombinedOutput()
	if err != nil {
		return BackendStatus{
			Kind:          BackendDocker,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			BlockerReason: fmt.Sprintf("docker daemon unreachable: %v (%s)", err, strings.TrimSpace(string(verOut))),
		}
	}
	serverVer := strings.TrimSpace(string(verOut))

	if d.image == "" {
		return BackendStatus{
			Kind:          BackendDocker,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			BlockerReason: fmt.Sprintf("docker engine %s reachable but no local OCI sandbox image configured (%s unset)", serverVer, EnvDockerSandboxImage),
		}
	}

	imgCtx, imgCancel := context.WithTimeout(ctx, 2*time.Second)
	defer imgCancel()
	if out, err := exec.CommandContext(imgCtx, d.dockerBin, "image", "inspect", d.image).CombinedOutput(); err != nil {
		return BackendStatus{
			Kind:          BackendDocker,
			Available:     false,
			Readiness:     "SANDBOX_BLOCKER",
			Image:         d.image,
			BlockerReason: fmt.Sprintf("docker sandbox image %q is not present locally (network pull disabled): %s", d.image, strings.TrimSpace(string(out))),
		}
	}

	return BackendStatus{
		Kind:                    BackendDocker,
		Available:               true,
		Readiness:               "READY",
		Image:                   d.image,
		IsolationDetail:         fmt.Sprintf("docker engine %s (--network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges:true --user=65534:65534)", serverVer),
		AggregateLimitsEnforced: true,
		LimitScopeNote:          "container cgroup memory + pids-limit enforcement",
	}
}

func (d *DockerSandboxBackend) Execute(ctx context.Context, resolved *ResolvedExecution) (*ExecutionResult, error) {
	if resolved == nil {
		return nil, fmt.Errorf("%w: nil ResolvedExecution", ErrPolicyDenied)
	}
	st := d.Probe(ctx)
	if !st.Available {
		return &ExecutionResult{
			OperationID:    resolved.OperationID,
			DisplayCommand: resolved.DisplayCommand,
			Backend:        BackendDocker,
			SpecSHA256:     resolved.SpecSHA256,
			ExitCode:       -1,
			Blocked:        true,
			DenialReason:   st.BlockerReason,
		}, fmt.Errorf("%w: %s", ErrSandboxBlocker, st.BlockerReason)
	}

	mountSpec := fmt.Sprintf("type=bind,src=%s,dst=/workspace", resolved.WorkspaceRoot)
	if resolved.ReadOnlyWorkspace {
		mountSpec += ",readonly"
	}

	containerWorkDir := "/workspace"
	subDir := filepath.ToSlash(resolved.WorkSubdir)
	if subDir != "" && subDir != "." {
		containerWorkDir = "/workspace/" + subDir
	}

	pidsLimit := resolved.PIDsLimit
	if pidsLimit <= 0 {
		pidsLimit = 128
	}
	memFlag := strconv.FormatInt(resolved.MemoryLimitBytes, 10)
	args := []string{
		"run", "--rm", "--init",
		"--network=none",
		"--read-only",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
		"--pids-limit=" + strconv.FormatInt(pidsLimit, 10),
		"--memory=" + memFlag,
		"--memory-swap=" + memFlag,
		"--user=65534:65534",
		"--tmpfs=/tmp:rw,nosuid,nodev,size=128m",
		"--mount=" + mountSpec,
		"--workdir=" + containerWorkDir,
	}
	for _, envKV := range resolved.Env {
		if strings.HasPrefix(envKV, "PATH=") {
			// Container uses its own curated image PATH.
			continue
		}
		args = append(args, "--env", envKV)
	}
	args = append(args, d.image)
	// Execute by basename inside container PATH (do not assume host binary path matches OCI image layout).
	args = append(args, filepath.Base(resolved.Executable))
	args = append(args, resolved.Argv...)

	cmd := exec.Command(d.dockerBin, args...)
	cmd.Env = resolved.Env
	res, err := runBoundedProcess(ctx, cmd, resolved, BackendDocker)
	if res != nil {
		res.AggregateLimitsEnforced = true
	}
	return res, err
}
