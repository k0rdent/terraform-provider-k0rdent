package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const demoVersion = "0.0.0-demo"

const (
	flagAutoApprove      = "-auto-approve"
	flagDetailedExitcode = "-detailed-exitcode"
	flagNoInput          = "-input=false"
	flagNoColor          = "-no-color"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type failure string

func (f failure) Error() string { return string(f) }

func die(format string, args ...any) error { return failure(fmt.Sprintf(format, args...)) }

type demo struct {
	repo, runDir, tfDir        string
	portFile, secretsFile, log string
	tfBin                      execpath.TerraformCLI
	endpoint                   string
	env                        []string
	openRoot                   func(string) (*os.Root, error)
	afterOwnership             func()
	// stdout and stderr are as given, so a subprocess on a terminal keeps it.
	// The demo's own lines go through out and errOut.
	stdout, stderr                io.Writer
	out, errOut                   *cliout.Writer
	bold, dim, green, yellow, red string
	reset                         string
	interrupted                   atomic.Bool
	started                       bool
	keep                          bool
	fake                          *fakeserver.Fake
}

func run(args []string, stdout, stderr io.Writer) int {
	mode := "run"
	if len(args) > 0 {
		mode = args[0]
	}
	d, err := newDemo(stdout, stderr)
	if err == nil {
		switch mode {
		case "run":
			err = d.runAll()
		case "setup", "up":
			err = d.setup()
		case "cleanup", "down":
			err = d.cleanup()
		case "env", "demo-env":
			err = d.printEnvOfRunning()
		case "session":
			err = d.session()
		default:
			err = die("unknown command %s; use run, setup, session, env or cleanup", mode)
		}
	}
	if err == nil {
		err = errors.Join(d.out.Err(), d.errOut.Err())
	}
	if err != nil {
		red, reset := "", ""
		if d != nil {
			red, reset = d.red, d.reset
		}
		cliout.New(stderr).Printf("\n%s   ✗ %s%s\n\n", red, err.Error(), reset)
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return 128 + int(status.Signal())
			}
			return exit.ExitCode()
		}
		return 1
	}
	return 0
}

