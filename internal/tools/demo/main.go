// Command demo is the whole provider working on a laptop, against a local
// fake control plane.
//
//	make demo           the full sequence, then clean up
//	make demo-up        start the fake and build the provider (setup, or up)
//	make demo-session   run an interactive shell that owns the fake (session)
//	make demo-down      stop only the fake owned by this run directory (cleanup, or down)
//	make demo-env       print the exports setup created, for a new shell (env)
//
// Each target is `go run ./internal/tools/demo [MODE]`. Needs no secret and no
// network beyond the fake on 127.0.0.1. Needs Go 1.26.12 or newer (go.mod),
// terraform or tofu on PATH, and a populated Go module cache or network
// access on the first run.
//
// DEMO_RUN_DIR is the run directory, .demo by default. DEMO_TF_DIR is where
// Terraform runs, DEMO_RUN_DIR/terraform by default. TF_BIN picks the CLI,
// terraform and then tofu by default. DEMO_KEEP=1 leaves the fake running
// after a full run. DEMO_WORKERS and DEMO_CLUSTER change the scale and the
// imported cluster's name.
//
// Caveats: everything on the provider's side of the wire is real, the control
// plane is not. A pass says the provider is right given the behaviour the fake
// models, which the ASSUMPTION comments in internal/tools/fakeapi/main.go list.
// It says nothing about the real server.
package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/quiet"
)

// demoVersion is the version the demo builds the provider as.
const demoVersion = "0.0.0-demo"

// The Terraform flags the demo passes.
const (
	flagAutoApprove      = "-auto-approve"
	flagDetailedExitcode = "-detailed-exitcode"
	flagNoInput          = "-input=false"
	flagNoColor          = "-no-color"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// failure is a die: the message, then exit 1, after the cleanup a mode set.
type failure string

func (f failure) Error() string { return string(f) }

func die(format string, args ...any) error { return failure(fmt.Sprintf(format, args...)) }

type demo struct {
	repo, runDir, tfDir        string
	portFile, secretsFile, log string
	tfBin, endpoint            string
	env                        []string // the environment Terraform and go run in
	// stdout and stderr are as given, so a subprocess on a terminal keeps it.
	// The demo's own lines go through out and errOut.
	stdout, stderr                io.Writer
	out, errOut                   *cliout.Writer
	bold, dim, green, yellow, red string
	reset                         string
	interrupted                   atomic.Bool
	started                       bool // this run started the fake, rather than reusing one
	// keep leaves the fake running after this process: up, and a run with
	// DEMO_KEEP=1. Otherwise the fake ends with this process however it
	// ends, and fake holds the pipe that ties them.
	keep bool
	fake *fakeserver.Fake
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
		return 1
	}
	return 0
}

// repoRoot is the module root above the working directory.
func repoRoot() (string, error) {
	if mod, _ := quiet.Run(nil, "", "go", "env", "GOMOD"); strings.HasSuffix(strings.TrimSpace(mod), "go.mod") {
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
		env: os.Environ()}
	// Colours, off when the output isn't a terminal so a piped run stays
	// readable.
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
	// The fake's credentials for this run, 0600. Its owner token is how this
	// demo knows the fake on the port is the one it started.
	d.secretsFile = filepath.Join(d.runDir, "fake-secrets.env")
	d.log = filepath.Join(d.runDir, "fake.log")
	return d, nil
}

func (d *demo) step(s string) { d.out.Printf("\n%s━━ %s %s\n", d.bold, s, d.reset) }
func (d *demo) note(s string) { d.out.Printf("%s   %s%s\n", d.dim, s, d.reset) }
func (d *demo) good(s string) { d.out.Printf("%s   ✓ %s%s\n", d.green, s, d.reset) }
func (d *demo) warn(s string) { d.out.Printf("%s   ! %s%s\n", d.yellow, s, d.reset) }

func (d *demo) setenv(k, v string) { d.env = append(d.env, k+"="+v) }

