package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/execsec"
)

// MockFileEdit defines a deterministic file edit payload for MockIntelligenceProvider.
type MockFileEdit struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// MockSpec defines optional deterministic instructions embedded in Task.SpecPayload.
type MockSpec struct {
	Summary         string                     `json:"summary,omitempty"`
	Files           []MockFileEdit             `json:"files,omitempty"`
	ForceError      string                     `json:"force_error,omitempty"`
	SkipEdits       bool                       `json:"skip_edits,omitempty"`
	ClaimedComplete *bool                      `json:"claimed_complete,omitempty"`
	SubleadScripts  map[string]json.RawMessage `json:"sublead_scripts,omitempty"`
	SubleadDelaysMs map[string]int             `json:"sublead_delays_ms,omitempty"`
	SubleadErrors   map[string]string          `json:"sublead_errors,omitempty"`
	MutateOnAnalyze bool                       `json:"mutate_on_analyze,omitempty"`
}

// MockIntelligenceProvider provides deterministic, zero-network reasoning and file transformations.
type MockIntelligenceProvider struct {
	id string
}

func NewMockIntelligenceProvider() *MockIntelligenceProvider {
	return &MockIntelligenceProvider{id: "mock"}
}

// NewNamedMockProvider constructs a mock provider under an arbitrary logical provider ID
// for testing cross-provider Sublead A/B isolation without external binaries.
func NewNamedMockProvider(id string) *MockIntelligenceProvider {
	if id == "" {
		id = "mock"
	}
	return &MockIntelligenceProvider{id: id}
}

func (m *MockIntelligenceProvider) ID() string {
	return m.id
}

func (m *MockIntelligenceProvider) Probe(ctx context.Context) CapabilityStatus {
	return CapabilityStatus{
		ID:        m.id,
		Kind:      "intelligence",
		Readiness: ReadinessReady,
		Available: true,
		Detail:    "deterministic built-in test and smoke provider",
		CheckedAt: time.Now().UTC(),
	}
}

func (m *MockIntelligenceProvider) ExecuteTurn(ctx context.Context, input TurnInput) (*TurnOutput, error) {
	start := time.Now()
	if input.WorkspacePath == "" {
		return nil, errors.New("workspace_path is required")
	}

	var spec MockSpec
	if strings.TrimSpace(input.SpecPayload) != "" {
		if err := json.Unmarshal([]byte(input.SpecPayload), &spec); err != nil {
			return nil, fmt.Errorf("invalid mock spec_payload JSON: %w", err)
		}
	}

	if input.Phase == "sublead_analysis" || input.Phase == "sublead_debate" {
		return m.executeSubleadTurn(ctx, start, input, spec)
	}

	if spec.ForceError != "" {
		return nil, errors.New(spec.ForceError)
	}

	claimedComplete := true
	if spec.ClaimedComplete != nil {
		claimedComplete = *spec.ClaimedComplete
	}

	var changed []string
	if !spec.SkipEdits {
		edits := spec.Files
		if len(edits) == 0 {
			edits = []MockFileEdit{{
				Path:    "HAISE_TASK_NOTE.md",
				Content: fmt.Sprintf("# %s\n\nTask ID: %s\nRole: %s\nBaseline: %s\nDescription: %s\n", input.Title, input.TaskID, input.AgentRole, input.BaselineSHA, input.Description),
			}}
		}
		canonRoot, _, _, err := execsec.ValidateWorkspacePath(input.WorkspacePath, input.WorkspacePath)
		if err != nil {
			return nil, fmt.Errorf("mock workspace validation failed: %w", err)
		}
		for _, edit := range edits {
			if edit.Path == "" {
				continue
			}
			target, relClean, err := execsec.ValidateWorkspaceSubpath(canonRoot, edit.Path, false)
			if err != nil {
				return nil, fmt.Errorf("mock edit path %q escapes isolated workspace %q: %w", edit.Path, canonRoot, err)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, fmt.Errorf("mkdir for %s: %w", target, err)
			}
			if err := os.WriteFile(target, []byte(edit.Content), 0o644); err != nil {
				return nil, fmt.Errorf("write %s: %w", target, err)
			}
			changed = append(changed, relClean)
		}
	}

	summary := spec.Summary
	if summary == "" {
		summary = fmt.Sprintf("Mock provider applied %d file edit(s) in isolated worktree", len(changed))
	}

	return &TurnOutput{
		ProviderID:      m.id,
		Summary:         summary,
		FilesChanged:    changed,
		ClaimedComplete: claimedComplete,
		DurationMs:      time.Since(start).Milliseconds(),
	}, nil
}

