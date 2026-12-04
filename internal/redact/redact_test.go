package redact

import (
	"strings"
	"testing"
)

func TestRedactorScrubsPatternsAndLiterals(t *testing.T) {
	t.Setenv("COPILOT_GITHUB_TOKEN", "copilot_secret_value_998877")
	r := New("explicit-operator-token-xyz")

	samples := []string{
		"Authorization: Bearer abcdef1234567890",
		"OPENAI_API_KEY=sk-proj-1234567890abcdefABCDEF",
		"gh=ghp_1234567890abcdef1234567890abcdef",
		"pat=github_pat_11AA22BB33CC44DD55EE66FF778899",
		"gemini=AIzaSyDummyKey1234567890123456789012345",
		"env=copilot_secret_value_998877",
		"op=explicit-operator-token-xyz",
	}

	for _, s := range samples {
		out := r.Redact(s)
		if !strings.Contains(out, "[REDACTED]") {
			t.Fatalf("expected %q to be redacted, got %q", s, out)
		}
	}

	benign := "commit 6bcfbb4 passed 23/23 tests"
	if got := r.Redact(benign); got != benign {
		t.Fatalf("benign string altered: %q -> %q", benign, got)
	}
}
