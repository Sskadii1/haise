package domain

import "fmt"

// allowedTransitions encodes the deterministic HAISE task state machine.
var allowedTransitions = map[TaskState]map[TaskState]bool{
	StateSubmitted: {
		StateValidating: true,
		StateCancelling: true,
		StateFailed:     true,
	},
	StateValidating: {
		StateQueued:     true,
		StateCancelling: true,
		StateFailed:     true,
		StateEscalated:  true,
	},
	StateQueued: {
		StateAnalyzing:  true, // complex task path
		StateExecuting:  true, // trivial fast-path
		StatePaused:     true,
		StateCancelling: true,
		StateCancelled:  true,
		StateFailed:     true,
		StateEscalated:  true,
	},
	StateAnalyzing: {
		StateDebating:   true,
		StatePlanning:   true,
		StateRetrying:   true,
		StatePaused:     true,
		StateCancelling: true,
		StateFailed:     true,
		StateEscalated:  true,
	},
	StateDebating: {
		StatePlanning:   true,
		StateRetrying:   true,
		StatePaused:     true,
		StateCancelling: true,
		StateFailed:     true,
		StateEscalated:  true,
	},
	StatePlanning: {
		StateExecuting:  true,
		StateRetrying:   true,
		StatePaused:     true,
		StateCancelling: true,
		StateFailed:     true,
		StateEscalated:  true,
	},
	StateExecuting: {
		StateVerifying:  true,
		StateRetrying:   true,
		StatePaused:     true,
		StateCancelling: true,
		StateFailed:     true,
		StateEscalated:  true,
	},
	StateVerifying: {
		StateReviewing:       true,
		StateReworkRequested: true,
		StateRetrying:        true,
		StatePaused:          true,
		StateCancelling:      true,
		StateFailed:          true,
		StateEscalated:       true,
	},
	StateReviewing: {
		StateAwaitingApproval: true,
		StateCompleted:        true,
		StateReworkRequested:  true,
		StateRetrying:         true,
		StatePaused:           true,
		StateCancelling:       true,
		StateFailed:           true,
		StateEscalated:        true,
	},
	StateAwaitingApproval: {
		StateCompleted:       true,
		StateReworkRequested: true,
		StatePaused:          true,
		StateCancelling:      true,
		StateFailed:          true,
		StateEscalated:       true,
	},
	StateReworkRequested: {
		StateQueued:     true,
		StateCancelling: true,
		StateEscalated:  true,
		StateFailed:     true,
	},
	StateRetrying: {
		StateQueued:     true,
		StateCancelling: true,
		StateEscalated:  true,
		StateFailed:     true,
	},
	StatePaused: {
		StateQueued:     true,
		StateAnalyzing:  true,
		StateDebating:   true,
		StatePlanning:   true,
		StateExecuting:  true,
		StateVerifying:  true,
		StateReviewing:  true,
		StateAwaitingApproval: true,
		StateCancelling: true,
		StateCancelled:  true,
	},
	StateCancelling: {
		StateCancelled: true,
		StateFailed:    true,
	},
	StateCancelled: {},
	StateCompleted: {},
	StateFailed:    {},
	StateEscalated: {},
}

// CanTransition returns true if transitioning from -> to is permitted by the state machine.
func CanTransition(from, to TaskState) bool {
	targets, ok := allowedTransitions[from]
	if !ok {
		return false
	}
	return targets[to]
}

// ValidateTransition returns an error if transitioning from -> to is illegal.
func ValidateTransition(from, to TaskState) error {
	if !CanTransition(from, to) {
		return fmt.Errorf("invalid task state transition: %s -> %s", from, to)
	}
	return nil
}

// IsTerminal reports whether the task state is final and immutable.
func IsTerminal(state TaskState) bool {
	switch state {
	case StateCompleted, StateCancelled, StateFailed, StateEscalated:
		return true
	default:
		return false
	}
}

// IsInFlight reports whether a state represents active non-queued execution that requires recovery on restart.
func IsInFlight(state TaskState) bool {
	switch state {
	case StateValidating, StateAnalyzing, StateDebating, StatePlanning, StateExecuting, StateVerifying, StateReviewing, StateRetrying, StateReworkRequested, StateCancelling:
		return true
	default:
		return false
	}
}
