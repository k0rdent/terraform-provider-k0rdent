package fakeserver

import (
	"cmp"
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/apiaudit"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const pkg = "github.com/k0rdent/terraform-provider-k0rdent/internal/tools/fakeapi"

// See docs/design/acceptance-api-fixtures.md before changing how the child is launched.
func Build(dir string, env []string) (string, error) {
	bin := filepath.Join(dir, "fakeapi")
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building the fake: %w: %s", err, out)
	}
	return bin, nil
}

type Options struct {
	Bin              string
	SecretsFile      string
	URLFile          string
	Log              io.Writer
	Detach           bool
	Owned            bool
	VPCWaitTestTypes bool
}

type Fake struct {
	URL     string
	Secrets map[string]string
	cmd     *exec.Cmd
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
	return args
}

func Start(o Options) (*Fake, error) {
	if err := os.Remove(o.SecretsFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	args := o.args()
	cmd := exec.Command(o.Bin, args...) //nolint:gosec // the binary Build made
	cmd.Stderr = o.Log
	if o.Detach {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	urls, err := os.OpenFile(o.URLFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = urls.Close() }()
	cmd.Stdout = urls
	fake := &Fake{cmd: cmd}
	if o.Owned {
		if fake.stdin, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
	}
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting the fake: %w", err)
	}
	fail := func(err error) (*Fake, error) {
		if kerr := fake.Kill(); kerr != nil {
			err = fmt.Errorf("%w, and stopping it failed: %w", err, kerr)
		}
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	testwait.Until(ctx, 50*time.Millisecond, func() bool {
		raw, readErr := os.ReadFile(o.URLFile)
		if readErr != nil || !strings.HasSuffix(string(raw), "\n") {
			return false
		}
		fake.URL = strings.TrimSpace(string(raw))
		return true
	})
	if fake.URL == "" {
		return fail(errors.New("the fake never printed its URL"))
	}
	secrets, err := ReadSecrets(o.SecretsFile)
	if err != nil {
		return fail(err)
	}
	fake.Secrets = secrets
	// See docs/design/acceptance-api-fixtures.md before replacing this probe with an HTTP check.
	u, err := url.Parse(fake.URL)
	if err != nil {
		return fail(fmt.Errorf("the fake printed %q, which is not a URL: %w", fake.URL, err))
	}
	dialer := net.Dialer{Timeout: time.Second}
	if testwait.Until(ctx, 50*time.Millisecond, func() bool {
		conn, err := dialer.DialContext(ctx, "tcp", u.Host)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}) {
		return fake, nil
	}
	return fail(fmt.Errorf("the fake never accepted a connection on %s", u.Host))
}

func (f *Fake) Kill() error {
	if err := f.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	_, err := f.cmd.Process.Wait()
	return err
}

func (f *Fake) Release() error { return f.cmd.Process.Release() }

var secretNames = []string{"FAKE_CLIENT_ID", "FAKE_CLIENT_SECRET", "FAKE_OWNER_TOKEN", "FAKE_PROJECT_CLIENT_ID", "FAKE_PROJECT_CLIENT_SECRET"}

func ReadSecrets(path string) (map[string]string, error) {
	body, err := os.ReadFile(path) //nolint:gosec // a path the caller made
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
	// #nosec G204 -- only loopback HTTP URLs reach curl, with the method and URL passed as separate arguments.
	cmd := exec.Command("curl", "--disable", "--noproxy", "*", "-sS", "-X", method, "-A", apiaudit.HarnessUserAgent, "-o", "/dev/null", "-w", "%{http_code}",
		"--connect-timeout", "1", "--max-time", "2", "-H", "@-", "--url", rawURL)
	cmd.Stdin = strings.NewReader("Authorization: Bearer " + token + "\n")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 7 {
			address := net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "80"))
			conn, dialErr := net.DialTimeout("tcp", address, time.Second)
			if dialErr == nil {
				_ = conn.Close()
			}
			if errors.Is(dialErr, syscall.ECONNREFUSED) {
				return 0, nil
			}
		}
		return 0, fmt.Errorf("curl %s %s: %w", method, rawURL, err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, fmt.Errorf("parse curl HTTP status %q: %w", out, err)
	}
	if code == 0 {
		return 0, errors.New("curl returned no HTTP status")
	}
	return code, nil
}

func Ready(url, token string) (int, error) {
	return owner(http.MethodGet, url+"/_harness/ready", token)
}

func Shutdown(url, token string) (int, error) {
	status, err := owner(http.MethodPost, url+"/_harness/shutdown", token)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 52 {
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
