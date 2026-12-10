package acceptance

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

// What the upgrade test and the tests make plan-fake, plan-quality,
// walkthrough-test and walkthrough-api-test run share: the CLI under test run
// as a reader runs it, in a copy of an examples/walkthrough directory filled
// in as a reader fills it in.

// againstFake is whether this run is one of those make targets, which set
// AGAINST_FAKE=1, so make testacc leaves them to their own CI jobs.
func againstFake(t *testing.T) bool {
	t.Helper()
	if os.Getenv("AGAINST_FAKE") == "" || os.Getenv("TF_ACC") == "" {
		// Not a skip, which would leave make testacc's matrix record unfinished.
		t.Log("not run: AGAINST_FAKE=1 and TF_ACC=1 run it, as its make target does")
		return false
	}
	return true
}

// step runs f as a subtest and stops the test when it fails, since each step
// builds on the one before.
func step(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, f) {
		t.FailNow()
	}
}

func buildProvider(t *testing.T, version, bin string) {
	t.Helper()
	if out, err := exec.Command("go", "build", "-ldflags", "-X main.version="+version, "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Fatalf("building this tree: %v: %s", err, out)
	}
}

// devRC is the CLI configuration docs/build-from-source.md writes, which
// runs the build in dir.
func devRC(dir string) string {
	return fmt.Sprintf("provider_installation {\n  dev_overrides {\n    %q = %q\n  }\n  direct {}\n}\n",
		provider.RegistryNamespace+"/"+provider.ProviderTypeName, dir)
}

// syncBuffer takes stdout and stderr, which exec copies on two goroutines.
// It has Write alone, since a bytes.Buffer's ReadFrom would skip the lock.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// execIn runs name in dir with stdin, in env, or the suite's environment when
// env is nil. out is its stdout, and all is everything it printed.
func execIn(env []string, dir, stdin, name string, args ...string) (out, all []byte, err error) {
	cmd := exec.Command(name, args...) //nolint:gosec // the CLI under test, or a shell running the page's commands
	if env == nil {
		env = quietEnviron()
	}
	var stdout bytes.Buffer
	var both syncBuffer
	cmd.Dir, cmd.Env, cmd.Stdin = dir, append(slices.Clip(env), "CHECKPOINT_DISABLE=1"), strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = io.MultiWriter(&stdout, &both), &both
	if err = cmd.Run(); err != nil {
		err = fmt.Errorf("%s %s: %w: %s", filepath.Base(name), strings.Join(args, " "), err, both.b.Bytes()[max(0, both.b.Len()-4000):])
	}
	return stdout.Bytes(), both.b.Bytes(), err
}

func runCLI(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	out, err := tryCLI(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func tryCLI(dir string, args ...string) ([]byte, error) {
	out, _, err := execIn(nil, dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), args...)
	return out, err
}

// environWithout is the suite's environment without the variables keys
// names.
func environWithout(keys ...string) []string {
	var env []string
	for _, kv := range quietEnviron() {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(keys, k) {
			env = append(env, kv)
		}
	}
	return env
}

func getenv(env []string, key string) string {
	for _, kv := range slices.Backward(env) {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			return v
		}
	}
	return ""
}

// walkthroughDir is a copy of one examples/walkthrough directory, where the
// CLI under test runs in env, the reader's environment.
type walkthroughDir struct {
	t         *testing.T
	name, dir string
	env       []string
}

// copyWalkthrough copies root's directory name, or full/ for full-everything,
// into work.
func copyWalkthrough(t *testing.T, root, name, work string, env []string) walkthroughDir {
	t.Helper()
	dir := filepath.Join(work, name)
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(root, strings.TrimSuffix(name, "-everything")))); err != nil {
		t.Fatal(err)
	}
	return walkthroughDir{t: t, name: name, dir: dir, env: env}
}

// try runs the CLI with -no-color and returns everything it printed.
func (w walkthroughDir) try(args ...string) ([]byte, error) {
	_, all, err := execIn(w.env, w.dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), append(args, "-no-color")...)
	return all, err
}

