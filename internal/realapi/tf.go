package realapi

import (
	"bufio"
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
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// env is the process's environment with set added and unset taken out.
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

// terraformBin is TF_BIN, or terraform, or tofu, whichever is on PATH first.
func terraformBin() (string, error) {
	if b := os.Getenv("TF_BIN"); b != "" {
		return b, nil
	}
	for _, b := range []string{"terraform", "tofu"} {
		if p, err := exec.LookPath(b); err == nil {
			return p, nil
		}
	}
	return "", errors.New("neither terraform nor tofu is on PATH. On macOS: brew install terraform")
}

// cliVersion is the first line of the CLI's version, or "" when it has none.
func cliVersion(bin string) string {
	out, err := exec.Command(bin, "version").Output() //nolint:gosec // the CLI under test
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return line
}

// readText is a file of the run's as text, or "" when it can't be read:
// every caller reads a log or a list that may not have been written yet.
func readText(path string) string {
	b, err := os.ReadFile(path) //nolint:gosec // a file of the run's own
	if err != nil {
		return ""
	}
	return string(b)
}

// seconds reads the environment variable name as a number of seconds, or def
// when it's unset.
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

// buildProvider builds the provider into dir/plugins and writes dir/terraform.rc
// with a dev_overrides block that points Terraform at it.
func buildProvider(ctx context.Context, o *output, repo, dir, version string) (string, error) {
	platform, err := exec.Command("go", "env", "GOOS", "GOARCH").Output()
	if err != nil {
		return "", fail("could not read go env: %v", err)
	}
	bin := filepath.Join(dir, "plugins", provider.RegistryNamespace, provider.ProviderTypeName, version,
		strings.Join(strings.Fields(string(platform)), "_"))
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-ldflags", "-X main.version="+version, "-o",
		filepath.Join(bin, "terraform-provider-"+provider.ProviderTypeName), ".")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fail("could not build the provider: %v\n%s", err, out)
	}
	o.good("built terraform-provider-%s", provider.ProviderTypeName)
	rc := filepath.Join(dir, "terraform.rc")
	return rc, os.WriteFile(rc, fmt.Appendf(nil, "provider_installation {\n  dev_overrides {\n    %q = %q\n  }\n  direct {}\n}\n",
		provider.RegistryNamespace+"/"+provider.ProviderTypeName, bin), 0o600)
}

// goBuild builds the tool at pkg, a path under repo, into dir.
func goBuild(ctx context.Context, repo, dir, pkg string) (string, error) {
	out := filepath.Join(dir, filepath.Base(pkg))
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "./"+pkg)
	cmd.Dir = repo
	if b, err := cmd.CombinedOutput(); err != nil {
		return "", fail("could not build %s: %v\n%s", pkg, err, b)
	}
	return out, nil
}

