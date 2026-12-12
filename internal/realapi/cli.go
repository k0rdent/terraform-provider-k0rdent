// Package realapi is the real-API check, make live and make live-storage: the
// runs that need a real k0rdent API, and the record CI holds every pull
// request to. internal/tools/realapi is its command, and TESTING.md says what
// each make target runs it with.
package realapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// Main runs the command args name, from the repository root, and returns the
// process's exit status.
func Main(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signalContext()
	defer stop()
	o := newOutput(stdout, stderr)
	repo, err := os.Getwd()
	if err != nil {
		return o.die(err)
	}
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	switch strings.Join(args[:min(len(args), 2)], " ") {
	case "live preflight":
		err = livePreflight(ctx, o, repo)
	case "live run":
		err = liveRun(ctx, o, repo)
	case "storage validate":
		err = storageValidate(ctx, o, repo)
	case "storage run":
		err = storageRun(ctx, o, repo)
	default:
		switch arg(0) {
		case "run":
			err = checkRun(ctx, o, repo)
		case "hardware":
			err = hardware(ctx, o, repo)
		case "verify":
			err = CheckRecord(repo, false, stdout)
		case "verify-release":
			err = CheckRecord(cmpOr(arg(1), repo), true, stdout)
		case "stack-check":
			_, err = stackCheck(ctx, o, repo)
		case "api-version":
			err = printAPIVersion(o.msg)
		case "hash":
			err = printHash(o.msg, arg(1), cmpOr(arg(2), repo))
		default:
			err = errors.New("usage: realapi run|hardware|verify|verify-release [TREE]|hash fake|code|fake-list|code-list|hashing [TREE]|stack-check|api-version|live preflight|live run|storage validate|storage run")
		}
	}
	var sig signalled
	switch {
	case errors.As(err, &sig):
		return int(sig)
	case err != nil:
		return o.die(err)
	}
	if err = errors.Join(o.msg.Err(), o.errMsg.Err()); err != nil {
		return o.die(err)
	}
	return 0
}

// printAPIVersion says which API a run against the endpoint will meet, by the
// rule the run itself holds to: on this machine, the kind stack's images; on
// a landscape with hardware, LandscapeAPIVersion's.
func printAPIVersion(out *cliout.Writer) error {
	// The tests stand the fake in for a landscape with hardware on loopback.
	if onThisMachine(host(getenv("ENDPOINT"))) && os.Getenv("REAL_API_HARDWARE_TEST_LOOPBACK") != "1" {
		v, err := stackAPIVersion(kubeContext())
		if err == nil {
			out.Printf("API %s, read from the API's images, on kind\n", v)
		}
		return err
	}
	v, source, err := LandscapeAPIVersion()
	if err == nil {
		out.Printf("API %s, %s, on hardware\n", v, source)
	}
	return err
}

func printHash(out *cliout.Writer, which, tree string) error {
	var h string
	var err error
	switch which {
	case "fake", "code":
		h, err = TreeHash(which, tree)
	case "fake-list", "code-list":
		h, err = ListHash(strings.TrimSuffix(which, "-list"), tree)
	case "hashing":
		h = fmt.Sprint(Hashing)
	default:
		err = errors.New("usage: realapi hash fake|code|fake-list|code-list|hashing [TREE]")
	}
	if err == nil {
		out.Println(h)
	}
	return err
}

// signalled is the status a run that a signal stopped exits with, after its
// cleanup.
type signalled int

func (s signalled) Error() string { return fmt.Sprintf("stopped by a signal, exit %d", int(s)) }

// stoppedBy is the status for the signal that ended ctx, 130 for an
// interrupt and 143 for a TERM, as a shell's trap exits.
func stoppedBy(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	if errors.Is(context.Cause(ctx), errTerm) {
		return signalled(143)
	}
	return signalled(130)
}

var errTerm = errors.New("terminated")

// signalContext is cancelled by the first interrupt or TERM, with errTerm as
// its cause for a TERM. A second signal gets the default action: a second
// ctrl-C leaves everything in place.
func signalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		s, ok := <-ch
		if !ok {
			return
		}
		signal.Reset(os.Interrupt, syscall.SIGTERM)
		if s == syscall.SIGTERM {
			cancel(errTerm)
		}
		cancel(errors.New("interrupted"))
	}()
	return ctx, func() { signal.Stop(ch); close(ch); cancel(nil) }
}

