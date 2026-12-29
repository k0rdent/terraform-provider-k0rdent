package realapi

import (
	"testing"
	"time"
)

// TestAFinishedCommandIsNotInterrupted covers a watcher that first runs after
// the command ended and its recorder closed.
func TestAFinishedCommandIsNotInterrupted(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	interrupts := 0
	for range 100 {
		s := &supervised{quit: make(chan struct{}), interrupt: func() { interrupts++ }}
		s.watch(nil, commandLimit{run: time.Minute, grace: time.Minute}, closed, closed, make(chan struct{}), t.Errorf)
	}
	if interrupts > 0 {
		t.Errorf("%d of 100 finished commands were interrupted", interrupts)
	}
}
