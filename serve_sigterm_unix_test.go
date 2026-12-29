//go:build unix

package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const servedByCLI = "TF_PLUGIN_MAGIC_COOKIE=d602bf8f470bc67ca7faa0386276bbdd4330efaf76d1a219cb4d6991ca9872b2"

// This test's process stands in for the CLI, so the provider's parent is
// alive throughout.
func TestProviderOutlivesSIGTERMWhileItsCLIRuns(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "")
	cmd.Env = append(cmd.Env, servedByCLI)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	t.Cleanup(func() {
		if killErr := cmd.Process.Kill(); killErr != nil {
			t.Error(killErr)
		}
		<-ended
		requireSignaled(t, cmd, syscall.SIGKILL)
	})
	output := bufio.NewReader(stdout)
	line, err := output.ReadString('\n')
	// The provider holds its output open until it exits.
	go func() {
		defer close(ended)
		if _, copyErr := io.Copy(io.Discard, output); copyErr != nil {
			t.Error(copyErr)
		}
	}()
	handshake := strings.Split(line, "|")
	if err != nil || len(handshake) < 5 {
		t.Fatalf("handshake %q: %v", line, err)
	}
	for range 2 {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ended:
			t.Fatal("the provider ended on a SIGTERM while its CLI ran")
		case <-time.After(4 * orphanCheckInterval):
		}
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), handshake[2], handshake[3])
		if err != nil {
			t.Fatalf("the provider stopped serving after a SIGTERM: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A shell stands in for the CLI, so the test can kill the provider's parent.
// The provider's output stays open, so only the check of its parent ends it.
func TestProviderEndsOnSIGTERMOnceItsCLIIsGone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		sigtermBefore bool
	}{{"signal then kill", true}, {"kill then signal", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			direct := launchProvider(t, "")
			cli := exec.CommandContext(t.Context(), "sh", "-c", `"$0" 2>/dev/null & echo "pid $!"; wait`, direct.Path)
			cli.Dir, cli.Env = direct.Dir, append(direct.Env, servedByCLI)
			output, err := cli.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = cli.Start(); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(output)
			pid := 0
			for served := false; pid == 0 || !served; {
				if !lines.Scan() {
					t.Fatalf("the provider never served: %v", lines.Err())
				}
				if text, ok := strings.CutPrefix(lines.Text(), "pid "); ok {
					if pid, err = strconv.Atoi(text); err != nil {
						t.Fatal(err)
					}
				} else {
					served = strings.Count(lines.Text(), "|") >= 4
				}
			}
			// The output ends once the shell and the provider have both exited.
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				for lines.Scan() {
				}
			}()
			terminate := func() {
				if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
					t.Error(err)
				}
			}
			if tc.sigtermBefore {
				terminate()
				select {
				case <-ended:
					t.Fatal("the provider ended while its CLI ran")
				case <-time.After(4 * orphanCheckInterval):
				}
			}
			if err := cli.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if !tc.sigtermBefore {
				terminate()
			}
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Errorf("the provider still runs 5 seconds after its CLI was killed")
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
					t.Error(err)
				}
				<-ended
			}
			requireSignaled(t, cli, syscall.SIGKILL)
		})
	}
}

// No CLI ends a provider started with -debug, so SIGTERM has to.
func TestProviderDebugStopsOnSIGTERM(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "", "-debug")
	stderr, ok := cmd.Stderr.(*bytes.Buffer)
	if !ok {
		t.Fatal("command stderr is not a bytes.Buffer")
	}
	if _, err := providerAdvertisement(cmd, stderr); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	requireSignaled(t, cmd, syscall.SIGTERM)
}

func requireSignaled(t *testing.T, cmd *exec.Cmd, want syscall.Signal) {
	t.Helper()
	err := cmd.Wait()
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != want {
		t.Errorf("the process ended with %v, want %s", err, want)
	}
}
