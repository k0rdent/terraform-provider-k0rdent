package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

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
	if record != "" {
		bin = buildProviderForBootstrapTest(t, "testmatrix")
	}
	// The child stays alive until its cleanup sends the shutdown signal.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Environ(), bootstrapProcessEnv+"=1", testmatrix.RecordEnv+"="+record, "TF_PLUGIN_MAGIC_COOKIE=")
	cmd.Stderr = new(bytes.Buffer)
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

	serveErr := errors.New("serve failed")
	if err := run(nil, func(string, func() tfprotov6.ProviderServer, ...tf6server.ServeOpt) error {
		return serveErr
	}, opts); !errors.Is(err, serveErr) {
		t.Fatalf("run with a failing serve returned %v, want %v", err, serveErr)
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

func providerAdvertisement(cmd *exec.Cmd, stderr *bytes.Buffer) (string, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	scan := bufio.NewScanner(stdout)
	for scan.Scan() {
		line := scan.Text()
		start, end := strings.IndexByte(line, '{'), strings.LastIndexByte(line, '}')
		if strings.Contains(line, "TF_REATTACH_PROVIDERS=") && start >= 0 && end > start {
			return line[start : end+1], nil
		}
	}
	waitErr := cmd.Wait()
	return "", fmt.Errorf("provider did not advertise a Terraform reattach configuration: scan=%v, wait=%v, stderr=%q", scan.Err(), waitErr, stderr.String())
}

func TestProviderDebugAdvertisesProtocol6(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "", "-debug")
	stderr, ok := cmd.Stderr.(*bytes.Buffer)
	if !ok {
		t.Fatal("command stderr is not a bytes.Buffer")
	}
	waited := false
	t.Cleanup(func() {
		if waited {
			return
		}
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

	raw, err := providerAdvertisement(cmd, stderr)
	if err != nil {
		waited = true
		t.Fatal(err)
	}

	var configs map[string]struct {
		Protocol        string
		ProtocolVersion int
		Pid             int
		Test            bool
		Addr            struct{ Network, String string }
	}
	if configErr := json.Unmarshal([]byte(raw), &configs); configErr != nil {
		t.Fatal(configErr)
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
	cmd := launchProvider(t, "", "-h")
	cmd.Stderr = nil
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("provider -h exited with %v\n%s", err, output)
	}
	text := string(output)
	if !strings.Contains(text, "Usage of k0rdent:") || !strings.Contains(text, "-debug") {
		t.Fatalf("provider -h did not print the flag usage:\n%s", output)
	}
}

func TestProviderDebugReportsStartupFailure(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "relative-record.json", "-debug")
	stderr, ok := cmd.Stderr.(*bytes.Buffer)
	if !ok {
		t.Fatal("provider stderr isn't captured")
	}
	_, err := providerAdvertisement(cmd, stderr)
	if err == nil || !strings.Contains(err.Error(), "isn't an absolute path") {
		t.Fatalf("provider startup error wasn't preserved: %v", err)
	}
}

func TestProviderRecordingRejectsRelativePath(t *testing.T) {
	t.Parallel()
	cmd := launchProvider(t, "relative-record.json")
	_, err := cmd.Output()
	stderr, ok := cmd.Stderr.(*bytes.Buffer)
	if !ok {
		t.Fatal("command stderr is not a bytes.Buffer")
	}
	output := stderr.String()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(output, "isn't an absolute path") {
		t.Fatalf("provider did not reject the relative matrix record path: %v\n%s", err, output)
	}
}

func buildProviderForBootstrapTest(t *testing.T, tags string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "provider")
	args := []string{"build", "-o", binary}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	cmd := exec.Command("go", append(args, ".")...)
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build with tags %q: %v\n%s", tags, err, output)
	}
	return binary
}

