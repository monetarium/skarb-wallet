package ui

import (
	"sync/atomic"
	"testing"
	"time"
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
			shut, warn := make(chan struct{}, 2), make(chan struct{}, 1)
			ask := terminateAnswer(&shuttingDown, func() bool { return tc.nothing }, func() { shut <- struct{}{} }, warn)
			if got := ask(); got != tc.answer {
				t.Errorf("answer %v, want %v", got, tc.answer)
			}
			if tc.wantShut {
				select {
				case <-shut:
				case <-time.After(10 * time.Second):
					t.Error("no shutdown, and macOS waits for it")
				}
			}
			if len(shut) != 0 {
				t.Error("a shutdown not asked for")
			}
			if got := len(warn) == 1; got != tc.wantWarn {
				t.Errorf("warning asked for: %v, want %v", got, tc.wantWarn)
			}
			if tc.wantWarn {
				ask() // the first is still unread: this must not block the main thread
			}
		})
	}
}