// findTerraform sets the CLI, keeping a TF_BIN the caller set. It prefers
// terraform and falls back to tofu.
func (d *demo) findTerraform() error {
	if d.tfBin = os.Getenv("TF_BIN"); d.tfBin != "" {
		return nil
	}
	for _, name := range []string{"terraform", "tofu"} {
		if _, err := exec.LookPath(name); err == nil {
			d.tfBin = name
			return nil
		}
	}
	return die("neither terraform nor tofu is on PATH. On macOS: brew install terraform")
}

// privateDir makes dir a directory only this user can enter, and refuses a
// symlink or another user's directory, which anyone can plant first under a
// shared /tmp. The checks run again after making it, since a symlink planted
// in between is taken as the directory. The mode is read back because a
// filesystem that ignores modes lets chmod succeed and change nothing.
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
	if err = os.Chmod(dir, 0o700); err != nil {
		return die("could not make %s private", dir)
	}
	if info, err = os.Stat(dir); err != nil || info.Mode().Perm()&0o077 != 0 || info.Mode().Perm()&0o700 != 0o700 {
		return die("%s is still open to other users after chmod, not 0700. Refusing to use it as a private directory; point at another path.", dir)
	}
	return nil
}

func nonEmpty(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0
}

// owned is the endpoint and owner token of the fake this run directory
// started, read from its files, or ok false when either is missing.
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

func (d *demo) fakeRunning() bool {
	endpoint, token, ok := d.owned()
	if !ok {
		return false
	}
	return fakeserver.Ready(endpoint, token) == http.StatusNoContent
}

