package runner

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/controlplane"
	"github.com/Sskadii1/haise/internal/domain"
	"github.com/Sskadii1/haise/internal/execsec"
	"github.com/Sskadii1/haise/internal/provider"
)

// DiscoverCapabilities probes real node hardware, cgroup v2 delegation/limits, toolchains,
// ready providers, sandbox backends, and live reservations.
func DiscoverCapabilities(
	ctx context.Context,
	dataDir string,
	compute provider.ComputeProvider,
	provs map[string]provider.IntelligenceProvider,
	gov *controlplane.ResourceGovernor,
	activeAssignments int,
) *domain.NodeCapabilityReport {
	sysSampler := controlplane.NewLinuxSystemResourcesProvider(dataDir)
	snap := sysSampler.Sample()
	hw, _ := compute.DiscoverHardware(ctx)

	var cpuCap, ioCap int
	if gov != nil {
		cpuCap = gov.EffectiveMaxConcurrency(snap, "cpu")
		ioCap = gov.EffectiveMaxConcurrency(snap, "io")
	}

	toolchains := make(map[string]string)
	for _, bin := range []string{"git", "go", "python3", "node", "rustc", "cargo", "docker", "tailscale"} {
		if path, err := exec.LookPath(bin); err == nil {
			toolchains[bin] = path
		}
	}

	var readyProviders []string
	for id, p := range provs {
		st := p.Probe(ctx)
		if st.Available && st.Readiness == provider.ReadinessReady {
			readyProviders = append(readyProviders, id)
		}
	}

	sandboxes := compute.SandboxStatus(ctx)
	var sbxNames []string
	primarySbx := string(execsec.BackendUnavailable)
	aggEnforced := false
	limitScope := "no usable sandbox backend available"
	for _, s := range sandboxes {
		sbxNames = append(sbxNames, string(s.Kind)+":"+s.Readiness)
		if s.Available && primarySbx == string(execsec.BackendUnavailable) {
			primarySbx = string(s.Kind)
			aggEnforced = s.AggregateLimitsEnforced
			limitScope = s.LimitScopeNote
		}
	}

	var activeRes int
	var reservedMem int64
	if gov != nil {
		var ps domain.PoolSnapshot
		gov.PopulateSnapshot(&ps)
		activeRes = ps.ActiveWorkers
		reservedMem = ps.ReservedMemoryMB
	}

	var host, osName, arch, gpuName string
	var gpuVRAM int64
	if hw != nil {
		host = hw.Hostname
		osName = hw.OS
		arch = hw.Arch
		gpuName = hw.GPUName
		gpuVRAM = int64(hw.GPUVRAMMB)
	}

	return &domain.NodeCapabilityReport{
		OS:                      osName,
		Arch:                    arch,
		Hostname:                host,
		CPUCores:                snap.CPUCores,
		EffectiveCPUCap:         cpuCap,
		EffectiveIOCap:          ioCap,
		TotalRAMMB:              int64(snap.TotalRAMBytes / (1024 * 1024)),
		AvailRAMMB:              int64(snap.AvailRAMBytes / (1024 * 1024)),
		Cgroup:                  snap.Cgroup,
		DiskAvailMB:             4096,
		GPUName:                 gpuName,
		GPUVRAMMB:               gpuVRAM,
		Toolchains:              toolchains,
		ReadyProviders:          readyProviders,
		SandboxBackends:         sbxNames,
		PrimarySandbox:          primarySbx,
		AggregateLimitsEnforced: aggEnforced,
		LimitScopeNote:          limitScope,
		ActiveReservations:      activeRes,
		ReservedMemoryMB:        reservedMem,
		ActiveAssignments:       activeAssignments,
		HealthDetail:            strings.TrimSpace(snap.SampleNote),
		SupportedWorkloads:      []string{"cpu", "io"},
		RunnerRSSBytes:          provider.ReadSelfRSSBytes(),
		SampledTreeRSSBytes:     snap.SampledTreeRSSBytes,
		ReportedAt:              time.Now().UTC(),
	}
}
