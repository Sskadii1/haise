package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MockFileEdit defines a deterministic file edit payload for MockIntelligenceProvider.
type MockFileEdit struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// MockSpec defines optional deterministic instructions embedded in Task.SpecPayload.
type MockSpec struct {
	Summary         string         `json:"summary,omitempty"`
	Files           []MockFileEdit `json:"files,omitempty"`
	ForceError      string         `json:"force_error,omitempty"`
	SkipEdits       bool           `json:"skip_edits,omitempty"`
	ClaimedComplete *bool          `json:"claimed_complete,omitempty"`
}

// MockIntelligenceProvider provides deterministic, zero-network file transformations for tests and P1 smoke runs.
type MockIntelligenceProvider struct {
	id string
}

func NewMockIntelligenceProvider() *MockIntelligenceProvider {
	return &MockIntelligenceProvider{id: "mock"}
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
		cleanRoot := filepath.Clean(input.WorkspacePath)
		for _, edit := range edits {
			if edit.Path == "" {
				continue
			}
			target := filepath.Clean(filepath.Join(cleanRoot, edit.Path))
			rel, err := filepath.Rel(cleanRoot, target)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(edit.Path) {
				return nil, fmt.Errorf("mock edit path %q escapes isolated workspace %q", edit.Path, cleanRoot)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return nil, fmt.Errorf("mkdir for %s: %w", target, err)
			}
			if err := os.WriteFile(target, []byte(edit.Content), 0o644); err != nil {
				return nil, fmt.Errorf("write %s: %w", target, err)
			}
			changed = append(changed, edit.Path)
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