func repoRoot() (string, error) {
	if mod, ok := quiet.Run(nil, "", exec.Command("go", "env", "GOMOD")); ok && strings.HasSuffix(strings.TrimSpace(mod), "go.mod") {
		return filepath.Dir(strings.TrimSpace(mod)), nil
	}
	return "", errors.New("run it from inside the repository")
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func newDemo(stdout, stderr io.Writer) (*demo, error) {
	repo, err := repoRoot()
	if err != nil {
		return nil, err
	}
	d := &demo{repo: repo, stdout: stdout, stderr: stderr, out: cliout.New(stdout), errOut: cliout.New(stderr),
		env: os.Environ(), openRoot: os.OpenRoot}
	if isTerminal(stdout) {
		d.bold, d.dim, d.green, d.yellow, d.red, d.reset = "\033[1m", "\033[2m", "\033[32m", "\033[33m", "\033[31m", "\033[0m"
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(repo, p)
	}
	d.runDir = abs(cmp.Or(os.Getenv("DEMO_RUN_DIR"), ".demo"))
	d.tfDir = abs(cmp.Or(os.Getenv("DEMO_TF_DIR"), filepath.Join(d.runDir, "terraform")))
	d.portFile = filepath.Join(d.runDir, "endpoint")
	d.secretsFile = filepath.Join(d.runDir, "fake-secrets.env")
	d.log = filepath.Join(d.runDir, "fake.log")
	return d, nil
}

func (d *demo) step(s string) { d.out.Printf("\n%s━━ %s %s\n", d.bold, s, d.reset) }
func (d *demo) note(s string) { d.out.Printf("%s   %s%s\n", d.dim, s, d.reset) }
func (d *demo) good(s string) { d.out.Printf("%s   ✓ %s%s\n", d.green, s, d.reset) }
func (d *demo) warn(s string) { d.out.Printf("%s   ! %s%s\n", d.yellow, s, d.reset) }

func (d *demo) setenv(k, v string) { d.env = append(d.env, k+"="+v) }

func (d *demo) findTerraform() error {
	if name := os.Getenv("TF_BIN"); name != "" {
		var err error
		d.tfBin, err = execpath.PinTerraformCLI(name)
		return err
	}
	for _, name := range []string{"terraform", "tofu"} {
		if path, err := execpath.PinTerraformCLI(name); err == nil {
			d.tfBin = path
			return nil
		}
	}
	return die("neither terraform nor tofu is on PATH. On macOS: brew install terraform")
}

func privateDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return die("%s is a symlink. Refusing to use it as a private directory; remove it, or point at another path.", dir)
	}
	old := syscall.Umask(0o077)
	err := os.MkdirAll(dir, 0o700)
	syscall.Umask(old)
	if err != nil {
		return die("could not create %s", dir)
	}
	info, err := os.Lstat(dir)
	switch {
	case err != nil:
		return die("could not create %s", dir)
	case info.Mode()&os.ModeSymlink != 0:
		return die("%s became a symlink while it was being created. Refusing to use it as a private directory; remove it, or point at another path.", dir)
	case !info.IsDir():
		return die("%s isn't a directory. Refusing to use it as a private directory; point at another path.", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return die("%s belongs to another user. Refusing to use it as a private directory; point at another path.", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return sealPrivateDir(root, dir, info)
}

func sealPrivateDir(root *os.Root, dir string, info os.FileInfo) error {
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return die("%s changed while opening it as a private directory", dir)
	}
	if err = root.Chmod(".", 0o700); err != nil {
		return die("could not make %s private", dir)
	}
	if info, err = root.Stat("."); err != nil || info.Mode().Perm()&0o077 != 0 || info.Mode().Perm()&0o700 != 0o700 {
		return die("%s is still open to other users after chmod, not 0700. Refusing to use it as a private directory; point at another path.", dir)
	}
	return nil
}

func nonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

func (d *demo) owned() (endpoint, token string, ok bool) {
	if !nonEmpty(d.portFile) || !nonEmpty(d.secretsFile) {
		return "", "", false
	}
	raw, err := os.ReadFile(d.portFile)
	if err != nil {
		return "", "", false
	}
	secrets, err := fakeserver.ReadSecrets(d.secretsFile)
	if err != nil {
		return strings.TrimSpace(string(raw)), "", true
	}
	return strings.TrimSpace(string(raw)), secrets["FAKE_OWNER_TOKEN"], true
}

func (d *demo) readyEndpoint() (string, error) {
	endpoint, token, ok := d.owned()
	if !ok {
		return "", nil
	}
	status, err := fakeserver.Ready(endpoint, token)
	if err != nil {
		return "", die("owner-token readiness check failed: %v; preserving run files", err)
	}
	switch status {
	case http.StatusNoContent:
		return endpoint, nil
	case 0:
		return "", nil
	default:
		return "", die("owner-token readiness check failed (HTTP %03d); preserving run files", status)
	}
}

func (d *demo) startFake() error {
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	endpoint, err := d.readyEndpoint()
	if err != nil {
		return err
	}
	if endpoint != "" {
		d.endpoint = endpoint
		d.good("reusing the fake already listening on " + d.endpoint)
		return nil
	}
	bin, err := fakeserver.Build(d.runDir, d.env)
	if err != nil {
		return die("%v", err)
	}
	log, err := os.OpenFile(d.log, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return die("could not open %s", d.log)
	}
	defer func() { _ = log.Close() }()
	// Its own process group, so it outlives this run for demo-up and a Ctrl-C
	// here reaches the cleanup, which stops it, rather than the fake.
	fake, err := fakeserver.Start(fakeserver.Options{Bin: bin, SecretsFile: d.secretsFile, URLFile: d.portFile, Log: log, Detach: true, Owned: !d.keep})
	d.fake = fake
	var readyErr error
	if err == nil {
		if testwait.Retry(context.Background(), 100, 0, func(int) (bool, time.Duration) {
			endpoint, endpointErr := d.readyEndpoint()
			readyErr = endpointErr
			return endpointErr == nil && endpoint != "", 100 * time.Millisecond
		}) {
			d.endpoint, d.started = fake.URL, true
			d.good("fake control plane listening on " + d.endpoint)
			d.note("request log: " + d.log)
			return nil
		}
		err = errors.Join(fake.Kill(), readyErr)
	}
	if raw, rerr := os.ReadFile(d.log); rerr == nil {
		d.errOut.Print(string(raw))
	}
	return die("the fake control plane did not become ready; no provider step was run (%v)", err)
}

func (d *demo) stopFake() error {
	endpoint, token, ok := d.owned()
	if !ok {
		_ = os.Remove(d.portFile)
		_ = os.Remove(d.secretsFile)
		d.note("no owned fake was running")
		return nil
	}
	status, err := fakeserver.Ready(endpoint, token)
	if err != nil {
		return die("owner-token readiness check failed: %v; preserving run files", err)
	}
	switch status {
	case http.StatusNoContent:
		// The fake can close the connection before the client receives its reply.
		shut, err := fakeserver.Shutdown(endpoint, token)
		if err != nil {
			return die("owner-token shutdown failed: %v; preserving run files", err)
		}
		if shut != http.StatusAccepted && shut != 0 {
			return die("the fake rejected owner-token shutdown (HTTP %03d); preserving run files", shut)
		}
		if !testwait.Retry(context.Background(), 100, 0, func(int) (bool, time.Duration) {
			pollStatus, pollErr := fakeserver.Ready(endpoint, token)
			return pollErr == nil && pollStatus == 0, 100 * time.Millisecond
		}) {
			return die("the owned fake is still answering after shutdown; preserving run files")
		}
		d.good("stopped the owned fake control plane")
	case 0:
		d.note("the owned fake is already stopped")
	default:
		return die("owner-token readiness check failed (HTTP %03d); preserving run files", status)
	}
	_ = os.Remove(d.portFile)
	_ = os.Remove(d.secretsFile)
	return nil
}

func (d *demo) buildProvider() error {
	binDir, err := d.buildBinary()
	if err != nil {
		return die("could not build the provider")
	}
	d.good("built terraform-provider-" + provider.ProviderTypeName)
	rc := fmt.Sprintf("provider_installation {\n  dev_overrides {\n    \"%s/%s\" = \"%s\"\n  }\n  direct {}\n}\n",
		provider.RegistryNamespace, provider.ProviderTypeName, binDir)
	if err := os.WriteFile(d.cliConfig(), []byte(rc), 0o600); err != nil {
		return die("could not write %s", d.cliConfig())
	}
	return nil
}

func (d *demo) buildBinary() (string, error) {
	platform := exec.Command("go", "env", "GOOS", "GOARCH")
	if err := execpath.Pin(platform); err != nil {
		return "", err
	}
	platform.Env = d.env
	target, err := platform.Output()
	if err != nil {
		return "", err
	}
	binDir := filepath.Join(d.runDir, "plugins", provider.RegistryNamespace, provider.ProviderTypeName, demoVersion,
		strings.Join(strings.Fields(string(target)), "_"))
	if err = os.MkdirAll(binDir, 0o750); err != nil {
		return "", err
	}
	args, err := (execpath.GoBuild{
		Output: filepath.Join(binDir, "terraform-provider-"+provider.ProviderTypeName), Package: ".", MainVersion: demoVersion,
	}).Args()
	if err != nil {
		return "", err
	}
	// #nosec G204 -- GoBuild.Args checks the package and linker version and makes the output absolute. Pin checks the selected Go path is an absolute regular file.
	cmd := exec.CommandContext(context.Background(), "go", args...)
	if err := execpath.Pin(cmd); err != nil {
		return "", err
	}
	cmd.Dir = d.repo
	cmd.Env, cmd.Stdout, cmd.Stderr = d.env, d.stdout, d.stderr
	return binDir, cmd.Run()
}

func (d *demo) cliConfig() string { return filepath.Join(d.runDir, "terraform.rc") }

func (d *demo) seedTerraformDir() error {
	if err := os.MkdirAll(d.tfDir, 0o750); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(d.tfDir, "main.tf")); err == nil {
		return nil
	}
	return os.CopyFS(d.tfDir, os.DirFS(filepath.Join(d.repo, "examples", "demo")))
}

