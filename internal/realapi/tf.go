package realapi

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func env(set map[string]string, unset ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if _, over := set[k]; !over && !slices.Contains(unset, k) {
			out = append(out, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(set)) {
		out = append(out, k+"="+set[k])
	}
	return out
}

func isLoopbackIP(h string) bool {
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func terraformBin() (execpath.TerraformCLI, error) {
	if b := os.Getenv("TF_BIN"); b != "" {
		return execpath.PinTerraformCLI(b)
	}
	for _, b := range []string{"terraform", "tofu"} {
		if cli, err := execpath.PinTerraformCLI(b); err == nil {
			return cli, nil
		}
	}
	return execpath.TerraformCLI{}, errors.New("neither terraform nor tofu is on PATH. On macOS: brew install terraform")
}

func cliVersion(bin execpath.TerraformCLI) string {
	if err := bin.Check(); err != nil {
		return ""
	}
	// #nosec G204 -- TerraformCLI checks the executable selected at startup still matches its pinned file. The only argument is version.
	out, err := exec.Command(bin.Path(), "version").Output()
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return line
}

// openRunFile opens a file directly under its run directory.
func openRunFile(dir, name string, flags int) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.OpenFile(name, flags, 0o600)
}

func readTreeFile(tree, name string) ([]byte, error) {
	root, err := os.OpenRoot(tree)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(name)
}

func readText(path string) string {
	b, err := readTreeFile(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return ""
	}
	return string(b)
}

func seconds(name string, def int) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return time.Duration(def) * time.Second, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fail("%s is %q, want a whole number of seconds", name, v)
	}
	return time.Duration(n) * time.Second, nil
}

func buildProvider(ctx context.Context, o *output, repo, dir, version string) (string, error) {
	goEnv := exec.Command("go", "env", "GOOS", "GOARCH")
	if err := execpath.Pin(goEnv); err != nil {
		return "", fail("could not read go env: %v", err)
	}
	platform, err := goEnv.Output()
	if err != nil {
		return "", fail("could not read go env: %v", err)
	}
	bin := filepath.Join(dir, "plugins", provider.RegistryNamespace, provider.ProviderTypeName, version,
		strings.Join(strings.Fields(string(platform)), "_"))
	if mkdirErr := os.MkdirAll(bin, 0o700); mkdirErr != nil {
		return "", mkdirErr
	}
	args, err := (execpath.GoBuild{
		Output: filepath.Join(bin, "terraform-provider-"+provider.ProviderTypeName), Package: ".", MainVersion: version,
	}).Args()
	if err != nil {
		return "", fail("could not build the provider: %v", err)
	}
	// #nosec G204 -- GoBuild.Args checks the provider package and linker version and yields an absolute output path. Pin makes the selected Go path absolute and checks it is a regular file.
	cmd := exec.CommandContext(ctx, "go", args...)
	if err := execpath.Pin(cmd); err != nil {
		return "", fail("could not build the provider: %v", err)
	}
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fail("could not build the provider: %v\n%s", err, out)
	}
	o.good("built terraform-provider-%s", provider.ProviderTypeName)
	rc := filepath.Join(dir, "terraform.rc")
	return rc, os.WriteFile(rc, fmt.Appendf(nil, "provider_installation {\n  dev_overrides {\n    %q = %q\n  }\n  direct {}\n}\n",
		provider.RegistryNamespace+"/"+provider.ProviderTypeName, bin), 0o600)
}

type builtTool struct{ path string }

func goBuild(ctx context.Context, repo, dir, pkg string) (builtTool, error) {
	out := filepath.Join(dir, filepath.Base(pkg))
	args, err := (execpath.GoBuild{Output: out, Package: "./" + pkg}).Args()
	if err != nil {
		return builtTool{}, fmt.Errorf("could not build %s: %w", pkg, err)
	}
	// #nosec G204 -- GoBuild.Args checks the package syntax and yields an absolute output path. Pin makes the selected Go path absolute and checks it is a regular file.
	cmd := exec.CommandContext(ctx, "go", args...)
	if pinErr := execpath.Pin(cmd); pinErr != nil {
		return builtTool{}, fmt.Errorf("could not build %s: %w", pkg, pinErr)
	}
	cmd.Dir = repo
	if b, buildErr := cmd.CombinedOutput(); buildErr != nil {
		return builtTool{}, fail("could not build %s: %v\n%s", pkg, buildErr, b)
	}
	path, err := filepath.Abs(out)
	if err != nil {
		return builtTool{}, err
	}
	if err := execpath.CheckBuilt(path); err != nil {
		return builtTool{}, err
	}
	return builtTool{path: path}, nil
}