func TestReleaseBuildOmitsTestRecorder(t *testing.T) {
	recorderError := func(binary string) string {
		t.Helper()
		cmd := exec.Command(binary)
		cmd.Env = append(os.Environ(), testmatrix.RecordEnv+"=relative-record.json", "TF_PLUGIN_MAGIC_COOKIE=")
		output, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("provider accepted a test recorder environment and exited successfully: %s", output)
		}
		return string(output)
	}
	if output := recorderError(buildProviderForBootstrapTest(t, "")); strings.Contains(output, "isn't an absolute path") {
		t.Fatalf("release build accepted the test recorder: %s", output)
	}
	if output := recorderError(buildProviderForBootstrapTest(t, "testmatrix")); !strings.Contains(output, "isn't an absolute path") {
		t.Fatalf("test build lost the test recorder: %s", output)
	}
}

// Under -debug one process serves many plans, and Terraform configures the
// provider again for each. Two creates with one token are refused in one plan,
// and the next plan starts with nothing planned.
func TestDebugChecksDuplicateTokensInEachPlan(t *testing.T) {
	t.Setenv(testmatrix.RecordEnv, "")
	t.Setenv("K0RDENT_CLIENT_ID", "example")
	t.Setenv("K0RDENT_CLIENT_SECRET", "example")
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	value := func(typ tftypes.Type, fields map[string]string) *tfprotov6.DynamicValue {
		var v any
		if fields != nil {
			attrs := map[string]tftypes.Value{}
			obj, ok := typ.(tftypes.Object)
			if !ok {
				t.Fatalf("schema has type %T, want object", typ)
			}
			for name, at := range obj.AttributeTypes {
				attrs[name] = tftypes.NewValue(at, nil)
				if s, ok := fields[name]; ok {
					attrs[name] = tftypes.NewValue(at, s)
				}
			}
			v = attrs
		}
		dv, err := tfprotov6.NewDynamicValue(typ, tftypes.NewValue(typ, v))
		if err != nil {
			t.Fatal(err)
		}
		return &dv
	}
	serve := func(_ string, f func() tfprotov6.ProviderServer, _ ...tf6server.ServeOpt) error {
		const name = "k0rdent_project"
		for i := 0; i < 2; i++ {
			ps := f()
			schema, err := ps.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
			if err != nil {
				return err
			}
			cfg := value(schema.Provider.ValueType(), map[string]string{"endpoint": server.URL, "region": "test"})
			configured, err := ps.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: cfg})
			if err != nil {
				return err
			}
			for _, d := range configured.Diagnostics {
				if d.Severity == tfprotov6.DiagnosticSeverityError {
					t.Fatal(d.Summary, d.Detail)
				}
			}
			typ := schema.ResourceSchemas[name].ValueType()
			obj := value(typ, map[string]string{"create_token": "same", "display_name": "test", "organization_id": "org", "region": "test"})
			for _, second := range []bool{false, true} {
				plan, err := ps.PlanResourceChange(t.Context(), &tfprotov6.PlanResourceChangeRequest{TypeName: name, Config: obj, PriorState: value(typ, nil), ProposedNewState: obj})
				if err != nil {
					return err
				}
				if duplicate := refusesDuplicateToken(t, plan.Diagnostics); duplicate != second {
					t.Fatalf("configuration %d, second address = %t: duplicate token refusal = %t", i+1, second, duplicate)
				}
			}
		}
		return nil
	}
	if err := run([]string{"-debug"}, serve, providerserver.ServeOpts{Address: "registry.terraform.io/k0rdent/k0rdent"}); err != nil {
		t.Fatal(err)
	}
}

func refusesDuplicateToken(t *testing.T, diags []*tfprotov6.Diagnostic) bool {
	t.Helper()
	refused := false
	for _, d := range diags {
		if d.Severity != tfprotov6.DiagnosticSeverityError {
			continue
		}
		if !strings.Contains(d.Summary, "Duplicate create token") {
			t.Fatal(d.Summary, d.Detail)
		}
		refused = true
	}
	return refused
}
