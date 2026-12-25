package acceptance

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

var apiWalkthroughLifecycleSays = []string{"token ok", `"status": "available"`, "HTTP 201", "active", "HTTP 200", "kubectl --kubeconfig", "HTTP 204", "gone"}

func TestAccWalkthrough_ModeRejectsFakeAndReal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAccWalkthrough_PublicAPIRequests$", "-test.v")
	cmd.Env = append(environWithout("TF_ACC", "AGAINST_FAKE", realConfirm, provider.EnvVar("ENDPOINT")),
		"TF_ACC=1", "AGAINST_FAKE=1", realConfirm+"=example.invalid")
	out, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("AGAINST_FAKE and ACC_REAL_CONFIRM cannot be set together")) {
		t.Fatalf("conflicting modes were not refused before real API setup: %v\n%s", err, out)
	}
}

func TestAPIOnlyModeRejectsReal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAccWalkthrough_PublicAPIRequests$", "-test.v")
	cmd.Env = append(environWithout("TF_ACC", "AGAINST_FAKE", "WALKTHROUGH_API_ONLY", realConfirm, provider.EnvVar("ENDPOINT")),
		"TF_ACC=1", "WALKTHROUGH_API_ONLY=1", realConfirm+"=example.invalid", provider.EnvVar("ENDPOINT")+"=https://example.invalid")
	out, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("WALKTHROUGH_API_ONLY and ACC_REAL_CONFIRM cannot be set together")) {
		t.Fatalf("API-only real mode was not refused before real API setup: %v\n%s", err, out)
	}
}

func TestAPIWalkthroughStopsAfterCreateConflict(t *testing.T) {
	page, err := os.ReadFile("../../docs/guides/walkthrough-api.md")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := walkthrough.APIPaths(string(page), "http://api.invalid")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	requests := filepath.Join(work, "requests.log")
	bin := filepath.Join(work, "bin")
	if mkdirErr := os.Mkdir(bin, 0o700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	const curl = `#!/bin/sh
printf '%s\n' "$*" >> "$REQUEST_LOG"
case "$*" in
  *"/auth/token"*) printf '{"access_token":"token"}\n' ;;
  *"-X POST"*"/clusters") printf '{"message":"already exists"}\n409\n' ;;
  *"-X DELETE"*) : > "$REQUEST_LOG.deleted"; printf '{}\n204\n' ;;
  *"/kubeconfig"*) printf '200' ;;
  *"/runtime/events"*) printf '{"events":[]}\n200\n' ;;
  *"/cluster-types/"*) printf '{"status":"available","selfLink":"cluster-type","nodePools":[{"id":"workers","role":"worker","nodeCountMin":1}]}\n200\n' ;;
  *"/clusters/curl-walkthrough")
    if [ -f "$REQUEST_LOG.deleted" ]; then printf '{"message":"gone"}\n404\n'; else printf '{"state":"active"}\n200\n'; fi ;;
  *) printf '{}\n200\n' ;;
esac
`
	for name, body := range map[string]string{
		"curl":    curl,
		"kubectl": "#!/bin/sh\necho kubectl\n",
		"mktemp":  "#!/bin/sh\numask 077\np=\"$TMPDIR/kubeconfig.$$\"\n: > \"$p\" || exit 1\nprintf '%s\\n' \"$p\"\n",
	} {
		if writeErr := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	script := filepath.Join(work, "lifecycle.sh")
	writeFile(t, script, paths["lifecycle"])
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", script)
	cmd.Dir = work
	cmd.Env = append(environWithout("PATH"),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+work, "REQUEST_LOG="+requests, "FAKE_CLIENT_ID=id", "FAKE_CLIENT_SECRET=secret")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Errorf("the script succeeded after its create was refused\n%s", out)
	}
	if !bytes.Contains(out, []byte("HTTP 409")) {
		t.Errorf("the script did not reach the create conflict\n%s", out)
	}
	if log, readErr := os.ReadFile(requests); readErr != nil || bytes.Contains(log, []byte("-X DELETE")) {
		t.Errorf("the script sent DELETE after its create was refused: %v\n%s", readErr, log)
	}

	// A reader pastes the blocks, so a refused create can't close their shell.
	const refusal = "|| exit 1\n}\n"
	steps, _, found := strings.Cut(paths["lifecycle"], refusal)
	if !found {
		t.Fatalf("step 3 no longer ends with %q", refusal)
	}
	pasted := filepath.Join(work, "pasted.sh")
	writeFile(t, pasted, steps+refusal+"echo shell still open\n")
	interactive := exec.CommandContext(ctx, "bash", "--noprofile", "--norc", "-i", pasted)
	interactive.Dir, interactive.Env = work, cmd.Env
	out, err = interactive.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("create was not accepted")) || !bytes.Contains(out, []byte("shell still open")) {
		t.Errorf("a refused create closed an interactive shell: %v\n%s", err, out)
	}
}