// output prints a run's progress, as the scripts it replaces did: a step, a
// note, a pass, a warning, and the failure that ends the run.
type output struct {
	// out and err are as given, for a subprocess, so a terminal stays one.
	// The run's own lines go through msg and errMsg.
	out, err                         io.Writer
	msg, errMsg                      *cliout.Writer
	b, dim, green, yellow, red, rset string
}

func newOutput(stdout, stderr io.Writer) *output {
	o := &output{out: stdout, err: stderr, msg: cliout.New(stdout), errMsg: cliout.New(stderr)}
	// Colours only on a terminal, so a piped run stays readable.
	if f, ok := stdout.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			o.b, o.dim, o.green, o.yellow, o.red, o.rset = "\033[1m", "\033[2m", "\033[32m", "\033[33m", "\033[31m", "\033[0m"
		}
	}
	return o
}

func (o *output) step(s string) { o.msg.Printf("\n%s━━ %s %s\n", o.b, s, o.rset) }
func (o *output) note(f string, a ...any) {
	o.msg.Printf("%s   %s%s\n", o.dim, fmt.Sprintf(f, a...), o.rset)
}
func (o *output) good(f string, a ...any) {
	o.msg.Printf("%s   ✓ %s%s\n", o.green, fmt.Sprintf(f, a...), o.rset)
}
func (o *output) warn(f string, a ...any) {
	o.msg.Printf("%s   ! %s%s\n", o.yellow, fmt.Sprintf(f, a...), o.rset)
}
func (o *output) say(f string, a ...any) { o.msg.Printf(f+"\n", a...) }
func (o *output) die(err error) int {
	o.errMsg.Printf("\n%s   ✗ %s%s\n\n", o.red, err, o.rset)
	return 1
}

func fail(f string, a ...any) error { return fmt.Errorf(f, a...) }
func envVar(suffix string) string   { return provider.EnvVar(suffix) }
func getenv(suffix string) string   { return os.Getenv(envVar(suffix)) }

// need fails unless each tool is on PATH.
func need(tools ...string) error {
	for _, t := range tools {
		if _, err := exec.LookPath(t); err != nil {
			return fail("%s is required but not on PATH", t)
		}
	}
	return nil
}

// host is an endpoint's host, port included, which a confirm has to match.
func host(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		return u.Host
	}
	h := endpoint
	if _, rest, ok := strings.Cut(h, "://"); ok {
		h = rest
	}
	h, _, _ = strings.Cut(h, "/")
	return h
}

// encrypted is whether the credential may go to endpoint: https, or http to
// localhost or a loopback IP, named literally, as the provider takes it.
func encrypted(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || strings.TrimSpace(endpoint) != endpoint || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		h := u.Hostname()
		return h == "localhost" || isLoopbackIP(h)
	}
	return false
}

// onThisMachine is whether host names localhost or 127.0.0.1, with or without
// a port: a kind stack.
func onThisMachine(h string) bool {
	name, _, _ := strings.Cut(h, ":")
	return name == "localhost" || name == "127.0.0.1"
}

// credential is the provider's credential from the environment: a service
// account, or an API key.
func credential() (k0rdent.Credential, string, error) {
	id, secret, key := getenv("CLIENT_ID"), getenv("CLIENT_SECRET"), getenv("API_KEY")
	switch {
	case id != "" || secret != "":
		if id == "" || secret == "" {
			return nil, "", fail("the client_credentials grant needs both %s and %s", envVar("CLIENT_ID"), envVar("CLIENT_SECRET"))
		}
		if key != "" {
			return nil, "", errors.New("both a service account and an API key are set, and they are different identities. Unset whichever you did not mean to use")
		}
		return k0rdent.NewServiceAccountCredential(id, secret, nil), "service account", nil
	case key != "":
		return k0rdent.NewAPIKeyCredential(key, nil), "API key", nil
	}
	return nil, "", fail("no credential. Set %s and %s for a service account, or %s for an API key", envVar("CLIENT_ID"), envVar("CLIENT_SECRET"), envVar("API_KEY"))
}

func (o *output) bold(s string) string { return o.b + s + o.rset }

func resourceName(suffix string) string { return provider.ResourceName(suffix) }