// privateDir makes dir a directory only this user can enter, and refuses a
// symlink or another user's directory, which anyone can plant first under a
// shared /tmp. The mode is read back, since a filesystem that ignores modes
// lets chmod succeed and change nothing.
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
	if sys, ok := st.Sys().(*syscall.Stat_t); !ok || int(sys.Uid) != os.Getuid() {
		return fail("%s belongs to another user. Refusing to use it as a private directory; point at another path", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fail("could not make %s private: %v", dir, err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm()&0o077 != 0 {
		return fail("%s is still open to other users after chmod, not 0700. Refusing to use it as a private directory; point at another path", dir)
	}
	return nil
}

// tfRun runs Terraform for a run: each command's output in a log under dir,
// and its exit status in dir/steps. With results set, it also says when a
// command starts and ends, with a line every heartbeat while it runs, and
// adds the step's result to results. pace is how long to wait before each
// command that signs in: a credential gets ten token mints a minute.
type tfRun struct {
	o         *output
	bin, dir  string
	env       []string
	pace      time.Duration
	results   string
	heartbeat time.Duration
	inventory *destroyInventory
	// ownGroup runs Terraform in a process group of its own, so a
	// terminal's ctrl-C reaches only this run, which sends Terraform one
	// interrupt. Two make it exit at once, which can lose the state of
	// what it's creating.
	ownGroup bool
}

// errStopped is a step a signal stopped.
// The Terraform flags the runs pass.
const (
	flagAutoApprove      = "-auto-approve"
	flagDetailedExitcode = "-detailed-exitcode"
	flagNoInput          = "-input=false"
	flagNoColor          = "-no-color"
)

var errStopped = errors.New("stopped")

// sayAt says a line about a step, stamped with the time of day.
func (r *tfRun) sayAt(format string, args ...any) {
	r.o.say("%s[%s]%s "+format, append([]any{r.o.dim, time.Now().Format("15:04:05"), r.o.rset}, args...)...)
}

// step runs Terraform with args in sub, as step name, and returns its error.
func (r *tfRun) step(ctx context.Context, name, sub string, args ...string) error {
	if err := sleep(ctx, r.pace); err != nil {
		return errStopped
	}
	log := filepath.Join(r.dir, name+".log")
	label := filepath.Base(r.dir) + "/" + name
	f, err := os.Create(log) //nolint:gosec // under the run's own directory
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	cmd := exec.Command(r.bin, append(args, flagNoColor)...) //nolint:gosec // the CLI under test
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = sub, r.env, f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: r.ownGroup}
	start := time.Now()
	if r.results != "" {
		r.sayAt("%s started. Log: %s", label, log)
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var tick <-chan time.Time
	if r.heartbeat > 0 {
		t := time.NewTicker(r.heartbeat)
		defer t.Stop()
		tick = t.C
	}
	stopped := false
	for {
		select {
		case err = <-done:
		case <-tick:
			r.sayAt("  %s: %s so far, %s", label, took(time.Since(start)), stillDoing(log))
			continue
		case <-ctx.Done():
			if !stopped {
				r.o.say("stopping Terraform in %s before the cleanup. Ctrl-C again leaves everything in place.", label)
				if serr := cmd.Process.Signal(os.Interrupt); serr != nil {
					r.o.warn("could not interrupt Terraform: %v", serr)
				}
				stopped = true
			}
			ctx = context.WithoutCancel(ctx)
			continue
		}
		break
	}
	code := exitCode(err)
	appendLine(filepath.Join(r.dir, "steps"), fmt.Sprintf("%s %d", name, code))
	switch {
	case stopped:
		r.result("STOP", label, "interrupted")
		return errStopped
	case r.results == "":
	case code == 0:
		r.sayAt("%s passed in %s", label, took(time.Since(start)))
		r.result("PASS", label, took(time.Since(start)))
	default:
		r.sayAt("%s FAILED (exit %d) after %s. Log: %s", label, code, took(time.Since(start)), log)
		for _, l := range firstErrors(log, 3) {
			r.o.say("     %s", l)
		}
		r.result("FAIL", label, fmt.Sprintf("exit %d after %s, %s", code, took(time.Since(start)), log))
	}
	if code != 0 {
		return fail("%s exited %d. Log: %s", label, code, log)
	}
	return nil
}

// output runs Terraform in dir for what it prints, such as show -json. It
// isn't a step.
func (r *tfRun) output(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command(r.bin, args...) //nolint:gosec // the CLI under test
	cmd.Dir, cmd.Env = dir, r.env
	return cmd.Output()
}

func (r *tfRun) result(status, step, detail string) {
	if r.results != "" {
		appendLine(r.results, strings.TrimRight(fmt.Sprintf("%-5s %-40s %s", status, step, detail), " "))
	}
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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // under the run's own directory
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintln(f, line)
}

// sleep waits d, or until ctx is done.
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

// took is a duration such as 1h52m, 12m or 40s.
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

// stillDoing names what Terraform's "Still creating..." lines in log say
// it's waiting on, or says it hasn't named anything yet.
func stillDoing(log string) string {
	f, err := os.Open(log) //nolint:gosec // under the run's own directory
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

// firstErrors is the first n error lines of a Terraform log.
func firstErrors(log string, n int) []string {
	var out []string
	for _, l := range strings.Split(readText(log), "\n") {
		if len(out) < n && (strings.HasPrefix(l, "Error") || strings.HasPrefix(l, "│ Error")) {
			out = append(out, l)
		}
	}
	return out
}

// client is the provider's own API client for endpoint, with cred.
func client(endpoint string, cred k0rdent.Credential) (*k0rdent.ClientWithResponses, error) {
	return k0rdent.New(endpoint, k0rdent.WithCredential(cred), k0rdent.WithTimeout(30*time.Second),
		k0rdent.WithUserAgent(provider.ProviderTypeName+"-real-api-check"))
}

// get runs one call of the generated client and returns the body of its 2xx
// answer. A 429, on the call or on the token mint before it, is waited out as
// Retry-After asks, twice at most, so a busy credential and a refused one read
// differently.
func get(ctx context.Context, call func(context.Context) (*http.Response, error)) ([]byte, error) {
	for try := 1; ; try++ {
		resp, err := call(ctx)
		var body []byte
		if err == nil {
			body, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err == nil {
				err = k0rdent.CheckResponse(resp, body)
			}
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
