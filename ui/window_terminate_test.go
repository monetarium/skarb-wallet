package ui

import (
	"sync/atomic"
	"testing"
)

// TestTerminateAnswer covers macOS asking to terminate the app: Skarb ends
// itself, or shows the quit warning, and is never ended by macOS.
func TestTerminateAnswer(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		shuttingDown, ending, nothing bool
		answer, wantEnding, signalled bool
	}{
		{"nothing open", false, false, true, true, true, true},
		{"something open", false, false, false, false, false, true},
		{"asked again", false, true, false, true, true, false},
		{"shutting down", true, false, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var shuttingDown, ending atomic.Bool
			shuttingDown.Store(tc.shuttingDown)
			ending.Store(tc.ending)
			asked := make(chan struct{}, 1)
			ask := terminateAnswer(&shuttingDown, &ending, func() bool { return tc.nothing }, asked)
			if got := ask(); got != tc.answer {
				t.Errorf("answer %v, want %v", got, tc.answer)
			}
			if got := ending.Load(); got != tc.wantEnding {
				t.Errorf("ending %v, want %v", got, tc.wantEnding)
			}
			if got := len(asked) == 1; got != tc.signalled {
				t.Errorf("signalled %v, want %v", got, tc.signalled)
			}
		})
	}

	t.Run("nothing open with a signal waiting", func(t *testing.T) {
		var shuttingDown, ending atomic.Bool
		asked := make(chan struct{}, 1)
		open := true
		ask := terminateAnswer(&shuttingDown, &ending, func() bool { return !open }, asked)
		if ask() {
			t.Fatal("ends with something open")
		}
		open = false
		if !ask() || !ending.Load() {
			t.Error("the loop is not told to end once nothing is open")
		}
	})
}