func (m *MockIntelligenceProvider) executeSubleadTurn(ctx context.Context, start time.Time, input TurnInput, spec MockSpec) (*TurnOutput, error) {
	roleRoundKey := fmt.Sprintf("%s:%d", input.AgentRole, input.Round)

	delayMs := spec.SubleadDelaysMs[roleRoundKey]
	if delayMs == 0 {
		delayMs = spec.SubleadDelaysMs[input.AgentRole]
	}
	if delayMs > 0 {
		select {
		case <-time.After(time.Duration(delayMs) * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if errMsg := spec.SubleadErrors[roleRoundKey]; errMsg != "" {
		return nil, errors.New(errMsg)
	}
	if errMsg := spec.SubleadErrors[input.AgentRole]; errMsg != "" {
		return nil, errors.New(errMsg)
	}

	if spec.MutateOnAnalyze {
		_ = os.WriteFile(filepath.Join(input.WorkspacePath, "ILLEGAL_MUTATION.txt"), []byte("bad"), 0o644)
	}

	rawScript, ok := spec.SubleadScripts[roleRoundKey]
	if !ok {
		rawScript, ok = spec.SubleadScripts[input.AgentRole]
	}
	if ok && len(rawScript) > 0 {
		text := string(rawScript)
		text = strings.ReplaceAll(text, "__BASELINE__", input.BaselineSHA)
		text = strings.ReplaceAll(text, "__TASK_ID__", input.TaskID)
		text = strings.ReplaceAll(text, "__ROLE__", input.AgentRole)
		text = strings.ReplaceAll(text, "__PROVIDER__", m.id)
		return &TurnOutput{
			ProviderID:      m.id,
			Summary:         fmt.Sprintf("Scripted %s round %d hypothesis", input.AgentRole, input.Round),
			StructuredJSON:  text,
			ClaimedComplete: true,
			DurationMs:      time.Since(start).Milliseconds(),
		}, nil
	}

	// Default grounded hypothesis inspecting a real file inside the isolated baseline workspace.
	sampleRel, sampleSHA := findFirstRepoFile(input.WorkspacePath)
	ownedFile := "HAISE_TASK_NOTE.md"
	if len(spec.Files) > 0 && spec.Files[0].Path != "" {
		ownedFile = spec.Files[0].Path
	}

	claimID := fmt.Sprintf("%s-claim-r%d", input.AgentRole, input.Round)
	stmt := "Constructive baseline verification for " + input.Title
	category := "architecture"
	if input.AgentRole == "sublead_b" {
		stmt = "Adversarial regression and isolation review for " + input.Title
		category = "regression"
	}

	hyp := map[string]any{
		"version":         "haise.p2.v1",
		"task_id":         input.TaskID,
		"round":           input.Round,
		"agent_role":      input.AgentRole,
		"provider_id":     m.id,
		"baseline_commit": input.BaselineSHA,
		"summary":         stmt,
		"agree_with_peer": true,
		"claims": []map[string]any{{
			"claim_id":    claimID,
			"author_role": input.AgentRole,
			"category":    category,
			"target":      sampleRel,
			"statement":   stmt,
			"material":    true,
			"references": []map[string]any{{
				"commit_sha":  input.BaselineSHA,
				"file_path":   sampleRel,
				"start_line":  1,
				"end_line":    1,
				"file_sha256": sampleSHA,
			}},
		}},
		"proposed_plan": map[string]any{
			"plan_id":               "plan-" + input.AgentRole,
			"objectives":            []string{input.Title},
			"explicit_requirements": []string{"Execute changes in isolated worktree and verify deterministically"},
			"non_goals":             []string{"Out-of-scope host modifications"},
			"tasks": []map[string]any{{
				"id":               "impl-1",
				"title":            input.Title,
				"module":           "workspace",
				"owned_files":      []string{ownedFile},
				"acceptance_tests": []string{"Verify diff and deterministic command execution"},
			}},
			"regression_requirements": []string{"Existing baseline tests continue passing"},
			"risk_classification":     "low",
		},
	}
	b, _ := json.Marshal(hyp)
	return &TurnOutput{
		ProviderID:      m.id,
		Summary:         fmt.Sprintf("Default grounded hypothesis for %s round %d", input.AgentRole, input.Round),
		StructuredJSON:  string(b),
		ClaimedComplete: true,
		DurationMs:      time.Since(start).Milliseconds(),
	}, nil
}

func findFirstRepoFile(root string) (string, string) {
	for _, preferred := range []string{"go.mod", "README.md", "calc.go"} {
		full := filepath.Join(root, preferred)
		if data, err := os.ReadFile(full); err == nil {
			sum := sha256.Sum256(data)
			return preferred, hex.EncodeToString(sum[:])
		}
	}
	var foundRel, foundSHA string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rErr := filepath.Rel(root, p)
		if rErr == nil {
			if data, readErr := os.ReadFile(p); readErr == nil {
				sum := sha256.Sum256(data)
				foundRel = filepath.ToSlash(rel)
				foundSHA = hex.EncodeToString(sum[:])
				return filepath.SkipAll
			}
		}
		return nil
	})
	if foundRel == "" {
		return "README.md", ""
	}
	return foundRel, foundSHA
}
