package fakeserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/go-retryablehttp"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const (
	pkg            = "github.com/k0rdent/terraform-provider-k0rdent/internal/tools/fakeapi"
	startupTimeout = 60 * time.Second
	logTailSize    = 4096
)

type Binary struct{ path string }

// See docs/design/acceptance-api-fixtures.md before changing how the child is launched.
func Build(dir string, env []string) (Binary, error) {
	bin := filepath.Join(dir, "fakeapi")
	args, err := (execpath.GoBuild{Output: bin, Package: pkg}).Args()
	if err != nil {
		return Binary{}, fmt.Errorf("building the fake: %w", err)
	}
	// #nosec G204 -- GoBuild.Args validates the fake API package and makes the output path absolute. Pin makes the selected Go path absolute and checks it is a regular file.
	cmd := exec.CommandContext(context.Background(), "go", args...)
	if pinErr := execpath.Pin(cmd); pinErr != nil {
		return Binary{}, fmt.Errorf("building the fake: %w", pinErr)
	}
	cmd.Env = env
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		return Binary{}, fmt.Errorf("building the fake: %w: %s", buildErr, out)
	}
	path, err := filepath.Abs(bin)
	if err != nil {
		return Binary{}, err
	}
	if err := execpath.CheckBuilt(path); err != nil {
		return Binary{}, err
	}
	return Binary{path: path}, nil
}

type Options struct {
	Bin              Binary
	SecretsFile      string
	URLFile          string
	Log              io.Writer
	Detach           bool
	Owned            bool
	VPCWaitTestTypes bool
	WorkloadNodes    bool // serve the Nodes of each cluster
}

type Fake struct {
	URL     string
	Secrets map[string]string
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
	stdin   io.WriteCloser // held open while this process lives, for Owned
}

func (o Options) args() []string {
	args := []string{"-addr", "127.0.0.1:0", "-secrets-file", o.SecretsFile}
	if o.Owned {
		args = append(args, "-exit-with-stdin")
	}
	if o.VPCWaitTestTypes {
		args = append(args, "-test-vpc-wait-types")
	}
	if o.WorkloadNodes {
		args = append(args, "-workload-nodes")
	}
	return args
}

func Start(o Options) (*Fake, error) {
	return start(o, startupTimeout, probeTCP)
}