func privateDir(dir string) error {
	if st, err := os.Lstat(dir); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fail("%s is a symlink. Refusing to use it as a private directory; remove it, or point at another path", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail("could not create %s: %v", dir, err)
	}
	st, err := os.Lstat(dir)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fail("%s isn't a directory of its own. Refusing to use it as a private directory; point at another path", dir)
	}
	if ownershipErr := checkDirectoryOwnership(dir, st); ownershipErr != nil {
		return ownershipErr
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(st, opened) {
		return fail("%s changed while opening it as a private directory", dir)
	}
	if err := root.Chmod(".", 0o700); err != nil {
		return fail("could not make %s private: %v", dir, err)
	}
	if st, err := root.Stat("."); err != nil || st.Mode().Perm()&0o077 != 0 {
		return fail("%s is still open to other users after chmod, not 0700. Refusing to use it as a private directory; point at another path", dir)
	}
	return nil
}

type tfRun struct {
	o             *output
	bin           execpath.TerraformCLI
	dir           string
	env           []string
	pace          time.Duration
	results       string
	heartbeat     time.Duration
	inventory     *destroyInventory
	sweepEndpoint string
	hardware      bool
	hardwareLock  *os.File
	readRetry     retryWindow
	lost          map[string]bool // directories a destroy found without a readable state
	until         time.Time       // when set, no command goes on after it
	creates       *createGuard    // when set, a destroy waits for the run's creates
	// Two interrupts make Terraform exit at once and can lose state, so ctrl-C reaches only the runner.
	ownGroup bool
}

const (
	flagAutoApprove      = "-auto-approve"
	flagDetailedExitcode = "-detailed-exitcode"
	flagNoInput          = "-input=false"
	flagNoColor          = "-no-color"
)

var errStopped = errors.New("stopped")

func (r *tfRun) sayAt(format string, args ...any) {
	r.o.say("%s[%s]%s "+format, append([]any{r.o.dim, time.Now().Format("15:04:05"), r.o.rset}, args...)...)
}

func (r *tfRun) step(ctx context.Context, name, sub string, action tfAction) error {
	_, err := r.stepWithDetail(ctx, name, sub, action)
	return err
}

func (r *tfRun) stepWithDetail(ctx context.Context, name, sub string, action tfAction) (string, error) {
	if err := sleep(ctx, r.pace); err != nil {
		return "", errStopped
	}
	start := time.Now()
	if r.lost != nil && action.operation == tfDestroy && !stateReadable(sub) {
		r.lost[sub] = true // a destroy passes without one, and leaves an empty one behind
	}
	if err := r.waitBeforeDestroy(ctx, sub, action); err != nil {
		if err != errStopped {
			r.o.warn("%s: %v", name, err)
			r.failStep(name, err)
		}
		return "", err
	}
	result, retried := r.runStep(ctx, name, sub, action)
	if result.err == errStopped && !result.started {
		return retried, errStopped
	}
	label, log := filepath.Base(r.dir)+"/"+name, filepath.Join(r.dir, name+".log")
	code := exitCode(result.err)
	appendLine(filepath.Join(r.dir, "steps"), fmt.Sprintf("%s %d", name, code))
	if !result.started {
		r.result("FAIL", label, result.err.Error()+retried)
		return retried, result.err
	}
	return retried, r.reportStep(label, log, start, code, result.stopped, retried)
}

func (r *tfRun) waitBeforeDestroy(ctx context.Context, sub string, action tfAction) error {
	if r.creates != nil && action.operation == tfDestroy && mayHoldServers(sub) {
		return r.creates.settled(ctx)
	}
	return nil
}

type stepAttempt struct {
	started, stopped bool
	err              error
}

