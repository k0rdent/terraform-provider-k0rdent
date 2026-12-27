package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const bootstrapProcessEnv = "K0RDENT_BOOTSTRAP_TEST_PROCESS"

func TestMain(m *testing.M) {
	if os.Getenv(bootstrapProcessEnv) == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func launchProvider(t *testing.T, record string, args ...string) *exec.Cmd {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The child stays alive until its cleanup sends the shutdown signal.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), bootstrapProcessEnv+"=1", testmatrix.RecordEnv+"="+record, "TF_PLUGIN_MAGIC_COOKIE=")
	return cmd
}

func TestProviderDebugAdvertisesProtocol6(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "", "-debug")
	stdout, pipeErr := cmd.StdoutPipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var stopErr error
		if runtime.GOOS == "windows" {
			stopErr = cmd.Process.Kill()
		} else {
			stopErr = cmd.Process.Signal(os.Interrupt)
		}
		if stopErr != nil && !errors.Is(stopErr, os.ErrProcessDone) {
			t.Errorf("could not stop the debug provider: %v", stopErr)
		}
		if waitErr := cmd.Wait(); waitErr != nil && runtime.GOOS != "windows" {
			t.Errorf("debug provider did not exit cleanly: %v", waitErr)
		}
	})

	scan := bufio.NewScanner(stdout)
	var raw string
	for scan.Scan() {
		line := scan.Text()
		start, end := strings.IndexByte(line, '{'), strings.LastIndexByte(line, '}')
		if strings.Contains(line, "TF_REATTACH_PROVIDERS=") && start >= 0 && end > start {
			raw = line[start : end+1]
			break
		}
	}
	if raw == "" {
		t.Fatalf("provider did not advertise a Terraform reattach configuration: %v", scan.Err())
	}

	var configs map[string]struct {
		Protocol        string
		ProtocolVersion int
		Pid             int
		Test            bool
		Addr            struct{ Network, String string }
	}
	if err := json.Unmarshal([]byte(raw), &configs); err != nil {
		t.Fatal(err)
	}
	config := configs["registry.terraform.io/k0rdent/k0rdent"]
	if len(configs) != 1 || config.Protocol != "grpc" || config.ProtocolVersion != 6 || config.Pid != cmd.Process.Pid || !config.Test {
		t.Fatalf("reattach configuration does not describe this protocol 6 provider: %s", raw)
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), config.Addr.Network, config.Addr.String)
	if err != nil {
		t.Fatalf("advertised endpoint did not accept a connection: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestProviderRecordingRejectsRelativePath(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "relative-record.json")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(output), "isn't an absolute path") {
		t.Fatalf("provider did not reject the relative matrix record path: %v\n%s", err, output)
	}
}
