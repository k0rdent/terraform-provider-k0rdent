//go:build unix && !aix && !solaris

package realapi

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

func TestHardwareLockIsReleasedWhenRunnerIsKilled(t *testing.T) {
	makeRun := func() *hwRun {
		return &hwRun{host: "fake.example", o: newOutput(io.Discard, io.Discard)}
	}
	const workerEnv = "K0RDENT_TEST_REST_LOCK_REPO"
	if repo := os.Getenv(workerEnv); repo != "" {
		runner := makeRun()
		if _, err := runner.setup(repo, execpath.TerraformCLI{}); err != nil {
			t.Fatal(err)
		}
		defer runner.unlock()
		fmt.Println("locked")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}

	repo := t.TempDir()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestHardwareLockIsReleasedWhenRunnerIsKilled$")
	cmd.Env = append(cmd.Environ(), workerEnv+"="+repo)
	cmd.Stderr = os.Stderr
	hold, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState != nil {
			return
		}
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		var exit *exec.ExitError
		if err := cmd.Wait(); err != nil && !errors.As(err, &exit) {
			t.Error(err)
		}
	}()
	ready := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(output).ReadString('\n')
		if err != nil {
			ready <- err.Error()
			return
		}
		ready <- line
	}()
	select {
	case line := <-ready:
		if strings.TrimSpace(line) != "locked" {
			t.Fatalf("runner did not acquire the lock: %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not acquire the lock")
	}
	runner := makeRun()
	defer runner.unlock()
	if _, err := runner.setup(repo, execpath.TerraformCLI{}); err == nil || !strings.Contains(err.Error(), "another hardware run") {
		t.Fatalf("overlapping runner was not refused: %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("runner exited without being killed")
	}
	if _, err := runner.setup(repo, execpath.TerraformCLI{}); err != nil {
		t.Fatalf("the killed runner still holds its lock: %v", err)
	}
}

func TestHardwareTerraformInheritsTheRunLock(t *testing.T) {
	repo := t.TempDir()
	runner := &hwRun{host: "fake.example", o: newOutput(io.Discard, io.Discard)}
	bin := testTerraformCLI(t, stub(t, t.TempDir(), "tf", `
[ "$1" = apply ] && read -r marker <&3 && [ "$marker" = "fixture lock" ]
`))
	defer runner.unlock()
	if _, err := runner.setup(repo, bin); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(repo, realAPIDir, "hardware", runner.host+".lock")
	write(t, lockPath, "fixture lock\n")
	runner.r.dir = runner.dir
	if err := runner.r.step(t.Context(), "apply", runner.dir, tfAction{operation: tfApply}); err != nil {
		t.Fatalf("fake Terraform did not inherit the lock: %v\n%s", err, readText(filepath.Join(runner.dir, "apply.log")))
	}
}
