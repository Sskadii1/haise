package domain

import "testing"

func TestTrivialFastPathTransitions(t *testing.T) {
	steps := []TaskState{
		StateSubmitted,
		StateValidating,
		StateQueued,
		StateExecuting,
		StateVerifying,
		StateReviewing,
		StateAwaitingApproval,
		StateCompleted,
	}
	for i := 0; i < len(steps)-1; i++ {
		if err := ValidateTransition(steps[i], steps[i+1]); err != nil {
			t.Fatalf("expected valid transition %s -> %s, got error: %v", steps[i], steps[i+1], err)
		}
	}
}

func TestComplexEngineeringLoopTransitions(t *testing.T) {
	steps := []TaskState{
		StateSubmitted,
		StateValidating,
		StateQueued,
		StateAnalyzing,
		StateDebating,
		StatePlanning,
		StateExecuting,
		StateVerifying,
		StateReviewing,
		StateCompleted,
	}
	for i := 0; i < len(steps)-1; i++ {
		if err := ValidateTransition(steps[i], steps[i+1]); err != nil {
			t.Fatalf("expected valid transition %s -> %s, got error: %v", steps[i], steps[i+1], err)
		}
	}
}

func TestReworkAndRetryTransitions(t *testing.T) {
	validPairs := [][2]TaskState{
		{StateReviewing, StateReworkRequested},
		{StateAwaitingApproval, StateReworkRequested},
		{StateReworkRequested, StateQueued},
		{StateExecuting, StateRetrying},
		{StateRetrying, StateQueued},
		{StateExecuting, StatePaused},
		{StatePaused, StateExecuting},
		{StatePaused, StateCancelled},
		{StateExecuting, StateCancelling},
		{StateCancelling, StateCancelled},
	}
	for _, p := range validPairs {
		if !CanTransition(p[0], p[1]) {
			t.Fatalf("expected %s -> %s to be allowed", p[0], p[1])
		}
	}
}

func TestIllegalAndTerminalTransitionsRejected(t *testing.T) {
	illegal := [][2]TaskState{
		{StateSubmitted, StateCompleted},
		{StateQueued, StateCompleted},
		{StateExecuting, StateCompleted}, // Cannot bypass VERIFYING and REVIEWING
		{StateCompleted, StateQueued},
		{StateCancelled, StateExecuting},
		{StateFailed, StateQueued},
		{StateEscalated, StateCompleted},
		{StateSubmitted, StateExecuting}, // Must validate & queue first
	}
	for _, p := range illegal {
		if err := ValidateTransition(p[0], p[1]); err == nil {
			t.Fatalf("expected transition %s -> %s to be rejected", p[0], p[1])
		}
	}

	for _, terminal := range []TaskState{StateCompleted, StateCancelled, StateFailed, StateEscalated} {
		if !IsTerminal(terminal) {
			t.Fatalf("expected %s to be terminal", terminal)
		}
	}
	if IsTerminal(StateAwaitingApproval) {
		t.Fatalf("AWAITING_APPROVAL must not be terminal")
	}
}

func TestChildStateMachineTransitions(t *testing.T) {
	steps := []ChildTaskState{
		ChildPending, ChildQueued, ChildRunning, ChildVerifying, ChildAwaitingIntegration, ChildIntegrating, ChildCompleted,
	}
	for i := 0; i < len(steps)-1; i++ {
		if err := ValidateChildTransition(steps[i], steps[i+1]); err != nil {
			t.Fatalf("expected valid child transition %s -> %s: %v", steps[i], steps[i+1], err)
		}
	}
	if err := ValidateChildTransition(ChildPending, ChildCompleted); err == nil {
		t.Fatal("expected illegal child transition PENDING -> COMPLETED to be rejected")
	}
	if !IsChildTerminal(ChildBlockedDependency) || IsChildTerminal(ChildAwaitingIntegration) {
		t.Fatal("unexpected terminal classification for child states")
	}
}