func (r *tfRun) attemptStep(ctx context.Context, name, sub string, action tfAction) stepAttempt {
	log := filepath.Join(r.dir, name+".log")
	label := filepath.Base(r.dir) + "/" + name
	f, err := openRunFile(r.dir, name+".log", os.O_CREATE|os.O_TRUNC|os.O_WRONLY)
	if err != nil {
		return stepAttempt{err: err}
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			r.o.warn("could not close %s: %v", log, closeErr)
		}
	}()
	args, err := action.args(true)
	if err != nil {
		return stepAttempt{err: err}
	}
	if err = r.bin.Check(); err != nil {
		return stepAttempt{err: err}
	}
	// #nosec G204 -- TerraformCLI checks the selected file identity, size, modification time and mode. tfAction fixes the Terraform operations and validates variables, targets, import operands and plan filenames.
	cmd := exec.Command(r.bin.Path(), args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = sub, r.env, f, f
	if r.hardwareLock != nil {
		// Terraform can still be changing the platform after the runner dies.
		inheritHardwareLock(cmd, r.hardwareLock)
	}
	receipt, lost := context.WithCancelCause(context.Background())
	defer lost(nil)
	warnStep := func(err error) { r.o.warn("%s: %v", label, err) }
	closeProxy, err := startSweepProxy(cmd, action, r.sweepEndpoint, lost, warnStep)
	if err != nil {
		return stepAttempt{err: err}
	}
	setProcessGroup(cmd, r.ownGroup)
	start := time.Now()
	if r.results != "" {
		r.sayAt("%s started. Log: %s", label, log)
	}
	if err = cmd.Start(); err != nil {
		closeProxy()
		return stepAttempt{err: err}
	}
	limit, err := r.stepLimit(action.operation, sub)
	if err != nil {
		warnStep(err)
	}
	stopped, err := r.waitStep(ctx, receipt.Done(), cmd, label, log, start, limit.before(r.until))
	closeProxy()
	if lostErr := context.Cause(receipt); lostErr != nil {
		warnStep(lostErr)
		return stepAttempt{err: lostErr} // never repeated
	}
	return stepAttempt{started: true, stopped: stopped, err: err}
}

func (r *tfRun) waitStep(ctx context.Context, lost <-chan struct{}, cmd *exec.Cmd, label, log string, start time.Time, limit commandLimit) (bool, error) {
	watch := supervise(cmd, limit, lost, func(format string, args ...any) { r.o.warn(label+": "+format, args...) })
	defer watch.stop()
	var tick <-chan time.Time
	if r.heartbeat > 0 {
		t := time.NewTicker(r.heartbeat)
		defer t.Stop()
		tick = t.C
	}
	stopped := false
	cancelled := ctx.Done()
	for {
		select {
		case err := <-watch.done:
			return stopped, err
		case <-tick:
			r.sayAt("  %s: %s so far, %s", label, took(time.Since(start)), stillDoing(log))
		case <-cancelled:
			r.o.say("stopping Terraform in %s before the cleanup. Ctrl-C again leaves everything in place.", label)
			watch.interrupt()
			stopped, cancelled = true, nil
		}
	}
}

func (r *tfRun) reportStep(label, log string, start time.Time, code int, stopped bool, retried string) error {
	switch {
	case stopped:
		r.result("STOP", label, "interrupted"+retried)
		return errStopped
	case r.results == "":
	case code == 0:
		r.sayAt("%s passed in %s", label, took(time.Since(start)))
		r.result("PASS", label, took(time.Since(start))+retried)
	default:
		r.sayAt("%s FAILED (exit %d) after %s. Log: %s", label, code, took(time.Since(start)), log)
		for _, l := range firstErrors(log, 3) {
			r.o.say("     %s", l)
		}
		if r.hardware && strings.HasPrefix(label, "real/") && code == 1 && hardwareturn.UnreadyCreateIn(strings.NewReader(readText(log)), false) {
			r.o.say("%s", hardwareturn.WalkthroughUnreadyCreate)
		}
		r.result("FAIL", label, fmt.Sprintf("exit %d after %s, %s", code, took(time.Since(start)), log)+retried)
	}
	if code != 0 {
		return tfStepExit{label: label, code: code, log: log}
	}
	return nil
}

type tfStepExit struct {
	label, log string
	code       int
}

func (e tfStepExit) Error() string {
	return fmt.Sprintf("%s exited %d. Log: %s", e.label, e.code, e.log)
}