func start(o Options, limit time.Duration, probe func(context.Context, string) bool) (*Fake, error) {
	if err := execpath.CheckBuilt(o.Bin.path); err != nil {
		return nil, fmt.Errorf("starting the fake: %w", err)
	}
	if removeErr := os.Remove(o.SecretsFile); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return nil, removeErr
	}
	// #nosec G204 -- Build returns the fake API Binary and CheckBuilt checks its absolute path and mode. Options.args fixes the loopback address and passes the secrets path as a flag value.
	cmd := exec.CommandContext(context.Background(), o.Bin.path, o.args()...)
	tail := o.startupLog(cmd)
	cmd.WaitDelay = time.Second
	if o.Detach {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	urls, err := os.OpenFile(o.URLFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = urls.Close() }()
	cmd.Stdout = urls
	fake := &Fake{cmd: cmd, done: make(chan struct{})}
	if o.Owned {
		if fake.stdin, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the fake: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	// Wait once so startup and Kill see the same exit after stderr has drained.
	go func() {
		fake.waitErr = cmd.Wait()
		close(fake.done)
		cancel()
	}()
	return fake.awaitStartup(ctx, o, limit, probe, tail)
}

func (f *Fake) awaitStartup(ctx context.Context, o Options, limit time.Duration, probe func(context.Context, string) bool, tail func() string) (*Fake, error) {
	if !testwait.Until(ctx, 50*time.Millisecond, func() bool {
		raw, readErr := os.ReadFile(o.URLFile)
		if readErr != nil || !strings.HasSuffix(string(raw), "\n") {
			return false
		}
		f.URL = strings.TrimSpace(string(raw))
		return f.URL != ""
	}) {
		return f.startupFailure(tail, fmt.Errorf("waited %s for the fake to print its URL and it was still running", limit))
	}
	secrets, err := ReadSecrets(o.SecretsFile)
	if err != nil {
		return f.startupFailure(tail, err)
	}
	f.Secrets = secrets
	// See docs/design/acceptance-api-fixtures.md before replacing this probe with an HTTP check.
	u, err := url.Parse(f.URL)
	if err != nil {
		return f.startupFailure(tail, fmt.Errorf("the fake printed %q, which is not a URL: %w", f.URL, err))
	}
	if !probe(ctx, u.Host) {
		return f.startupFailure(tail, fmt.Errorf("waited %s for the fake to accept a connection on %s and it was still running", limit, u.Host))
	}
	return f, nil
}

func (f *Fake) startupFailure(tail func() string, err error) (*Fake, error) {
	select {
	case <-f.done:
		detail := strings.TrimSpace(tail())
		if detail != "" {
			detail = ": " + detail
		}
		return nil, fmt.Errorf("the fake exited during startup with %s%s", f.cmd.ProcessState, detail)
	default:
	}
	if kerr := f.Kill(); kerr != nil {
		err = fmt.Errorf("%w, and stopping it failed: %w", err, kerr)
	}
	return nil, err
}

func probeTCP(ctx context.Context, host string) bool {
	dialer := net.Dialer{Timeout: time.Second}
	return testwait.Until(ctx, 50*time.Millisecond, func() bool {
		conn, err := dialer.DialContext(ctx, "tcp", host)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
}

func (f *Fake) Kill() error {
	if err := f.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	<-f.done
	var exit *exec.ExitError
	if errors.As(f.waitErr, &exit) {
		return nil
	}
	return f.waitErr
}

type logTail struct {
	buf bytes.Buffer
}

func (l *logTail) Write(p []byte) (int, error) {
	n := len(p)
	p = p[max(0, n-logTailSize):]
	l.buf.Next(max(0, l.buf.Len()+len(p)-logTailSize))
	_, _ = l.buf.Write(p)
	return n, nil
}

func (o Options) startupLog(cmd *exec.Cmd) func() string {
	// The detached demo keeps writing to its file after the launcher exits.
	if file, ok := o.Log.(*os.File); ok && o.Detach {
		cmd.Stderr = file
		return func() string { return fileTail(file) }
	}
	var tail logTail
	cmd.Stderr = &tail
	if o.Log != nil {
		cmd.Stderr = io.MultiWriter(&tail, o.Log)
	}
	return tail.buf.String
}

func fileTail(file *os.File) string {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	reader, err := os.Open(file.Name())
	if err != nil {
		return ""
	}
	defer func() { _ = reader.Close() }()
	var buf [logTailSize]byte
	n, err := reader.ReadAt(buf[:], max(0, info.Size()-logTailSize))
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return string(buf[:n])
}

var secretNames = []string{"FAKE_CLIENT_ID", "FAKE_CLIENT_SECRET", "FAKE_OWNER_TOKEN", "FAKE_PROJECT_CLIENT_ID", "FAKE_PROJECT_CLIENT_SECRET"}

func ReadSecrets(path string) (map[string]string, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("opening the fake's secrets directory: %w", err)
	}
	defer root.Close()
	body, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("reading the fake's secrets: %w", err)
	}
	secrets := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(name, "#") {
			continue
		}
		secrets[name] = strings.Trim(value, "'")
	}
	for _, name := range secretNames {
		if secrets[name] == "" {
			return nil, fmt.Errorf("the fake's secrets file has no %s", name)
		}
	}
	return secrets, nil
}

// See docs/design/acceptance-api-fixtures.md before changing how the owner token is passed.
func owner(method, rawURL, token string) (int, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.Host == "" || !net.ParseIP(u.Hostname()).IsLoopback() {
		return 0, fmt.Errorf("invalid loopback HTTP URL %q", rawURL)
	}
	req, err := retryablehttp.NewRequestWithContext(context.Background(), method, u.String(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", apiaudit.HarnessUserAgent)
	resp, err := ownerClient.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) {
			return 0, nil
		}
		return 0, err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return 0, err
	}
	return resp.StatusCode, nil
}

var ownerClient = &retryablehttp.Client{
	ErrorHandler: retryablehttp.PassthroughErrorHandler,
	CheckRetry:   func(context.Context, *http.Response, error) (bool, error) { return false, nil },
	HTTPClient: &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DialContext:       (&net.Dialer{Timeout: time.Second}).DialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	},
}

func Ready(url, token string) (int, error) {
	return owner(http.MethodGet, url+"/_harness/ready", token)
}

func Shutdown(url, token string) (int, error) {
	status, err := owner(http.MethodPost, url+"/_harness/shutdown", token)
	if errors.Is(err, io.EOF) {
		return 0, nil
	}
	return status, err
}

func SetEmptyOwnedVPCLists(url, token string, n int) int {
	status, err := owner(http.MethodPost, fmt.Sprintf("%s/_harness/owned-vpc-list-empty/%d", url, n), token)
	if err != nil {
		return 0
	}
	return status
}