// TestAccWalkthrough_PublicAPIRequests runs the sh blocks docs/guides/walkthrough-api.md shows
// against the fake, as make walkthrough-api-test does, in bash and, when it's
// installed, zsh: once in the page's order, and once with the cancel after
// step 3 and step 4 waiting it out, in place of step 5. kubectl is a
// stand-in, since the fake isn't a Kubernetes API. curl is wrapped, and no
// run may hand it the client secret or the token as an argument.
func TestAccWalkthrough_PublicAPIRequests(t *testing.T) { //nolint:paralleltest // the page builds a cluster of one fixed name
	if !againstFake(t) {
		return
	}
	page, err := os.ReadFile("../../docs/guides/walkthrough-api.md")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := walkthrough.APIPaths(string(page), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	bin, argv := filepath.Join(work, "bin"), filepath.Join(work, "curl-argv.log")
	if err = os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"curl":    fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> '%s'\nexec '%s' \"$@\"\n", argv, curl),
		"kubectl": "#!/bin/sh\necho \"kubectl $*\"\n",
		"mktemp":  "#!/bin/sh\numask 077\np=\"$TMPDIR/kubeconfig.$$\"\n: > \"$p\" || exit 1\nprintf '%s\\n' \"$p\"\n",
	} {
		if err = os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	id, secret := os.Getenv(provider.EnvVar("CLIENT_ID")), os.Getenv(provider.EnvVar("CLIENT_SECRET"))
	env := append(environWithout(slices.Concat(realEnvNames, []string{"PATH", provider.EnvVar("API_KEY")})...),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+work, "FAKE_CLIENT_ID="+id, "FAKE_CLIENT_SECRET="+secret)
	for _, shell := range []string{"bash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			if shell == "bash" {
				t.Fatal("bash is not installed")
			}
			continue
		}
		for _, c := range []struct {
			path string
			says []string
		}{
			{"lifecycle", apiWalkthroughLifecycleSays},
			{"cancel", []string{"token ok", "HTTP 201", "cancelling", "HTTP 202", "failed", `"stateReason":"CANCELLED"`, "HTTP 204", "gone"}},
		} {
			step(t, shell+"/"+c.path, func(t *testing.T) {
				script := filepath.Join(work, c.path+".sh")
				writeFile(t, script, paths[c.path])
				// A wait loop that never ends would hang the run.
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, shell, script)
				var out bytes.Buffer
				cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = work, env, &out, &out
				if err := cmd.Run(); err != nil {
					t.Fatalf("%v\n%s", err, out.String())
				}
				if err := saysInOrder(out.String(), c.says); err != nil {
					t.Fatalf("%v\n%s", err, out.String())
				}
			})
		}
	}
	if args, err := os.ReadFile(argv); err != nil || bytes.Contains(args, []byte(secret)) || bytes.Contains(args, []byte("fake-access-token")) {
		t.Fatalf("the page hands curl the client secret or the token as an argument, or curl never ran: %v", err)
	}
}

// saysInOrder fails unless each of says is on a line after the one before it.
func saysInOrder(out string, says []string) error {
	lines, at := strings.Split(out, "\n"), 0
	for _, s := range says {
		i := slices.IndexFunc(lines[at:], func(l string) bool { return strings.Contains(l, s) })
		if i < 0 {
			return fmt.Errorf("never said %q after line %d", s, at)
		}
		at += i + 1
	}
	return nil
}

// The page's blocks become the two paths, and a page that changed shape or
// wording fails, naming what to update.
func TestAPIWalkthroughPaths(t *testing.T) {
	t.Parallel()
	page, err := os.ReadFile("../../docs/guides/walkthrough-api.md")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := walkthrough.APIPaths(string(page), "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if !strings.Contains(p, "=http://127.0.0.1:1\n") || !strings.Contains(p, `"$FAKE_CLIENT_SECRET"`) || strings.Contains(p, "read -rs") ||
			strings.Contains(p, "<") || strings.Contains(p, "sleep 30") {
			t.Errorf("a path still has what a reader fills in, or the page's wait:\n%s", p)
		}
	}
	if !strings.Contains(paths["cancel"], "cancelling") || strings.Contains(paths["lifecycle"], "cancelling") {
		t.Error("only the cancel path cancels")
	}
	for refusal, edit := range map[string]func(string) string{
		"9 of them":      func(s string) string { return s },
		"8 of them":      func(s string) string { return strings.Replace(s, "```sh\n", "```text\n", 1) },
		"no longer says": func(s string) string { return strings.Replace(s, "<region id>", "<a region>", 1) },
		"no longer reads the": func(s string) string {
			return strings.Replace(s, "read -rs "+provider.EnvVar("CLIENT_SECRET"), "read -r "+provider.EnvVar("CLIENT_SECRET"), 1)
		},
	} {
		_, err := walkthrough.APIPaths(edit(string(page)), "u")
		if (refusal == "9 of them") != (err == nil) || (err != nil && !strings.Contains(err.Error(), refusal)) {
			t.Errorf("%s: %v", refusal, err)
		}
	}
}

func TestAPIWalkthroughRefusesMissingKubeconfig(t *testing.T) {
	t.Parallel()
	out := "token ok\n\"status\": \"available\"\nHTTP 201\nactive\nHTTP 404\nHTTP 204\ngone\n"
	if err := saysInOrder(out, apiWalkthroughLifecycleSays); err == nil {
		t.Fatal("lifecycle accepted a kubeconfig 404 with no node-client invocation")
	}
}

func TestSaysInOrder(t *testing.T) {
	t.Parallel()
	out := "token ok\nHTTP 201\nactive\nHTTP 204 gone"
	for says, ok := range map[string]bool{"token ok,HTTP 201,HTTP 204": true, "HTTP 201,token ok": false, "HTTP 204,gone": false, "active,missing": false} {
		if err := saysInOrder(out, strings.Split(says, ",")); (err == nil) != ok {
			t.Errorf("%s: %v", says, err)
		}
	}
}