func (d *demo) startFake() error {
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	if d.fakeRunning() {
		d.endpoint, _, _ = d.owned()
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
	for i := 0; err == nil && i < 100; i++ {
		if d.fakeRunning() {
			d.endpoint, d.started = fake.URL, true
			d.good("fake control plane listening on " + d.endpoint)
			d.note("request log: " + d.log)
			return fake.Release()
		}
		time.Sleep(100 * time.Millisecond)
	}
	// One that never answers its owner token is stopped here, not left
	// behind.
	if err == nil {
		err = fake.Kill()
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
	switch status := fakeserver.Ready(endpoint, token); status {
	case http.StatusNoContent:
		if shut := fakeserver.Shutdown(endpoint, token); shut != http.StatusAccepted {
			return die("the fake rejected owner-token shutdown (HTTP %03d); preserving run files", shut)
		}
		for range 100 {
			if fakeserver.Ready(endpoint, token) == 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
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

// goEnv is `go env NAME` as this demo's go commands see it.
func (d *demo) goEnv(name string) (string, error) {
	cmd := exec.Command("go", "env", name)
	cmd.Env = d.env
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// buildProvider builds the provider under the run directory's plugins and
// writes its terraform.rc, a dev_overrides block that points Terraform at it.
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

// buildBinary builds the provider for this machine and returns the directory
// it's in.
func (d *demo) buildBinary() (string, error) {
	goos, err := d.goEnv("GOOS")
	if err != nil {
		return "", err
	}
	goarch, err := d.goEnv("GOARCH")
	if err != nil {
		return "", err
	}
	binDir := filepath.Join(d.runDir, "plugins", provider.RegistryNamespace, provider.ProviderTypeName, demoVersion, goos+"_"+goarch)
	if err = os.MkdirAll(binDir, 0o750); err != nil {
		return "", err
	}
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version="+demoVersion, "-o",
		filepath.Join(binDir, "terraform-provider-"+provider.ProviderTypeName), ".")
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = d.repo, d.env, d.stdout, d.stderr
	return binDir, cmd.Run()
}

// cliConfig is the terraform.rc buildProvider writes.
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

// exportCredential puts the fake's credential for this run and the CLI
// configuration buildProvider wrote into the environment Terraform runs in.
// The provider reads credentials from the environment only.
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
		d.endpoint, d.tfDir, d.tfBin, d.endpoint)
	return nil
}

// prepare starts the fake and builds the provider, puts the fake's credential
// in Terraform's environment, and with seed copies examples/demo in.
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

// setup leaves the fake running for demo-down, once everything is ready. A
// setup that fails stops a fake it started, and leaves one it reused.
func (d *demo) setup() (result error) {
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
	return nil
}

// cleanup and env read the run directory's secrets file, so they check the
// directory first, the way setup does. cleanup doesn't make a missing one.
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
	if err := d.findTerraform(); err != nil {
		return err
	}
	if !d.fakeRunning() {
		return die("no fake is ready for this run directory; start it with make demo-up")
	}
	d.endpoint, _, _ = d.owned()
	return d.printEnv()
}

// session keeps the fake and an interactive shell together. Some command
// runners kill every background child once a command exits, so the fake and
// the user's shell share one process tree. Leaving the shell stops the fake.
func (d *demo) session() (result error) {
	if err := privateDir(d.runDir); err != nil {
		return err
	}
	for k, def := range map[string]string{"GOCACHE": filepath.Join(d.runDir, "go-build"), "GOMODCACHE": filepath.Join(d.runDir, "go", "pkg", "mod")} {
		if os.Getenv(k) == "" {
			d.setenv(k, def)
		}
		if err := os.MkdirAll(cmp.Or(os.Getenv(k), def), 0o750); err != nil {
			return err
		}
	}
	if err := d.findTerraform(); err != nil {
		return err
	}
	defer func() {
		if stopErr := d.stopFake(); result == nil {
			result = stopErr
		}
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
	// The shell's own exit status is the user's business, as it always was.
	// Only a shell that didn't start is a failure.
	var exit *exec.ExitError
	if err := shell.Run(); err != nil && !errors.As(err, &exit) {
		return die("could not start bash: %v", err)
	}
	return nil
}

// onSignal handles an interrupt or a terminate, so the owned fake is still
// stopped, as the shell version's EXIT trap stopped it. Without immediate, it
// lets the command running now finish, since it got the signal too, and tf
// refuses to start another, so the run ends through its cleanup. With
// immediate, it stops the fake and exits. The returned function stops
// listening.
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

// tf runs the CLI in the Terraform directory and returns its exit code. Its
// output goes to stdout and stderr, or this terminal where they're nil.
// Once interrupted, it runs nothing more.
func (d *demo) tf(stdout, stderr io.Writer, args ...string) int {
	if d.interrupted.Load() {
		return 130
	}
	cmd := exec.Command(d.tfBin, args...) //nolint:gosec // the CLI the user picked
	cmd.Dir, cmd.Env = d.tfDir, d.env
	cmd.Stdout, cmd.Stderr = cmp.Or[io.Writer](stdout, d.stdout), cmp.Or[io.Writer](stderr, d.stderr)
	err := cmd.Run()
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

func lineCount(path string) int {
	raw, err := os.ReadFile(path) //nolint:gosec // the run's own log
	if err != nil {
		return 0
	}
	return strings.Count(string(raw), "\n")
}

func (d *demo) runAll() (result error) {
	if err := d.findTerraform(); err != nil {
		return err
	}
	d.keep = os.Getenv("DEMO_KEEP") == "1"
	defer func() {
		if d.keep {
			d.out.Printf("\n%sThe fake is still running on %s.%s Stop it with: %smake demo-down%s\n\n", d.dim, d.endpoint, d.reset, d.bold, d.reset)
			return
		}
		if stopErr := d.stopFake(); result == nil {
			result = stopErr
		}
	}()
	stop := d.onSignal(false)
	defer stop()

	version := func(name string, args ...string) string {
		out, _ := quiet.Run(nil, "", name, args...)
		return strings.SplitN(out, "\n", 2)[0]
	}
	goVersion := strings.Fields(version("go", "version"))
	d.out.Printf("%sk0rdent AI Terraform provider — local demo%s\n", d.bold, d.reset)
	d.note(fmt.Sprintf("runner: %s,  %s", version(d.tfBin, "version"), goVersion[min(2, len(goVersion)-1)]))
	d.note("no credential, no registry, no network beyond 127.0.0.1")

	d.step("1/8  Build the provider and start the fake control plane")
	if err := d.prepare(true); err != nil {
		return err
	}
	d.note("the API credential is the fake's own, made for this run and exported into this shell only")

	d.step("2/8  No init — and why, because this is the confusing part")
	for _, f := range []string{".terraform", ".terraform.lock.hcl", "terraform.tfstate", "terraform.tfstate.backup"} {
		if err := os.RemoveAll(filepath.Join(d.tfDir, f)); err != nil {
			return err
		}
	}
	for _, line := range []string{
		"This demo does not run `" + d.tfBin + " init`, on purpose.",
		"Under dev_overrides the tool runs the binary from step 1 directly, with no",
		"registry, no download and no lock file — so there is nothing to initialise.",
		"Running init anyway tries to resolve the provider from the public registry,",
		"where nothing has been published, and fails. The tool says so itself:",
		"  \"Skip " + d.tfBin + " init when using provider development overrides.\"",
		"",
		"Every command below prints a yellow \"Provider development overrides are in",
		"effect\" warning. That is the override working, not a failure.",
	} {
		d.warn(line)
	}
	d.good("nothing to initialise; skipping init is correct here")

	endpoint := "endpoint=" + d.endpoint
	d.step("3/8  terraform apply — create the cluster and the instance group")
	if d.tf(nil, nil, "apply", flagAutoApprove, flagNoInput, flagNoColor, "-var", endpoint) != 0 {
		return die("terraform apply failed")
	}
	d.good("applied")

	d.step("4/8  terraform plan — THE MEASUREMENT")
	d.out.Printf("%s   Everything else here is setup. This is the claim: a plan straight after an\n", d.dim)
	d.out.Printf("   apply, with the configuration untouched, must report no changes. Exit code 0\n")
	d.out.Printf("   means no changes, 2 means changes, 1 means error.%s\n", d.reset)
	switch status := d.tf(nil, nil, "plan", flagDetailedExitcode, flagNoInput, flagNoColor, "-var", endpoint); status {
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
	d.out.Printf("\n%s   What that does and does not mean: the fake does not echo back what it was\n", d.dim)
	d.out.Print(`   sent. It resolves the unversioned cluster type to a pinned version, returns
   relative paths for a field declared format:uri, creates node pools the
   configuration never mentioned, drops an empty tag map, and answers an empty
   list by omitting the key. So exit 0 is a bounded claim — correct given those
   assumptions — not a tautology. None of them has been checked against a real
`)
	d.out.Printf("   server.%s\n", d.reset)

	d.step("5/8  The round trip, made visible")
	if d.tf(nil, nil, "output", flagNoColor, "cluster_type_round_trip") != 0 {
		return die("terraform output failed")
	}
	d.note("different strings, no diff: the provider tolerates the platform's resolution")
	d.note("and records it, rather than proposing to change an immutable field forever.")

	d.step("6/8  Scale the cluster, then plan again")
	workers, err := strconv.Atoi(cmp.Or(os.Getenv("DEMO_WORKERS"), "2"))
	if err != nil {
		return die("DEMO_WORKERS=%q is not a number", os.Getenv("DEMO_WORKERS"))
	}
	scaled := strconv.Itoa(workers + 2)
	d.note("worker pool 2 -> " + scaled + " nodes")
	vars := []string{"-var", endpoint, "-var", "worker_nodes=" + scaled}
	if d.tf(nil, nil, append([]string{"apply", flagAutoApprove, flagNoInput, flagNoColor}, vars...)...) != 0 {
		return die("the scale apply failed")
	}
	if status := d.tf(io.Discard, nil, append([]string{"plan", flagDetailedExitcode, flagNoInput, flagNoColor}, vars...)...); status != 0 {
		return die("the plan after scaling proposes changes (exit %d)", status)
	}
	d.good("scaled, and the plan is still clean")
	if d.tf(nil, nil, "output", flagNoColor, "cluster") != 0 {
		return die("terraform output failed")
	}

	d.step("7/8  Import — drop the cluster from state and adopt it back")
	cluster := provider.ProviderTypeName + "_kubernetes_cluster.demo"
	if d.tf(io.Discard, nil, "state", "rm", flagNoColor, cluster) != 0 {
		return die("could not remove the cluster from state")
	}
	d.note("removed from state; the cluster still exists on the platform")
	if d.tf(io.Discard, nil, append(append([]string{"import", flagNoInput, flagNoColor}, vars...), cluster, cmp.Or(os.Getenv("DEMO_CLUSTER"), "tf-demo"))...) != 0 {
		return die("terraform import failed")
	}
	d.good("imported — state rebuilt from the platform alone, with no configuration to copy from")

	// Import adopts every node pool the platform made and this configuration
	// manages one, so the first plan narrows the set. Its apply makes no API
	// call.
	planFile := filepath.Join(d.runDir, "import-plan.txt")
	f, err := os.OpenFile(planFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	status := d.tf(f, f, append([]string{"plan", flagDetailedExitcode, flagNoInput, flagNoColor}, vars...)...)
	_ = f.Close()
	switch status {
	case 0:
		d.good("the plan after import is already clean")
	case 2:
		plan, err := os.ReadFile(planFile) //nolint:gosec // the run's own file
		if err != nil {
			return err
		}
		lines := strings.Split(string(plan), "\n")
		// A replacement here destroys a cluster nobody touched. An early
		// version of the provider did that over cluster_type's resolved
		// reference.
		if regexp.MustCompile(`must be replaced|forces replacement|destroy and then create`).Match(plan) {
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
			return die(`the plan after import proposes REPLACING a running resource.
   Nothing changed but the state's provenance, so this is a provider bug, not a
   user error. Read internal/provider/clustertyperef.go.`)
		}
		d.note("the plan proposes one change to the cluster, and it is expected:")
		show := false
		for _, line := range lines {
			if strings.Contains(line, "will be updated in-place") {
				show = true
			}
			if show {
				d.out.Println("     " + line)
				if strings.HasPrefix(line, "    }") {
					break
				}
			}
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
		before := lineCount(d.log)
		if d.tf(io.Discard, nil, append([]string{"apply", flagAutoApprove, flagNoInput, flagNoColor}, vars...)...) != 0 {
			return die("the reconciling apply failed")
		}
		d.note(fmt.Sprintf("requests during that apply: %d (reads only — no PATCH, no scale)", lineCount(d.log)-before))
		if after := d.tf(io.Discard, nil, append([]string{"plan", flagDetailedExitcode, flagNoInput, flagNoColor}, vars...)...); after != 0 {
			return die("the plan after reconciling still proposes changes (exit %d)", after)
		}
		d.good("reconciled, and the plan is clean")
	default:
		return die("the plan after import failed with exit %d", status)
	}

	d.step("8/8  terraform destroy")
	if d.tf(nil, nil, append([]string{"destroy", flagAutoApprove, flagNoInput, flagNoColor}, vars...)...) != 0 {
		return die("terraform destroy failed")
	}
	d.good("destroyed")

	d.step("What the fake saw")
	if err := d.summary(); err != nil {
		return err
	}

	d.out.Printf("\n%s%sPASS%s — against a fake. Read the header of internal/tools/demo/main.go for the caveats.\n", d.green, d.bold, d.reset)
	d.out.Printf("\nIterate: %smake demo-up%s, then edit %sexamples/demo/main.tf%s and run terraform there.\n\n", d.bold, d.reset, d.bold, d.reset)
	return nil
}

var logTime = regexp.MustCompile(`^[0-9/]+ [0-9:]+ `)

// summary is what the fake saw: its last 25 requests, and how many token
// mints there were for how many requests.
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
