// Package fakeserver builds and starts internal/tools/fakeapi, the local fake
// control plane, for the acceptance suite and make demo. One launcher, so
// both start it the same way: loopback only, credentials made for the run and
// written 0600 to a file that must not exist yet, and the owner token in
// those credentials as the only way to stop it from outside.
package fakeserver

import (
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
)

const pkg = "github.com/k0rdent/terraform-provider-k0rdent/internal/tools/fakeapi"

// Build compiles the fake into dir and returns the binary. It's built rather
// than `go run`, so the process a caller signals is the server itself and not
// a wrapper that outlives it. env is the go command's environment, or the
// process's when nil.
func Build(dir string, env []string) (string, error) {
	bin := filepath.Join(dir, "fakeapi")
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building the fake: %w: %s", err, out)
	}
	return bin, nil
}

// Options says how to start the fake.
type Options struct {
	// Bin is the binary Build made.
	Bin string
	// SecretsFile is where the fake writes this run's credentials. Any old
	// file there is removed first, since the fake refuses one that exists.
	SecretsFile string
	// URLFile takes the fake's stdout, which is its URL.
	URLFile string
	// Log takes the fake's request log, its stderr.
	Log io.Writer
	// Detach starts the fake in its own process group, so it keeps running
	// after the caller exits and a Ctrl-C to the caller doesn't reach it.
	// Then Log and URLFile have to be files, or the fake's writes would fail
	// once the caller is gone.
	Detach bool
	// Owned ends the fake when this process ends, however it ends: killed,
	// timed out or panicking, which a deferred stop doesn't survive. The fake
	// reads its stdin to the end, which comes when this process exits.
	Owned bool
}

// Fake is a started fake.
type Fake struct {
	URL     string
	Secrets map[string]string
	cmd     *exec.Cmd
	stdin   io.WriteCloser // held open while this process lives, for Owned
}

// Start starts the fake on a free loopback port and waits, up to ten
// seconds, until it has written its credentials and takes connections.
func Start(o Options) (*Fake, error) {
	if err := os.Remove(o.SecretsFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	args := []string{"-addr", "127.0.0.1:0", "-secrets-file", o.SecretsFile}
	if o.Owned {
		args = append(args, "-exit-with-stdin")
	}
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

	deadline := time.Now().Add(10 * time.Second)
	for fake.URL == "" && time.Now().Before(deadline) {
		if raw, rerr := os.ReadFile(o.URLFile); rerr == nil && strings.HasSuffix(string(raw), "\n") {
			fake.URL = strings.TrimSpace(string(raw))
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if fake.URL == "" {
		return fail(errors.New("the fake never printed its URL"))
	}
	secrets, err := ReadSecrets(o.SecretsFile)
	if err != nil {
		return fail(err)
	}
	fake.Secrets = secrets
	// A connection, not a request: a request would be in the fake's log, and
	// the acceptance suite's audit counts every line there.
	u, err := url.Parse(fake.URL)
	if err != nil {
		return fail(fmt.Errorf("the fake printed %q, which is not a URL: %w", fake.URL, err))
	}
	for time.Now().Before(deadline) {
		if conn, err := net.DialTimeout("tcp", u.Host, time.Second); err == nil {
			_ = conn.Close()
			return fake, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fail(fmt.Errorf("the fake never accepted a connection on %s", u.Host))
}

// Kill stops a fake this process started, and reaps it.
func (f *Fake) Kill() error {
	if err := f.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	_, err := f.cmd.Process.Wait()
	return err
}

// Release lets a detached fake outlive this process.
func (f *Fake) Release() error { return f.cmd.Process.Release() }

// secretNames are what every run's secrets file has to hold.
var secretNames = []string{"FAKE_CLIENT_ID", "FAKE_CLIENT_SECRET", "FAKE_OWNER_TOKEN", "FAKE_PROJECT_CLIENT_ID", "FAKE_PROJECT_CLIENT_SECRET"}

// ReadSecrets reads the file the fake wrote its credentials to: one
// NAME='value' line each, values hex behind a fixed prefix. It's parsed, never
// sourced, so a planted file can't run anything.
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

// owner sends a harness request with the owner token and returns the
// status, or 0 when nothing answered or curl couldn't run. It sends the harness's user agent,
// which the request audit leaves out of the provider's requests.
//
// curl sends it, as it always has: under internal/, Go code sends a request
// only through the generated client, and the fake's harness routes aren't
// in it. The token goes in on stdin (`-H @-`), never in curl's arguments,
// which any user can read.
func owner(method, url, token string) int {
	cmd := exec.Command("curl", "-sS", "-X", method, "-A", apiaudit.HarnessUserAgent, "-o", "/dev/null", "-w", "%{http_code}",
		"--connect-timeout", "1", "--max-time", "2", "-H", "@-", url)
	cmd.Stdin = strings.NewReader("Authorization: Bearer " + token + "\n")
	// curl exits non-zero when nothing answers, and prints 000 for it.
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return code
}

// Ready is the status of the fake's readiness check: 204 when the fake on
// url is the one token owns, 0 when nothing answers.
func Ready(url, token string) int {
	return owner(http.MethodGet, url+"/_harness/ready", token)
}

// Shutdown asks the fake token owns to stop. It answers 202.
func Shutdown(url, token string) int {
	return owner(http.MethodPost, url+"/_harness/shutdown", token)
}
