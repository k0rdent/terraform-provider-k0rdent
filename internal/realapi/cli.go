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

func Main(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signalContext()
	defer stop()
	o := newOutput(stdout, stderr)
	repo, err := os.Getwd()
	if err != nil {
		return o.die(err)
	}
	err = runCommand(ctx, o, repo, args)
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

func runCommand(ctx context.Context, o *output, repo string, args []string) error {
	switch strings.Join(args[:min(len(args), 2)], " ") {
	case "live preflight":
		return livePreflight(ctx, o, repo)
	case "live run":
		return liveRun(ctx, o, repo, standaloneRun)
	case "storage validate":
		return storageValidate(ctx, o, repo)
	case "storage run":
		return storageRun(ctx, o, repo)
	case "storage hardware-class":
		return prepareHardwareStorageClass(ctx, o, repo, args[2:])
	default:
		return runSingleCommand(ctx, o, repo, args)
	}
}

func runSingleCommand(ctx context.Context, o *output, repo string, args []string) error {
	arg := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	switch arg(0) {
	case "run":
		return checkRun(ctx, o, repo)
	case "hardware":
		return hardware(ctx, o, repo)
	case "fake-drift":
		return judgeSavedRuns(ctx, o, repo, args[1:])
	case string(verifyFake), string(verifyKindRelease), string(verifyRelease):
		return verifyCLIRecord(repo, recordCheck(arg(0)), arg(1), o.out)
	case "stack-check":
		_, err := stackCheck(ctx, o, repo, stackFull)
		return err
	case "api-version":
		return printAPIVersion(ctx, o.msg)
	case "capture-live-fixtures":
		return captureLiveFixtures(ctx, o, repo)
	case "hash":
		return printHash(o.msg, arg(1), cmpOr(arg(2), repo))
	default:
		return errors.New("usage: realapi run|hardware|fake-drift [RUN]|verify|verify-kind-release [TREE]|verify-release [TREE]|hash fake|code|fake-list|code-list|hashing [TREE]|stack-check|api-version|capture-live-fixtures|live preflight|live run|storage validate|storage run")
	}
}

func verifyCLIRecord(repo string, check recordCheck, tree string, stdout io.Writer) error {
	if check == verifyFake {
		tree = ""
	}
	if tree == "" {
		root, err := recordGitOutput(repo, exec.Command("git", "rev-parse", "--show-toplevel"))
		if err != nil {
			return err
		}
		tree = strings.TrimSuffix(root, "\n")
	}
	if check == verifyKindRelease {
		return checkRecord(tree, check, stdout)
	}
	return CheckRecord(tree, check == verifyRelease, stdout)
}

func printAPIVersion(ctx context.Context, out *cliout.Writer) error {
	if onThisMachine(host(getenv("ENDPOINT"))) && os.Getenv("REAL_API_HARDWARE_TEST_LOOPBACK") != "1" {
		v, err := stackAPIVersion(ctx, kubeContext())
		if err == nil {
			out.Printf("API %s, read from the API's images, on kind\n", v)
		}
		return err
	}
	v, source, err := LandscapeAPIVersion(ctx)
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

type signalled int

func (s signalled) Error() string { return fmt.Sprintf("stopped by a signal, exit %d", int(s)) }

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

// A second signal gets the default action, so a second ctrl-C leaves everything in place.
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

type output struct {
	out, err                         io.Writer
	msg, errMsg                      *cliout.Writer
	b, dim, green, yellow, red, rset string
}

func newOutput(stdout, stderr io.Writer) *output {
	o := &output{out: stdout, err: stderr, msg: cliout.New(stdout), errMsg: cliout.New(stderr)}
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

func need(tools ...string) error {
	for _, t := range tools {
		if _, err := exec.LookPath(t); err != nil {
			return fail("%s is required but not on PATH", t)
		}
	}
	return nil
}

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

func onThisMachine(h string) bool {
	name, _, _ := strings.Cut(h, ":")
	return name == "localhost" || name == "127.0.0.1"
}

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