func (d *demo) exportCredential() error {
	secrets, err := fakeserver.ReadSecrets(d.secretsFile)
	if err != nil {
		return die("could not read the fake's secrets from %s", d.secretsFile)
	}
	d.setenv(provider.EnvVar("CLIENT_ID"), secrets["FAKE_CLIENT_ID"])
	d.setenv(provider.EnvVar("CLIENT_SECRET"), secrets["FAKE_CLIENT_SECRET"])
	d.setenv("TF_CLI_CONFIG_FILE", d.cliConfig())
	d.setenv("TF_IN_AUTOMATION", "1")
	return nil
}

// printEnv prints what a new shell needs, to paste whole. No line is a
// comment: interactive zsh, the macOS default, runs # as a command. Every
// value in the secrets file is a fixed prefix and hex, so single quotes are
// enough.
func (d *demo) printEnv() error {
	secrets, err := fakeserver.ReadSecrets(d.secretsFile)
	if err != nil {
		return die("could not read the fake's secrets from %s", d.secretsFile)
	}
	d.out.Printf(`export DEMO_RUN_DIR="%s"
export TF_CLI_CONFIG_FILE="%s/terraform.rc"
export %s='%s'
export %s='%s'
export TF_VAR_endpoint='%s'
cd "%s"
%s plan -var endpoint="%s"
`, d.runDir, d.runDir, provider.EnvVar("CLIENT_ID"), secrets["FAKE_CLIENT_ID"], provider.EnvVar("CLIENT_SECRET"), secrets["FAKE_CLIENT_SECRET"],
		d.endpoint, d.tfDir, d.tfBin.Path(), d.endpoint)
	return nil
}

