//go:build unix

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func TestReleaseCheckSecondInterrupt(t *testing.T) {
	const helper = "RELEASE_TEST_INTERRUPT_HELPER"
	if os.Getenv(helper) == "1" {
		runReleaseCheckCommand("interrupt-test", nil, cliout.New(os.Stdout), cliout.New(os.Stderr),
			func(ctx context.Context, _ env, out io.Writer) error {
				fmt.Fprintln(out, "waiting for interrupt")
				<-ctx.Done()
				fmt.Fprintln(out, "cleaning up")
				_, err := io.Copy(io.Discard, os.Stdin)
				return errors.Join(ctx.Err(), err)
			})
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReleaseCheckSecondInterrupt$")
	cmd.Env = append(os.Environ(), helper+"=1")
	if _, pipeErr := cmd.StdinPipe(); pipeErr != nil {
		t.Fatal(pipeErr)
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if startErr := cmd.Start(); startErr != nil {
		t.Fatal(startErr)
	}
	t.Cleanup(func() {
		if cmd.ProcessState != nil {
			return
		}
		cancel()
		var exitErr *exec.ExitError
		if waitErr := cmd.Wait(); waitErr != nil && !errors.As(waitErr, &exitErr) {
			t.Error(waitErr)
		}
	})
	lines := bufio.NewScanner(pipe)
	for _, want := range []string{"waiting for interrupt", "cleaning up"} {
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("want %q before Ctrl-C, got %q (%v)", want, lines.Text(), lines.Err())
		}
		if signalErr := cmd.Process.Signal(os.Interrupt); signalErr != nil {
			t.Fatal(signalErr)
		}
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("second Ctrl-C should terminate the release check during cleanup, got %v", err)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGINT {
		t.Fatalf("second Ctrl-C should terminate with SIGINT, got %v", err)
	}
}
