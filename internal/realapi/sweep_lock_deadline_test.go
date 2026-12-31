//go:build (unix && !aix && !solaris) || windows

package realapi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHardwareSweepWriterStopsAtLockDeadline(t *testing.T) {
	t.Parallel()
	list := SweepList{Path: filepath.Join(t.TempDir(), "names"), Run: "lock-test", Endpoint: "https://api.example.test"}
	if err := StartHardwareSweep(list.Path, list.Run, list.Endpoint); err != nil {
		t.Fatal(err)
	}
	holder, openErr := os.OpenFile(list.Path, os.O_APPEND|os.O_RDWR, 0)
	if openErr != nil {
		t.Fatal(openErr)
	}
	t.Cleanup(func() { _ = holder.Close() })
	if err := lockSweepFile(holder); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.WriteString("cluster\tfragment"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- RecordHardwareName(list, "cluster", "ours") }()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("second writer returned %v, want the lock deadline", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("the writer stayed blocked on the torn record")
	}
	got, err := ReadHardwareSweep(list.Path, list.Run, list.Endpoint)
	if err != nil || len(got.Damaged) != 1 || len(got.Names) != 0 {
		t.Fatalf("the blocked writer changed the list: %+v, %v", got, err)
	}
}