func (d *demo) prepare(seed bool) error {
	if err := d.startFake(); err != nil {
		return err
	}
	if err := d.buildProvider(); err != nil {
		return err
	}
	if seed {
		if err := d.seedTerraformDir(); err != nil {
			return err
		}
	}
	return d.exportCredential()
}

func (d *demo) setup() (result error) {
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)

	d.keep = true
	if err := d.findTerraform(); err != nil {
		return err
	}
	defer func() {
		if result != nil && d.started {
			result = errors.Join(result, d.stopFake())
		}
	}()
	if err := d.prepare(true); err != nil {
		return err
	}
	d.out.Printf("\n%sThe fake is running and the provider is built.%s\n\n", d.bold, d.reset)
	if err := d.printEnv(); err != nil {
		return err
	}
	d.out.Printf("\nStop it with: %sDEMO_RUN_DIR=%q make demo-down%s\n\n", d.bold, d.runDir, d.reset)
	return d.out.Err()
}

func (d *demo) cleanup() error {
	if _, err := os.Lstat(d.runDir); errors.Is(err, os.ErrNotExist) {
		d.note("no owned fake was running")
		return nil
	}
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	return d.stopFake()
}

func (d *demo) printEnvOfRunning() error {
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	endpoint, err := d.readyEndpoint()
	if err != nil {
		return err
	}
	if endpoint == "" {
		return die("no fake is ready for this run directory; start it with make demo-up")
	}
	if err := d.findTerraform(); err != nil {
		return err
	}
	d.endpoint = endpoint
	return d.printEnv()
}

func (d *demo) sessionCaches() error {
	root, err := os.OpenRoot(d.runDir)
	if err != nil {
		return err
	}
	defer root.Close()
	for key, name := range map[string]string{"GOCACHE": "go-build", "GOMODCACHE": filepath.Join("go", "pkg", "mod")} {
		if os.Getenv(key) != "" {
			continue
		}
		if err := root.MkdirAll(name, 0o700); err != nil {
			return err
		}
		d.setenv(key, filepath.Join(d.runDir, name))
	}
	return nil
}

