//go:build unix && !aix && !solaris

package realapi

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestSweepWriterStopsWaitingForHeldLock(t *testing.T) {
	t.Parallel()
	list := sweepTestList(newSweepTestList(t, sweepTestEndpoint), sweepTestEndpoint)
	holder, err := os.Open(list.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if lockErr := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); lockErr != nil {
		t.Fatal(lockErr)
	}

	done := make(chan error, 1)
	go func() { done <- RecordHardwareName(list, "cluster", "ours") }()
	select {
	case writeErr := <-done:
		if !errors.Is(writeErr, os.ErrDeadlineExceeded) {
			t.Fatalf("writing with the lock held returned %v, want a deadline error", writeErr)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("the writer is still waiting for the lock")
	}

	records, err := ReadHardwareSweep(list.Path, list.Run, list.Endpoint)
	if err != nil || len(records.Names) != 0 || len(records.Damaged) != 0 {
		t.Fatalf("after the deadline the list contained %+v, read error %v", records, err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	if err := RecordHardwareName(list, "cluster", "ours"); err != nil {
		t.Fatal(err)
	}
}
