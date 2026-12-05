package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/execsec"
)

const EnvProviderSandboxImage = "HAISE_PROVIDER_SANDBOX_IMAGE"

var (
	ErrProviderUnavailable        = errors.New("external intelligence provider CLI unavailable")
	ErrProviderContainmentBlocked = fmt.Errorf("%w: real coding CLI requires approved OS/container containment boundary (%s unset or unavailable)", execsec.ErrSandboxBlocker, EnvProviderSandboxImage)
)

// CLIProfile stores official CLI invocation conventions aligned with Gas City profiles
// and split between read-only analysis/debate modes and workspace-write execution modes.
type CLIProfile struct {
	ID           string
	Binary       string
	AltBinary    string
	ReadOnlyArgs []string
	WriteArgs    []string
	AuthEnvVars  []string
	AuthFileRel  string
}

var KnownCLIProfiles = map[string]CLIProfile{
	"cli-codex": {
		ID:           "cli-codex",
		Binary:       "codex",
		ReadOnlyArgs: []string{"exec", "--sandbox", "read-only", "--ask-for-approval", "never"},
		WriteArgs:    []string{"exec", "--sandbox", "workspace-write", "--ask-for-approval", "never"},
		AuthEnvVars:  []string{"OPENAI_API_KEY"},
		AuthFileRel:  ".codex/auth.json",
	},
	"cli-antigravity": {
		ID:           "cli-antigravity",
		Binary:       "agy",
		AltBinary:    "antigravity",
		ReadOnlyArgs: []string{"--print", "--mode", "plan"},
		WriteArgs:    []string{"--print", "--mode", "accept-edits"},
		AuthEnvVars:  []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"},
		AuthFileRel:  ".config/antigravity",
	},
	"cli-copilot": {
		ID:           "cli-copilot",
		Binary:       "copilot",
		ReadOnlyArgs: []string{"--no-ask-user", "-p"},
		WriteArgs:    []string{"--no-ask-user", "-p"},
		AuthEnvVars:  []string{"COPILOT_GITHUB_TOKEN", "COPILOT_PROVIDER_API_KEY", "GH_TOKEN"},
	},
}

// CLIIntelligenceProvider wraps external coding agent CLIs (codex, agy, copilot) honestly:
// absent binaries report CONFIG_BLOCKER; installed binaries missing credentials report AUTH_BLOCKER.
type CLIIntelligenceProvider struct {
	profile CLIProfile
	compute ComputeProvider
}

func NewCLIIntelligenceProvider(profile CLIProfile, compute ComputeProvider) *CLIIntelligenceProvider {
	return &CLIIntelligenceProvider{
		profile: profile,
		compute: compute,
	}
}

func (c *CLIIntelligenceProvider) ID() string {
	return c.profile.ID
}

func (c *CLIIntelligenceProvider) resolveBinary() (string, error) {
	if path, err := exec.LookPath(c.profile.Binary); err == nil {
		return path, nil
	}
	if c.profile.AltBinary != "" {
		if path, err := exec.LookPath(c.profile.AltBinary); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%w: binary %q not found on PATH", ErrProviderUnavailable, c.profile.Binary)
}

func (c *CLIIntelligenceProvider) hasAuthSignal() bool {
	for _, envKey := range c.profile.AuthEnvVars {
		if strings.TrimSpace(os.Getenv(envKey)) != "" {
			return true
		}
	}
	if c.profile.AuthFileRel != "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if _, err := os.Stat(filepath.Join(home, c.profile.AuthFileRel)); err == nil {
				return true
			}
		}
	}
	return len(c.profile.AuthEnvVars) == 0 && c.profile.AuthFileRel == ""
}