func (d *demo) session() (result error) {
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	if err := d.sessionCaches(); err != nil {
		return err
	}
	if err := d.findTerraform(); err != nil {
		return err
	}
	defer func() {
		result = errors.Join(result, d.stopFake())
	}()
	stop := d.onSignal(true)
	defer stop()
	if err := d.prepare(false); err != nil {
		return err
	}
	d.out.Printf("\nManaged demo session ready at %s. Type exit to stop its fake.\n", d.endpoint)
	d.out.Printf("Run Terraform from a private work directory with -var endpoint=%s.\n\n", d.endpoint)
	shell := exec.Command("bash", "--noprofile", "--norc", "-i")
	shell.Env, shell.Stdin, shell.Stdout, shell.Stderr = d.env, os.Stdin, d.stdout, d.stderr
	if err := shell.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return err
		}
		return die("could not start bash: %v", err)
	}
	return nil
}

func (d *demo) onSignal(immediate bool) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case sig := <-signals:
			d.interrupted.Store(true)
			if !immediate {
				return
			}
			if err := d.stopFake(); err != nil {
				d.errOut.Printf("\n   ✗ %v\n", err)
			}
			code := 130
			if sig == syscall.SIGTERM {
				code = 143
			}
			os.Exit(code)
		case <-done:
		}
	}()
	return func() { signal.Stop(signals); close(done) }
}

func (d *demo) tf(stdout, stderr io.Writer, action demoTerraformAction) int {
	if d.interrupted.Load() {
		return 130
	}
	args, err := action.args()
	if err != nil {
		_, _ = fmt.Fprintln(cmp.Or[io.Writer](stderr, d.stderr), err)
		return 1
	}
	if checkErr := d.tfBin.Check(); checkErr != nil {
		_, _ = fmt.Fprintln(cmp.Or[io.Writer](stderr, d.stderr), checkErr)
		return 1
	}
	// #nosec G204 -- TerraformCLI checks the selected file identity, size, modification time and mode. demoTerraformAction checks the loopback endpoint, worker count, import ID and named output and fixes all flags.
	cmd := exec.Command(d.tfBin.Path(), args...)
	cmd.Dir, cmd.Env = d.tfDir, d.env
	cmd.Stdout, cmd.Stderr = cmp.Or[io.Writer](stdout, d.stdout), cmp.Or[io.Writer](stderr, d.stderr)
	err = cmd.Run()
	if d.interrupted.Load() {
		return 130
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		return 1
	}
	return 0
}

