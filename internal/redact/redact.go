package redact

import (
	"os"
	"regexp"
	"strings"
	"sync"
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
	regexp.MustCompile(`\benr_[A-Za-z0-9]{16,}\b`),
	regexp.MustCompile(`\bnd_[A-Za-z0-9]{16,}\b`),
}

var bearerPattern = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._\-]{8,}`)

// Redactor scrubs explicit secret values, environment tokens, and known token formats from text.
type Redactor struct {
	mu       sync.RWMutex
	seen     map[string]bool
	literals []string
}

// New constructs a Redactor combining explicit secret literals with sensitive environment variables.
func New(extraSecrets ...string) *Redactor {
	r := &Redactor{seen: make(map[string]bool)}
	for _, k := range secretEnvVars {
		r.AddSecret(os.Getenv(k))
	}
	for _, s := range extraSecrets {
		r.AddSecret(s)
	}
	return r
}

// AddSecret registers an additional runtime credential literal for redaction safely across goroutines.
func (r *Redactor) AddSecret(val string) {
	if r == nil {
		return
	}
	val = strings.TrimSpace(val)
	if len(val) <= 6 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = make(map[string]bool)
	}
	if r.seen[val] {
		return
	}
	r.seen[val] = true
	r.literals = append(r.literals, val)
}

// Redact replaces any sensitive literal or token pattern with [REDACTED].
func (r *Redactor) Redact(in string) string {
	if in == "" {
		return ""
	}
	out := in
	if r != nil {
		r.mu.RLock()
		lits := make([]string, len(r.literals))
		copy(lits, r.literals)
		r.mu.RUnlock()
		for _, lit := range lits {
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
