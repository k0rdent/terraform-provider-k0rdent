package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestHardwareChildProbeReleasesItsLockDuringUnrelatedExecs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stop := make(chan struct{})
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					if err := exec.Command("/bin/true").Run(); err != nil {
						t.Error(err)
						return
					}
				}
			}
		})
	}
	defer func() {
		close(stop)
		workers.Wait()
	}()
	for range 512 {
		if locked, pid, err := hardwareChildStatus(dir); locked || pid != 0 || err != nil {
			t.Fatalf("no hardware child was started, but the probe reported lock=%v, pid=%d, error=%v", locked, pid, err)
		}
	}
}

func TestResumeIgnoresAReusedHardwareGroup(t *testing.T) {
	d, _ := evidenceDriver(t)
	group := syscall.Getpgrp()
	raw, err := json.Marshal(d.progress)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if decodeErr := json.Unmarshal(raw, &saved); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	saved["in_flight"] = map[string]int{"apply": group}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	saved["in_flight_birth"] = map[string]string{"apply": strings.TrimSpace(string(boot)) + ":0"}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), saved); err != nil {
		t.Fatal(err)
	}
	if err := d.loadProgress(); err != nil {
		t.Errorf("resume rejected a different process group with the same number %d: %v", group, err)
	}
}

func TestResumeFindsADetachedChildThatClosedTheLock(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.groupGrace = 20 * time.Millisecond
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	cmd := exec.Command("/bin/bash", "-c", "set -m; (exec 3>&-; exec cat <&1 >/dev/null) & exit 0")
	cmd.Stdout = reader
	err = d.runChild(t.Context(), cmd, upgradeStep, "attempt")
	if err != nil {
		t.Fatalf("the step and its process group did not end: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.checkResume(d.progress); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("resume beside the detached child returned %v", err)
	}
	sweep := exec.Command("/bin/sh", "-c", "exit 0")
	if err := d.runChild(t.Context(), sweep, releaseStep{hardwareTerraform, stepSweep}, "sweep"); err == nil {
		t.Error("the sweep started beside the detached child")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !testwait.Within(t.Context(), 5*time.Second, 10*time.Millisecond, func(context.Context) bool { return d.childrenGone() == nil }) {
		t.Error("cleanup remained blocked after the detached child exited")
	}
}