func (d *demo) logLineCount() int {
	root, err := os.OpenRoot(d.runDir)
	if err != nil {
		return 0
	}
	defer root.Close()
	raw, err := root.ReadFile(filepath.Base(d.log))
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

func (d *demo) runAll() (result error) {
	if err := d.findTerraform(); err != nil {
		return err
	}
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	d.keep = os.Getenv("DEMO_KEEP") == "1"
	defer func() {
		if d.keep {
			d.out.Printf("\n%sThe fake is still running on %s.%s Stop it with: %smake demo-down%s\n\n", d.dim, d.endpoint, d.reset, d.bold, d.reset)
			return
		}
		result = errors.Join(result, d.stopFake())
	}()
	stop := d.onSignal(false)
	defer stop()

	version := func(cmd *exec.Cmd) string {
		out, _ := quiet.Run(nil, "", cmd)
		return strings.SplitN(out, "\n", 2)[0]
	}
	goVersion := strings.Fields(version(exec.Command("go", "version")))
	d.out.Printf("%sk0rdent AI Terraform provider — local demo%s\n", d.bold, d.reset)
	// #nosec G204 -- The demo selects and pins Terraform at startup. The version diagnostic uses one fixed argument and quiet pins the command path before launch.
	d.note(fmt.Sprintf("runner: %s,  %s", version(exec.Command(d.tfBin.Path(), "version")), goVersion[min(2, len(goVersion)-1)]))
	d.note("no credential, no registry, no network beyond 127.0.0.1")

	d.step("1/8  Build the provider and start the fake control plane")
	if err := d.prepare(true); err != nil {
		return err
	}
	d.note("the API credential is the fake's own, made for this run and exported into this shell only")

	if err := d.skipInit(); err != nil {
		return err
	}

	endpoint := d.endpoint
	d.step("3/8  terraform apply — create the cluster and the instance group")
	if d.apply(nil, demoTerraformVars{endpoint: endpoint}) != 0 {
		return die("terraform apply failed")
	}
	d.good("applied")

	if err := d.verifyInitialPlan(endpoint); err != nil {
		return err
	}

	d.step("5/8  The round trip, made visible")
	if d.tf(nil, nil, demoTerraformAction{operation: terraformOutput, output: "cluster_type_round_trip"}) != 0 {
		return die("terraform output failed")
	}
	d.note("different strings, no diff: the provider tolerates the platform's resolution")
	d.note("and records it, rather than proposing to change an immutable field forever.")

	vars, err := d.scaleAndReplan(endpoint)
	if err != nil {
		return err
	}

	if err := d.importAndReplan(vars); err != nil {
		return err
	}

	d.step("8/8  terraform destroy")
	if d.tf(nil, nil, demoTerraformAction{operation: "destroy", vars: vars}) != 0 {
		return die("terraform destroy failed")
	}
	d.good("destroyed")

	d.step("What the fake saw")
	if err := d.summary(); err != nil {
		return err
	}

	d.out.Printf("\n%s%sPASS%s against a fake. Read docs/guides/local-demo.md for the caveats.\n", d.green, d.bold, d.reset)
	d.out.Printf("\nIterate: %smake demo-up%s, then edit %sexamples/demo/main.tf%s and run terraform there.\n\n", d.bold, d.reset, d.bold, d.reset)
	return nil
}

func (d *demo) terraformDirOwnership() (string, string, bool, error) {
	runDir, err := filepath.EvalSymlinks(d.runDir)
	if err != nil {
		return "", "", false, die("could not resolve the demo run directory: %v", err)
	}
	tfDir, err := filepath.EvalSymlinks(d.tfDir)
	if err != nil {
		return "", "", false, die("could not resolve the Terraform directory: %v", err)
	}
	info, err := os.Stat(tfDir)
	if err != nil || !info.IsDir() {
		return "", "", false, die("could not confirm that %s is a directory", d.tfDir)
	}
	rel, err := filepath.Rel(runDir, tfDir)
	owned := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	return runDir, tfDir, owned, nil
}

func (d *demo) skipInit() error {
	d.step("2/8  No init — and why, because this is the confusing part")
	runRoot, err := d.openRoot(d.runDir)
	if err != nil {
		return err
	}
	defer runRoot.Close()
	runDir, tfDir, owned, err := d.terraformDirOwnership()
	if err != nil {
		return err
	}
	if d.afterOwnership != nil {
		d.afterOwnership()
	}
	var root *os.Root
	if owned {
		var rel string
		rel, err = filepath.Rel(runDir, tfDir)
		if err == nil {
			root, err = runRoot.OpenRoot(rel)
		}
	} else {
		root, err = d.openRoot(tfDir)
	}
	if err != nil {
		return err
	}
	defer root.Close()
	if !owned {
		for _, f := range []string{"terraform.tfstate", "terraform.tfstate.backup", ".terraform.lock.hcl"} {
			if _, err := root.Lstat(f); err == nil {
				return die("%s contains preexisting Terraform state or lock file %s outside this demo's run directory. Use a disposable directory", d.tfDir, f)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	cleanup := []string{".terraform", ".terraform.lock.hcl"}
	if owned {
		cleanup = append(cleanup, "terraform.tfstate", "terraform.tfstate.backup")
	}
	for _, f := range cleanup {
		if err := root.RemoveAll(f); err != nil {
			return err
		}
	}
	for _, line := range []string{
		"This demo does not run `" + d.tfBin.Path() + " init`, on purpose.",
		"Under dev_overrides the tool runs the binary from step 1 directly, with no",
		"registry, no download and no lock file — so there is nothing to initialise.",
		"Running init anyway tries to resolve the provider from the public registry,",
		"where nothing has been published, and fails. The tool says so itself:",
		"  \"Skip " + d.tfBin.Path() + " init when using provider development overrides.\"",
		"",
		"Every command below prints a yellow \"Provider development overrides are in",
		"effect\" warning. That is the override working, not a failure.",
	} {
		d.warn(line)
	}
	d.good("nothing to initialise; skipping init is correct here")
	return nil
}

func (d *demo) verifyInitialPlan(endpoint string) error {
	d.step("4/8  terraform plan — THE MEASUREMENT")
	d.out.Printf("%s   Everything else here is setup. This is the claim: a plan straight after an\n", d.dim)
	d.out.Printf("   apply, with the configuration untouched, must report no changes. Exit code 0\n")
	d.out.Printf("   means no changes, 2 means changes, 1 means error.%s\n", d.reset)
	switch status := d.plan(nil, nil, demoTerraformVars{endpoint: endpoint}); status {
	case 0:
		d.good("exit 0 — no changes. The round trip held.")
	case 2:
		return die(`exit 2 — the plan proposes changes after an apply that changed nothing.
   That is a real finding. Read the diff above: if the provider is wrong, fix the
   provider; if the contract is wrong, file it as a spec finding. Do not paper
   over it.`)
	default:
		return die("terraform plan failed with exit %d", status)
	}
	d.out.Printf("\n%s   The fake pins an unversioned cluster type to a concrete version. It returns\n", d.dim)
	d.out.Print(`   relative paths for clusterType and selfLink (both format: uri-reference),
   and adds node pools omitted from the configuration. The cluster and
   instance group lists omit their collection keys when empty.
   Exit 0 verifies the round trip against these modeled behaviors.
`)
	d.out.Printf("   For tests against the real API, see TESTING.md.%s\n", d.reset)
	return nil
}

func (d *demo) scaleAndReplan(endpoint string) (demoTerraformVars, error) {
	d.step("6/8  Scale the cluster, then plan again")
	const startingWorkers = 2
	workers, err := strconv.Atoi(cmp.Or(os.Getenv("DEMO_WORKERS"), "4"))
	if err != nil {
		return demoTerraformVars{}, die("DEMO_WORKERS=%q is not a number", os.Getenv("DEMO_WORKERS"))
	}
	scaled := strconv.Itoa(workers)
	atTarget := workers == startingWorkers
	if atTarget {
		d.note("worker pool already at target (" + scaled + " nodes); scale is a no-op")
	} else {
		d.note("worker pool " + strconv.Itoa(startingWorkers) + " -> " + scaled + " nodes")
	}
	vars := demoTerraformVars{endpoint: endpoint, workers: scaled}
	if d.apply(nil, vars) != 0 {
		return demoTerraformVars{}, die("the scale apply failed")
	}
	if status := d.plan(io.Discard, nil, vars); status != 0 {
		return demoTerraformVars{}, die("the plan after scaling proposes changes (exit %d)", status)
	}
	if atTarget {
		d.good("already at target, and the plan is still clean")
	} else {
		d.good("scaled, and the plan is still clean")
	}
	if d.tf(nil, nil, demoTerraformAction{operation: terraformOutput, output: "cluster"}) != 0 {
		return demoTerraformVars{}, die("terraform output failed")
	}
	return vars, nil
}

func (d *demo) importAndReplan(vars demoTerraformVars) error {
	d.step("7/8  Import — drop the cluster from state and adopt it back")
	if d.tf(io.Discard, nil, demoTerraformAction{operation: "state rm"}) != 0 {
		return die("could not remove the cluster from state")
	}
	d.note("removed from state; the cluster still exists on the platform")
	if d.tf(io.Discard, nil, demoTerraformAction{operation: terraformImport, vars: vars, cluster: cmp.Or(os.Getenv("DEMO_CLUSTER"), "tf-demo")}) != 0 {
		return die("terraform import failed")
	}
	d.good("imported — state rebuilt from the platform alone, with no configuration to copy from")

	root, err := os.OpenRoot(d.runDir)
	if err != nil {
		return err
	}
	defer root.Close()
	const planFile = "import-plan.txt"
	f, err := root.OpenFile(planFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	status := d.plan(f, f, vars)
	_ = f.Close()
	switch status {
	case 0:
		d.good("the plan after import is already clean")
	case 2:
		plan, err := root.ReadFile(planFile)
		if err != nil {
			return err
		}
		if err := d.explainImportPlan(plan); err != nil {
			return err
		}

		for _, line := range []string{
			"Two things converge, and neither is a defect:",
			"  cluster_type moves from the platform's resolved reference to the head form",
			"  the configuration uses. Note that it is an in-place update, NOT a",
			"  replacement — getting that wrong destroys a running cluster.",
			"  node_pool narrows: import adopted every pool the platform created,",
			"  and this configuration manages only the worker pool.",
			"Applying it touches no API — watch the request count.",
		} {
			d.note(line)
		}
		before := d.logLineCount()
		if d.apply(io.Discard, vars) != 0 {
			return die("the reconciling apply failed")
		}
		d.note(fmt.Sprintf("requests during that apply: %d (reads only — no PATCH, no scale)", d.logLineCount()-before))
		if after := d.plan(io.Discard, nil, vars); after != 0 {
			return die("the plan after reconciling still proposes changes (exit %d)", after)
		}
		d.good("reconciled, and the plan is clean")
	default:
		return die("the plan after import failed with exit %d", status)
	}
	return nil
}

var replacementPlan = regexp.MustCompile(`must be replaced|forces replacement|destroy and then create`)

func (d *demo) apply(stdout io.Writer, vars demoTerraformVars) int {
	return d.tf(stdout, nil, demoTerraformAction{operation: "apply", vars: vars})
}

func (d *demo) plan(stdout, stderr io.Writer, vars demoTerraformVars) int {
	return d.tf(stdout, stderr, demoTerraformAction{operation: "plan", vars: vars})
}

func (d *demo) explainImportPlan(plan []byte) error {
	lines := strings.Split(string(plan), "\n")
	if replacementPlan.Match(plan) {
		d.showReplacements(lines)
		return die(`the plan after import proposes REPLACING a running resource.
   Nothing changed but the state's provenance, so this is a provider bug, not a
   user error. Read internal/provider/clustertyperef.go.`)
	}
	d.note("the plan proposes one change to the cluster, and it is expected:")
	first := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "will be updated in-place") })
	if first >= 0 {
		for _, line := range lines[first:] {
			d.out.Println("     " + line)
			if strings.HasPrefix(line, "    }") {
				break
			}
		}
	}
	return nil
}

func (d *demo) showReplacements(lines []string) {
	show := 0
	for _, line := range lines {
		if strings.Contains(line, "must be replaced") {
			show = 14
		}
		if show > 0 {
			d.out.Println("     " + line)
			show--
		}
	}
}

var logTime = regexp.MustCompile(`^[0-9/]+ [0-9:]+ `)

func (d *demo) summary() error {
	raw, err := os.ReadFile(d.log)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	total, mints := len(lines), strings.Count(string(raw), "POST /v1/regions/global/auth/token")
	d.note(fmt.Sprintf("%d requests in total. The last 25:", total))
	for _, line := range lines[max(0, total-25):] {
		d.out.Println("   " + logTime.ReplaceAllString(line, ""))
	}
	d.note("full log: " + d.log)
	d.note(fmt.Sprintf("%d token mints for %d requests — one per Terraform command, because each", mints, total))
	d.note("command is a fresh provider process. Within a process the token is minted once")
	d.note("and shared, which matters: a credential is allowed ten mints per minute.")
	return nil
}