func (r *tfRun) output(dir string, action tfAction) ([]byte, error) {
	args, err := action.readArgs()
	if err != nil {
		return nil, err
	}
	if err = r.bin.Check(); err != nil {
		return nil, err
	}
	// #nosec G204 -- TerraformCLI checks the selected file identity, size, modification time and mode. tfAction supplies fixed read and state operations with checked output names, state addresses and plan filenames.
	cmd := exec.Command(r.bin.Path(), args...)
	cmd.Dir, cmd.Env = dir, r.env
	if r.hardwareLock != nil {
		inheritHardwareLock(cmd, r.hardwareLock)
	}
	limit, err := limitFor(action.operation)
	if err != nil {
		return nil, err
	}
	setProcessGroup(cmd, r.ownGroup)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	watch := supervise(cmd, limit.before(r.until), nil, r.o.warn)
	defer watch.stop()
	err = <-watch.done
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		exit.Stderr = stderr.Bytes() // as exec.Cmd.Output reports it
	}
	return stdout.Bytes(), err
}

func (r *tfRun) result(status, step, detail string) {
	if r.results != "" {
		appendLine(r.results, resultText(status, step, detail))
	}
}

func resultText(status, step, detail string) string {
	return strings.TrimRight(fmt.Sprintf("%-5s %-40s %s", status, step, detail), " ")
}

func exitCode(err error) int {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return 1
}

func appendLine(path, line string) {
	f, err := openRunFile(filepath.Dir(path), filepath.Base(path), os.O_CREATE|os.O_APPEND|os.O_WRONLY)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintln(f, line)
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func took(d time.Duration) string {
	s := int(d.Seconds())
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf("%dm", s/60)
	}
	return fmt.Sprintf("%ds", s)
}

var (
	stillLine = regexp.MustCompile(`^(\S+): Still (creating|destroying|modifying|reading)\.\.\.`)
	doneLine  = regexp.MustCompile(`^(\S+): (Creation|Destruction|Modifications|Read) complete`)
)

func stillDoing(log string) string {
	f, err := openRunFile(filepath.Dir(log), filepath.Base(log), os.O_RDONLY)
	if err != nil {
		return "no resource waiting yet"
	}
	defer func() { _ = f.Close() }()
	waiting := map[string]string{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		if m := stillLine.FindStringSubmatch(s.Text()); m != nil {
			waiting[m[1]] = m[2]
		} else if m := doneLine.FindStringSubmatch(s.Text()); m != nil {
			delete(waiting, m[1])
		}
	}
	var parts []string
	for _, a := range slices.Sorted(maps.Keys(waiting)) {
		parts = append(parts, waiting[a]+" "+a)
	}
	if len(parts) == 0 {
		return "no resource waiting yet"
	}
	return "still " + strings.Join(parts, ", ")
}

func firstErrors(log string, n int) []string {
	var out []string
	for _, l := range strings.Split(readText(log), "\n") {
		if len(out) < n && (strings.HasPrefix(l, "Error") || strings.HasPrefix(l, "│ Error")) {
			out = append(out, l)
		}
	}
	return out
}

func client(endpoint string, cred k0rdent.Credential, options ...k0rdent.Option) (*k0rdent.ClientWithResponses, error) {
	defaults := []k0rdent.Option{k0rdent.WithCredential(cred), k0rdent.WithTimeout(30 * time.Second),
		k0rdent.WithUserAgent(provider.ProviderTypeName + "-real-api-check")}
	return k0rdent.New(endpoint, append(defaults, options...)...)
}

// Cluster type versions are the largest responses because that catalog is unpaginated, while other large lists hold at most 100 rows.
const maxResponseBytes = 16 << 20

func get(ctx context.Context, call func(context.Context) (*http.Response, error)) ([]byte, error) {
	for try := 1; ; try++ {
		resp, body, err := readResponse(ctx, call)
		if err == nil {
			err = k0rdent.CheckResponse(resp, body)
		}
		var api *k0rdent.APIError
		if try < 3 && errors.As(err, &api) && api.StatusCode == http.StatusTooManyRequests {
			wait, aerr := strconv.Atoi(api.Header.Get("Retry-After"))
			if aerr != nil || wait <= 0 {
				wait = 60
			}
			if serr := sleep(ctx, time.Duration(min(wait+1, 65))*time.Second); serr != nil {
				return nil, serr
			}
			continue
		}
		return body, err
	}
}

func readResponse(ctx context.Context, call func(context.Context) (*http.Response, error)) (*http.Response, []byte, error) {
	resp, err := call(ctx)
	if err != nil {
		return nil, nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	closeErr := resp.Body.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return resp, body, err
	}
	if len(body) > maxResponseBytes {
		return resp, body, fail("API response body exceeds %d bytes", maxResponseBytes)
	}
	return resp, body, nil
}
