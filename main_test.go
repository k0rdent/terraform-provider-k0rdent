package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"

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

func TestRunServesProtocolWrapperAndValidatesOptions(t *testing.T) {
	t.Setenv(testmatrix.RecordEnv, "")
	var factory func() tfprotov6.ProviderServer
	serve := func(address string, f func() tfprotov6.ProviderServer, _ ...tf6server.ServeOpt) error {
		if address != "registry.terraform.io/k0rdent/k0rdent" {
			t.Errorf("serve address = %q", address)
		}
		factory = f
		return nil
	}
	opts := providerserver.ServeOpts{Address: "registry.terraform.io/k0rdent/k0rdent"}
	if err := run(nil, serve, opts); err != nil {
		t.Fatal(err)
	}
	if factory == nil {
		t.Fatal("the serve function didn't receive a provider factory")
	}
	if got := fmt.Sprintf("%T", factory()); got != "*provider.redactingProtocolServer" {
		t.Fatalf("the provider factory installed %s, want the diagnostic boundary", got)
	}

	served := false
	err := run(nil, func(string, func() tfprotov6.ProviderServer, ...tf6server.ServeOpt) error {
		served = true
		return nil
	}, providerserver.ServeOpts{})
	if err == nil || !strings.Contains(err.Error(), "Address must be provided") || served {
		t.Fatalf("run with invalid options returned %v and called serve = %t", err, served)
	}
}

func TestProviderServeOptionValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		opts    providerserver.ServeOpts
		wantErr string
	}{
		{name: "default protocol", opts: providerserver.ServeOpts{Address: "registry.terraform.io/k0rdent/k0rdent"}},
		{name: "protocol 5", opts: providerserver.ServeOpts{Address: "registry.terraform.io/k0rdent/k0rdent", ProtocolVersion: 5}},
		{name: "protocol 6", opts: providerserver.ServeOpts{Address: "registry.terraform.io/k0rdent/k0rdent", ProtocolVersion: 6}},
		{name: "missing address", wantErr: "Address must be provided"},
		{name: "short address", opts: providerserver.ServeOpts{Address: "k0rdent/k0rdent"}, wantErr: "expected hostname/namespace/type format"},
		{name: "empty address part", opts: providerserver.ServeOpts{Address: "registry.terraform.io//k0rdent"}, wantErr: "expected hostname/namespace/type format"},
		{name: "unsupported protocol", opts: providerserver.ServeOpts{Address: "registry.terraform.io/k0rdent/k0rdent", ProtocolVersion: 4}, wantErr: "must be 5 or 6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProviderServeOpts(tc.opts)
			if tc.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("validation error = %v, want %q", err, tc.wantErr)
			}
		})
	}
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

func TestProviderHelpExitsSuccessfully(t *testing.T) {
	output, err := launchProvider(t, "", "-h").CombinedOutput()
	if err != nil {
		t.Fatalf("provider -h exited with %v\n%s", err, output)
	}
	text := string(output)
	if !strings.Contains(text, "Usage of k0rdent:") || !strings.Contains(text, "-debug") {
		t.Fatalf("provider -h did not print the flag usage:\n%s", output)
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