func (w walkthroughDir) run(args ...string) string {
	w.t.Helper()
	all, err := w.try(args...)
	if err != nil {
		w.t.Fatalf("%s: %v", w.name, err)
	}
	return string(all)
}

// decode runs the CLI and decodes its stdout into v.
func (w walkthroughDir) decode(v any, args ...string) {
	w.t.Helper()
	out, _, err := execIn(w.env, w.dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), append(args, "-no-color")...)
	if err == nil {
		err = json.Unmarshal(out, v)
	}
	if err != nil {
		w.t.Fatalf("%s: %v", w.name, err)
	}
}

func (w walkthroughDir) plan(file string) *tfjson.Plan {
	w.t.Helper()
	var p tfjson.Plan
	w.decode(&p, "show", "-json", file)
	return &p
}

// output decodes each output's value into the field of v its name tags.
func (w walkthroughDir) output(v any) {
	w.t.Helper()
	var outs map[string]struct{ Value json.RawMessage }
	w.decode(&outs, "output", "-json")
	values := map[string]json.RawMessage{}
	for k, o := range outs {
		values[k] = o.Value
	}
	raw, err := json.Marshal(values)
	if err == nil {
		err = json.Unmarshal(raw, v)
	}
	if err != nil {
		w.t.Fatalf("%s: outputs: %v", w.name, err)
	}
}

func (w walkthroughDir) edit(file string, change func(string) (string, error)) {
	w.t.Helper()
	path := filepath.Join(w.dir, file)
	body, err := os.ReadFile(path) //nolint:gosec // a copy this test made
	if err == nil {
		var s string
		if s, err = change(string(body)); err == nil {
			err = os.WriteFile(path, []byte(s), 0o600)
		}
	}
	if err != nil {
		w.t.Fatalf("%s: %s: %v", w.name, file, err)
	}
}

// fill writes terraform.tfvars as the reader fills it in. A directory without
// one takes nothing.
func (w walkthroughDir) fill(f tfvars) {
	w.t.Helper()
	if err := f.Fill(w.name, w.dir); err != nil {
		w.t.Fatalf("%s: terraform.tfvars: %v", w.name, err)
	}
}

// What a reader fills in and picks, from internal/walkthrough, which the
// real-API check shares.
type (
	tfvars    = walkthrough.Tfvars
	lookPicks = walkthrough.Picks
)

var readerTfvars = walkthrough.Reader

// pickLook applies look/, which has to change nothing, and picks from its
// output.
func pickLook(look walkthroughDir) lookPicks {
	look.t.Helper()
	look.appliesUnchanged()
	raw, _, err := execIn(look.env, look.dir, "", os.Getenv("TF_ACC_TERRAFORM_PATH"), "output", "-json")
	if err != nil {
		look.t.Fatal(err)
	}
	p, err := walkthrough.Pick(raw)
	if err != nil {
		look.t.Fatal(err)
	}
	return p
}

func (w walkthroughDir) appliesUnchanged(args ...string) {
	w.t.Helper()
	if out := w.run(append([]string{"apply", "-auto-approve", "-input=false"}, args...)...); !strings.Contains(out, "0 added, 0 changed, 0 destroyed") {
		w.t.Fatalf("%s changed something:\n%s", w.name, out)
	}
}

// walkthroughSecrets makes what a reader brings and a runner doesn't: an SSH
// key, made with ssh-keygen as a reader makes theirs, and full/'s webhook
// secret, which it reads from the shell, never from a file. It returns the
// public key's path and the secret's environment variable.
func walkthroughSecrets(t *testing.T) (sshKey, secret string) {
	t.Helper()
	key := filepath.Join(t.TempDir(), "id_ed25519")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "walkthrough@ci", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	return key + ".pub", "TF_VAR_webhook_secret=" + webhookSecretPrefix + rand.Text()
}
