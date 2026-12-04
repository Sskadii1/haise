package provider

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

var ErrProviderUnavailable = errors.New("external intelligence provider CLI unavailable")

// CLIProfile mirrors Gas City's verified CLI invocation metadata without inventing unavailable adapters.
type CLIProfile struct {
	ID         string
	Binary     string
	AltBinary  string
	DefaultArgs []string
}

var KnownCLIProfiles = map[string]CLIProfile{
	"cli-codex": {
		ID:          "cli-codex",
		Binary:      "codex",
		DefaultArgs: []string{"exec", "--full-auto"},
	},
	"cli-antigravity": {
		ID:        "cli-antigravity",
		Binary:    "agy",
		AltBinary: "antigravity",
	},
	"cli-copilot": {
		ID:          "cli-copilot",
		Binary:      "copilot",
		DefaultArgs: []string{"-p"},
	},
}

// CLIIntelligenceProvider wraps external coding agent CLIs (codex, agy, copilot) honestly:
// if the binary is absent, Probe returns CONFIG_BLOCKER and ExecuteTurn fails cleanly without simulation.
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
	return CapabilityStatus{
		ID:        c.profile.ID,
		Kind:      "intelligence",
		Readiness: ReadinessReady,
		Available: true,
		Binary:    bin,
		Detail:    "CLI binary present on PATH (runtime authentication verified on execution)",
		CheckedAt: time.Now().UTC(),
	}
}

func (c *CLIIntelligenceProvider) ExecuteTurn(ctx context.Context, input TurnInput) (*TurnOutput, error) {
	bin, err := c.resolveBinary()
	if err != nil {
		return nil, err
	}
	if c.compute == nil {
		return nil, errors.New("compute provider required to execute CLI intelligence turn")
	}

	prompt := fmt.Sprintf("Task: %s\n\n%s", input.Title, input.Description)
	if len(input.ReworkFeedback) > 0 {
		prompt += "\n\nRework feedback:\n- " + strings.Join(input.ReworkFeedback, "\n- ")
	}
	quotedPrompt := "'" + strings.ReplaceAll(prompt, "'", `'\''`) + "'"
	args := append([]string{}, c.profile.DefaultArgs...)
	args = append(args, quotedPrompt)
	cmdLine := bin + " " + strings.Join(args, " ")

	res, err := c.compute.RunCommand(ctx, ExecSpec{
		WorkDir: input.WorkspacePath,
		Command: cmdLine,
		Timeout: 10 * time.Minute,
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

	return &TurnOutput{
		ProviderID:      c.profile.ID,
		Summary:         fmt.Sprintf("%s turn completed", c.profile.ID),
		ClaimedComplete: true,
		Stdout:          res.Stdout,
		Stderr:          res.Stderr,
		DurationMs:      res.DurationMs,
	}, nil
}