func (c *CLIIntelligenceProvider) Probe(ctx context.Context) CapabilityStatus {
	bin, err := c.resolveBinary()
	if err != nil {
		return CapabilityStatus{
			ID:        c.profile.ID,
			Kind:      "intelligence",
			Readiness: ReadinessConfigBlocker,
			Available: false,
			Binary:    c.profile.Binary,
			Detail:    err.Error(),
			CheckedAt: time.Now().UTC(),
		}
	}
	if !c.hasAuthSignal() {
		return CapabilityStatus{
			ID:        c.profile.ID,
			Kind:      "intelligence",
			Readiness: ReadinessAuthBlocker,
			Available: false,
			Binary:    bin,
			Detail:    fmt.Sprintf("binary present at %s but no configured env/auth file detected", bin),
			CheckedAt: time.Now().UTC(),
		}
	}
	return CapabilityStatus{
		ID:        c.profile.ID,
		Kind:      "intelligence",
		Readiness: ReadinessReady,
		Available: true,
		Binary:    bin,
		Detail:    "CLI binary and local credential signal present (authoritative check runs on live turn)",
		CheckedAt: time.Now().UTC(),
	}
}

func checkProviderContainment(ctx context.Context) error {
	img := strings.TrimSpace(os.Getenv(EnvProviderSandboxImage))
	if img == "" {
		return ErrProviderContainmentBlocked
	}
	docker := execsec.NewDockerSandboxBackend(img)
	st := docker.Probe(ctx)
	if !st.Available {
		return fmt.Errorf("%w: %s", ErrProviderContainmentBlocked, st.BlockerReason)
	}
	return nil
}

func (c *CLIIntelligenceProvider) ExecuteTurn(ctx context.Context, input TurnInput) (*TurnOutput, error) {
	if !input.ReadOnly || input.RequireContainment {
		if err := checkProviderContainment(ctx); err != nil {
			return nil, err
		}
	}
	bin, err := c.resolveBinary()
	if err != nil {
		return nil, err
	}
	if c.compute == nil {
		return nil, errors.New("compute provider required to execute CLI intelligence turn")
	}

	prompt := fmt.Sprintf("Task: %s\nRole: %s\nPhase: %s\nBaseline: %s\n\n%s",
		input.Title, input.AgentRole, input.Phase, input.BaselineSHA, input.Description)
	if input.StructuredContextJSON != "" {
		prompt += "\n\nStructured Context JSON:\n" + input.StructuredContextJSON
	}
	if len(input.ReworkFeedback) > 0 {
		prompt += "\n\nRework feedback:\n- " + strings.Join(input.ReworkFeedback, "\n- ")
	}
	if input.Phase == "sublead_analysis" || input.Phase == "sublead_debate" {
		prompt += "\n\nRespond ONLY with a single JSON object conforming to schema version haise.p2.v1 EngineeringHypothesis. Do not modify repository files."
	}

	args := append([]string{}, c.profile.WriteArgs...)
	if input.ReadOnly {
		args = append([]string{}, c.profile.ReadOnlyArgs...)
	}
	args = append(args, prompt)

	res, err := c.compute.RunProviderProcess(ctx, ProviderProcessSpec{
		ProviderID: c.profile.ID,
		WorkDir:    input.WorkspacePath,
		Binary:     bin,
		Argv:       args,
		Timeout:    10 * time.Minute,
	})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return &TurnOutput{
			ProviderID:      c.profile.ID,
			Summary:         fmt.Sprintf("%s exited with code %d", c.profile.ID, res.ExitCode),
			ClaimedComplete: false,
			Stdout:          res.Stdout,
			Stderr:          res.Stderr,
			DurationMs:      res.DurationMs,
		}, fmt.Errorf("provider %s failed (exit %d): %s", c.profile.ID, res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	structured := ""
	if input.Phase == "sublead_analysis" || input.Phase == "sublead_debate" {
		structured = extractJSONBlock(res.Stdout)
	}

	return &TurnOutput{
		ProviderID:      c.profile.ID,
		Summary:         fmt.Sprintf("%s turn completed", c.profile.ID),
		StructuredJSON:  structured,
		ClaimedComplete: true,
		Stdout:          res.Stdout,
		Stderr:          res.Stderr,
		DurationMs:      res.DurationMs,
	}, nil
}

func extractJSONBlock(s string) string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		return trimmed
	}
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start >= 0 && end > start {
		return trimmed[start : end+1]
	}
	return trimmed
}
