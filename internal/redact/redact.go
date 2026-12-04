package redact

import (
	"os"
	"regexp"
	"strings"
)

var secretEnvVars = []string{
	"GH_TOKEN",
	"GITHUB_TOKEN",
	"COPILOT_GITHUB_TOKEN",
	"OPENAI_API_KEY",
	"ANTHROPIC_API_KEY",
	"GEMINI_API_KEY",
	"HAISE_AUTH_TOKEN",
	"HAISE_TOKEN",
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{30,}`),
}

var bearerPattern = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._\-]{8,}`)

// Redactor scrubs explicit secret values, environment tokens, and known token formats from text.
type Redactor struct {
	literals []string
}

// New constructs a Redactor combining explicit secret literals with sensitive environment variables.
func New(extraSecrets ...string) *Redactor {
	seen := make(map[string]bool)
	var literals []string
	add := func(val string) {
		val = strings.TrimSpace(val)
		if len(val) <= 6 || seen[val] {
			return
		}
		seen[val] = true
		literals = append(literals, val)
	}
	for _, k := range secretEnvVars {
		add(os.Getenv(k))
	}
	for _, s := range extraSecrets {
		add(s)
	}
	return &Redactor{literals: literals}
}

// Redact replaces any sensitive literal or token pattern with [REDACTED].
func (r *Redactor) Redact(in string) string {
	if in == "" {
		return ""
	}
	out := in
	if r != nil {
		for _, lit := range r.literals {
			out = strings.ReplaceAll(out, lit, "[REDACTED]")
		}
	}
	out = bearerPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	for _, pat := range secretPatterns {
		out = pat.ReplaceAllString(out, "[REDACTED]")
	}
	return out
}

// String redacts secrets using process environment variables and standard credential patterns.
func String(in string, extraSecrets ...string) string {
	return New(extraSecrets...).Redact(in)
}
