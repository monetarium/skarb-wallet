package ui

import (
	"sync/atomic"
	"testing"
)

// TestTerminateAnswer covers macOS asking to terminate the app: Skarb shuts
// down and ends itself, or shows the quit warning.
func TestTerminateAnswer(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		shuttingDown, nothing      bool
		answer, wantShut, wantWarn bool
	}{
		{"nothing open", false, true, true, true, false},
		{"something open", false, false, false, false, true},
		{"shutting down", true, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var shuttingDown atomic.Bool
			shuttingDown.Store(tc.shuttingDown)
			shut, warn := make(chan struct{}, 1), make(chan struct{}, 1)
			ask := terminateAnswer(&shuttingDown, func() bool { return tc.nothing }, shut, warn)
			for range 2 { // the second finds the first unread and must not block
				if got := ask(); got != tc.answer {
					t.Errorf("answer %v, want %v", got, tc.answer)
				}
			}
			if got := len(shut) == 1; got != tc.wantShut {
				t.Errorf("shutdown asked for: %v, want %v", got, tc.wantShut)
			}
			if got := len(warn) == 1; got != tc.wantWarn {
				t.Errorf("warning asked for: %v, want %v", got, tc.wantWarn)
			}
		})
	}
}
