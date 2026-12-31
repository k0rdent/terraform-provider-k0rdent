//go:build windows

package realapi

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsDirectoryOwnershipIsExplicitlyUnsupported(t *testing.T) {
	err := checkDirectoryOwnership("run", nil)
	if err == nil || !strings.Contains(err.Error(), "not supported on Windows") {
		t.Fatalf("Windows ownership check returned %v, want an explicit unsupported-platform error", err)
	}
}

func TestWindowsHardwareLockStaysHeldByTheChild(t *testing.T) {
	const child = "K0RDENT_TEST_WINDOWS_LOCK_CHILD"
	if os.Getenv(child) == "1" {
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "hardware.lock")
	lock, err := openHardwareLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestWindowsHardwareLockStaysHeldByTheChild$")
	cmd.Env = append(cmd.Environ(), child+"=1")
	hold, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	inheritHardwareLock(cmd, lock)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = hold.Close()
			_ = cmd.Wait()
		}
	}()
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := openHardwareLockFile(path)
	if other != nil {
		_ = other.Close()
	}
	if !errors.Is(err, errHardwareLocked) {
		t.Fatalf("the child did not hold the lock: %v", err)
	}
	if err := hold.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	other, err = openHardwareLockFile(path)
	if err != nil {
		t.Fatalf("the child kept the lock after exit: %v", err)
	}
	_ = other.Close()
}
