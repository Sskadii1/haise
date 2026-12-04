package debate

import (
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

// DebatePolicy defines bounded adaptive debate limits per complexity tier.
// These are initial engineering heuristics rather than empirically tuned parameters.
type DebatePolicy struct {
	SkipDebate                  bool          `json:"skip_debate"`
	MaxDebateRounds             int           `json:"max_debate_rounds"`
	MaxProviderCalls            int           `json:"max_provider_calls"`
	MaxWallClock                time.Duration `json:"max_wall_clock"`
	EscalateOnUnresolved        bool          `json:"escalate_on_unresolved"`
	MaxRepeatedArguments        int           `json:"max_repeated_arguments"`
	MaxNoProgressRounds         int           `json:"max_no_progress_rounds"`
	StrictUncertaintyEscalation bool          `json:"strict_uncertainty_escalation"`
}

// PolicyForTask computes bounded debate policy from task complexity and explicit limits.
func PolicyForTask(task domain.Task) DebatePolicy {
	var pol DebatePolicy
	switch task.Complexity {
	case domain.ComplexityTrivial, "":
		pol = DebatePolicy{
			SkipDebate: true,
		}
	case domain.ComplexityStandard:
		pol = DebatePolicy{
			MaxDebateRounds:      1,
			MaxProviderCalls:     6,
			MaxWallClock:         60 * time.Second,
			EscalateOnUnresolved: true,
			MaxRepeatedArguments: 2,
			MaxNoProgressRounds:  2,
		}
	case domain.ComplexityHighUncertainty:
		pol = DebatePolicy{
			MaxDebateRounds:             3,
			MaxProviderCalls:            10,
			MaxWallClock:                120 * time.Second,
			EscalateOnUnresolved:        true,
			MaxRepeatedArguments:        2,
			MaxNoProgressRounds:         2,
			StrictUncertaintyEscalation: true,
		}
	default: // ComplexityComplex
		pol = DebatePolicy{
			MaxDebateRounds:      3,
			MaxProviderCalls:     10,
			MaxWallClock:         120 * time.Second,
			EscalateOnUnresolved: true,
			MaxRepeatedArguments: 2,
			MaxNoProgressRounds:  2,
		}
	}

	if !pol.SkipDebate {
		if task.MaxDebateRounds > 0 {
			pol.MaxDebateRounds = task.MaxDebateRounds
		}
		if task.MaxProviderCalls > 0 {
			pol.MaxProviderCalls = task.MaxProviderCalls
		}
		if task.DebateBudgetSeconds > 0 {
			pol.MaxWallClock = time.Duration(task.DebateBudgetSeconds) * time.Second
		}
	}
	return pol
}
