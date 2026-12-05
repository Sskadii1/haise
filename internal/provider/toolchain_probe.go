package provider

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/execsec"
)

// DoctorReport summarizes actual discovered environment toolchains, sandbox isolation backends, upstream CLIs, and blockers.
type DoctorReport struct {
	CheckedAt     time.Time               `json:"checked_at"`
	Hardware      *HardwareProfile        `json:"hardware"`
	Sandboxes     []execsec.BackendStatus `json:"sandboxes"`
	Toolchains    []CapabilityStatus      `json:"toolchains"`
	UpstreamTools []CapabilityStatus      `json:"upstream_tools"`
	Providers     []CapabilityStatus      `json:"providers"`
}

// RunDoctor executes live probes against local toolchains, sandboxes, external upstream binaries, and registered providers.
func RunDoctor(ctx context.Context, compute ComputeProvider, providers []IntelligenceProvider) (*DoctorReport, error) {
	hw, err := compute.DiscoverHardware(ctx)
	if err != nil {
		return nil, err
	}

	sandboxes := compute.SandboxStatus(ctx)

	localBins := []string{"git", "go", "rustc", "cargo", "python3", "node", "docker", "gh", "tmux", "jq", "sqlite3"}
	var toolchains []CapabilityStatus
	for _, bin := range localBins {
		toolchains = append(toolchains, probeBinary(ctx, bin, "toolchain", "installed"))
	}

	upstreamBins := []struct {
		bin    string
		reason string
	}{
		{"gc", "Gas City CLI (evaluated in P0; not required for HAISE standalone control plane)"},
		{"bd", "Beads CLI (Gas City dependency)"},
		{"dolt", "Dolt SQL database (Gas City dependency)"},
		{"colab", "Google Colab CLI (required in P5)"},
		{"tailscale", "Tailscale private mesh networking (required in P4 multi-node)"},
		{"llama-cli", "llama.cpp inference binary (required in P6 local Supervisor research)"},
		{"n8n", "n8n workflow automation service (external API integration in P8)"},
		{"codex", "OpenAI Codex CLI (required for live Codex provider execution)"},
		{"agy", "Antigravity CLI (required for live Antigravity CLI adapter)"},
		{"copilot", "GitHub Copilot CLI (optional coding provider)"},
	}
	var upstream []CapabilityStatus
	for _, item := range upstreamBins {
		st := probeBinary(ctx, item.bin, "upstream_cli", item.reason)
		if !st.Available {
			st.Readiness = ReadinessConfigBlocker
		}
		upstream = append(upstream, st)
	}

	var provStatuses []CapabilityStatus
	for _, p := range providers {
		provStatuses = append(provStatuses, p.Probe(ctx))
	}

	return &DoctorReport{
		CheckedAt:     time.Now().UTC(),
		Hardware:      hw,
		Sandboxes:     sandboxes,
		Toolchains:    toolchains,
		UpstreamTools: upstream,
		Providers:     provStatuses,
	}, nil
}

func probeBinary(ctx context.Context, bin, kind, note string) CapabilityStatus {
	now := time.Now().UTC()
	path, err := exec.LookPath(bin)
	if err != nil {
		return CapabilityStatus{
			ID:        bin,
			Kind:      kind,
			Readiness: ReadinessConfigBlocker,
			Available: false,
			Binary:    bin,
			Detail:    "not installed on PATH — " + note,
			CheckedAt: now,
		}
	}
	ver := ""
	verCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(verCtx, path, "--version").CombinedOutput(); err == nil {
		ver = strings.TrimSpace(strings.Split(string(out), "\n")[0])
	}
	detail := note
	if ver != "" {
		detail = ver + " (" + note + ")"
	}
	return CapabilityStatus{
		ID:        bin,
		Kind:      kind,
		Readiness: ReadinessReady,
		Available: true,
		Binary:    path,
		Detail:    detail,
		CheckedAt: now,
	}
}
