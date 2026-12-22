package realapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/ext/tryfunc"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/function"
	"github.com/zclconf/go-cty/cty/function/stdlib"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// stub puts an executable shell script named name on a PATH of the test's
// own, ahead of the rest, and returns that directory.
func stub(t *testing.T, bin, name, script string) string {
	t.Helper()
	write(t, filepath.Join(bin, name), "#!/bin/sh\n"+script+"\n")
	if err := os.Chmod(filepath.Join(bin, name), 0o700); err != nil { //nolint:gosec // a test's own stub
		t.Fatal(err)
	}
	return filepath.Join(bin, name)
}

// refusing stubs each tool to fail loudly, so a run that refuses has to do it
// before it builds or runs anything, and puts them first on PATH.
func refusing(t *testing.T, tools ...string) string {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range tools {
		stub(t, bin, tool, `echo "`+tool+` $* must not run before the checks" >&2; exit 1`)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return bin
}

// clean empties every variable a run reads, so the caller's shell can't
// reach the test, then sets kv.
func clean(t *testing.T, kv ...string) {
	t.Helper()
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(k, provider.EnvVar("")) || strings.HasPrefix(k, "REAL_API_") || strings.HasPrefix(k, "LIVE_") ||
			strings.HasPrefix(k, "TF_VAR_") || k == "TF_BIN" || strings.HasPrefix(k, "KUBE") {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		t.Setenv(kv[i], kv[i+1])
	}
}

// runMain runs the command in repo and returns its status and everything it
// printed.
func runMain(t *testing.T, repo string, args ...string) (int, string) {
	t.Helper()
	t.Chdir(repo)
	var out bytes.Buffer
	code := Main(args, &out, &out)
	return code, out.String()
}

func refuses(t *testing.T, what string, code int, out string, want ...string) {
	t.Helper()
	if code == 0 {
		t.Errorf("%s: passed:\n%s", what, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("%s: no %q in:\n%s", what, w, out)
		}
	}
	if strings.Contains(out, "must not run before the checks") {
		t.Errorf("%s: ran a tool before it refused:\n%s", what, out)
	}
}

// standIn is a stack's gateway for the leftovers check: every list is empty
// unless answers names a path ending, and the status and body to answer it
// with.
func standIn(t *testing.T, answers map[string]string) string {
	inventoryFields := map[string]string{
		"clusters": "clusters", "instance-groups": "instanceGroups", "instances": "instances",
		"networks": "networks", "vpcs": "vpcs", "security-groups": "securityGroups",
		"file-stores": "fileStores", "webhooks": "subscriptions",
	}
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"access_token":"t","token_type":"Bearer","expires_in":900}`)
			return
		}
		for end, a := range answers {
			if strings.HasSuffix(r.URL.Path, end) {
				code, body, _ := strings.Cut(a, ":")
				n, err := strconv.Atoi(code)
				if err != nil {
					t.Errorf("the stand-in's answer %q has no status", a)
				}
				w.WriteHeader(n)
				fmt.Fprint(w, body)
				return
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/organizations"):
			fmt.Fprint(w, `{"organizations":[{"id":"o"}],"totalCount":1}`)
		case strings.HasSuffix(r.URL.Path, "/projects"):
			fmt.Fprint(w, `{"projects":[{"id":"p"}],"totalCount":1}`)
		default:
			fmt.Fprintf(w, `{%q:[]}`, inventoryFields[filepath.Base(r.URL.Path)])
		}
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestStorageClaimChecksRefuseAnEmptySpec(t *testing.T) {
	path := "../../examples/live/storage/main.tf"
	raw, err := os.ReadFile(path) //nolint:gosec // a repository fixture
	if err != nil {
		t.Fatal(err)
	}
	file, diags := hclsyntax.ParseConfig(raw, path, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		t.Fatal(diags)
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		t.Fatalf("parsed configuration body has type %T", file.Body)
	}
	var conditions []hcl.Expression
	for _, block := range body.Blocks {
		if block.Type != "check" || len(block.Labels) != 1 || block.Labels[0] != "claim_bound" {
			continue
		}
		for _, assertion := range block.Body.Blocks {
			if assertion.Type == "assert" {
				conditions = append(conditions, assertion.Body.Attributes["condition"].Expr)
			}
		}
	}
	if len(conditions) != 2 {
		t.Fatalf("found %d claim conditions, want volume and storage class", len(conditions))
	}
	alltrue := function.New(&function.Spec{
		Params: []function.Parameter{{Name: "values", Type: cty.DynamicPseudoType}},
		Type:   function.StaticReturnType(cty.Bool),
		Impl: func(args []cty.Value, _ cty.Type) (cty.Value, error) {
			for it := args[0].ElementIterator(); it.Next(); {
				_, value := it.Element()
				if value.IsNull() || !value.True() {
					return cty.False, nil
				}
			}
			return cty.True, nil
		},
	})
	for _, tc := range []struct {
		name string
		spec cty.Value
		want [2]bool
	}{
		{"empty", cty.EmptyTupleVal, [2]bool{false, false}},
		{"populated", cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
			"volume_name": cty.StringVal("pv-1"), "storage_class_name": cty.StringVal("fast"),
		})}), [2]bool{true, true}},
		{"null volume", cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
			"volume_name": cty.NullVal(cty.String), "storage_class_name": cty.StringVal("fast"),
		})}), [2]bool{false, true}},
		{"null storage class", cty.TupleVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
			"volume_name": cty.StringVal("pv-1"), "storage_class_name": cty.NullVal(cty.String),
		})}), [2]bool{true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &hcl.EvalContext{
				Variables: map[string]cty.Value{"data": cty.ObjectVal(map[string]cty.Value{
					"kubernetes_persistent_volume_claim_v1": cty.ObjectVal(map[string]cty.Value{
						"probe": cty.ObjectVal(map[string]cty.Value{"spec": tc.spec}),
					}),
				})},
				Functions: map[string]function.Function{"alltrue": alltrue, "try": tryfunc.TryFunc, "coalesce": stdlib.CoalesceFunc, "length": stdlib.LengthFunc},
			}
			for i, condition := range conditions {
				got, diags := condition.Value(ctx)
				if diags.HasErrors() {
					t.Fatalf("condition %d: %s", i, diags)
				}
				if got.True() != tc.want[i] {
					t.Errorf("condition %d = %s, want %t", i, got.GoString(), tc.want[i])
				}
			}
		})
	}
}

// run and stack-check refuse an endpoint off this machine, and a stack they
// can't show is clean or that runs another API version, before they build or
// create anything. stack-check names a variable the env file sets that's
// missing.
func TestStackCheckRefuses(t *testing.T) {
	// A run that gets past the stack makes its work directory, so it goes
	// where the test cleans up.
	t.Setenv("TMPDIR", t.TempDir())
	repo := newTree(t)
	refusing(t, "go", "terraform", "ssh-keygen", "kubectl")
	for _, endpoint := range []string{"https://api.example.com", "http://localhost.example.com", "http://10.0.0.1:14000"} {
		for _, cmd := range []string{"run", "stack-check"} {
			clean(t, provider.EnvVar("ENDPOINT"), endpoint, provider.EnvVar("REGION"), "r", provider.EnvVar("PROJECT"), "p",
				"REAL_API_ORG_CLIENT_ID", "oid", "REAL_API_ORG_CLIENT_SECRET", "osecret")
			code, out := runMain(t, repo, cmd)
			refuses(t, cmd+" against "+endpoint, code, out, "runs against a local kind stack only")
		}
	}
	for _, v := range []string{provider.EnvVar("REGION"), "REAL_API_ORG_CLIENT_ID"} {
		clean(t, provider.EnvVar("ENDPOINT"), "http://localhost:14000", provider.EnvVar("REGION"), "r", provider.EnvVar("PROJECT"), "p",
			"REAL_API_ORG_CLIENT_ID", "oid", "REAL_API_ORG_CLIENT_SECRET", "osecret", v, "")
		code, out := runMain(t, repo, "stack-check")
		refuses(t, "stack-check with "+v+" empty", code, out, v+" is not set. The env file make real-api-stack writes sets it.")
	}

	bin := t.TempDir()
	stub(t, bin, "kubectl", `echo "ghcr.io/example/k0r-compute:${STACK_VERSION:-v1.3.0-rc.5}"`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	check := func(cmd string, answers map[string]string) string {
		t.Helper()
		clean(t, provider.EnvVar("ENDPOINT"), standIn(t, answers), provider.EnvVar("REGION"), "r", provider.EnvVar("PROJECT"), "p",
			provider.EnvVar("CLIENT_ID"), "id", provider.EnvVar("CLIENT_SECRET"), "secret",
			"REAL_API_ORG_CLIENT_ID", "oid", "REAL_API_ORG_CLIENT_SECRET", "osecret", "REAL_API_CLUSTER_TYPE", "ct")
		_, out := runMain(t, repo, cmd)
		return out
	}
	for _, cmd := range []string{"run", "stack-check"} {
		if out := check(cmd, nil); !strings.Contains(out, "the stack holds nothing from an earlier run") {
			t.Errorf("%s: a stack with nothing on it isn't taken as clean:\n%s", cmd, out)
		}
		for answer, want := range map[string]string{
			`compute/clusters=200:{"clusters":[{"id":"c1"}]}`:                    "the stack holds what an earlier run left: clusters c1",
			`/projects=200:{"projects":[{"id":"p"},{"id":"p2"}],"totalCount":2}`: "the stack holds what an earlier run left: project p2",
			`networking/vpcs=403:{}`:                                             "answered 403, not 200",
			`notifications/webhooks=500:{}`:                                      "answered 500, not 200",
			`storage/file-stores=404:{}`:                                         "answered 404, not 200",
			`networking/networks=200:nope`:                                       "answered 200 with no JSON object",
			`/organizations=403:{}`:                                              "answered 403, not 200",
		} {
			end, a, _ := strings.Cut(answer, "=")
			out := check(cmd, map[string]string{end: a})
			if !strings.Contains(out, want) || strings.Contains(out, "the stack holds nothing from an earlier run") {
				t.Errorf("%s against a stack answering %s: want %q, got:\n%s", cmd, answer, want, out)
			}
		}
	}
	t.Setenv("STACK_VERSION", "v1.3.0-rc.6")
	if out := check("stack-check", nil); !strings.Contains(out, "the stack runs API v1.3.0-rc.6, and ci/real-api/api-version says v1.3.0-rc.5") {
		t.Errorf("a stack at another API version isn't refused:\n%s", out)
	}
}

// hardware refuses localhost, a landscape it wasn't told to confirm, a label
// that could be a host, an unknown switch, the cluster off without the
// peering, a run with no API version and a Terraform that can lose its state
// on an interrupt, before it builds or creates anything.
func TestHardwareRefuses(t *testing.T) {
	repo := newTree(t)
	bin := refusing(t, "go", "ssh-keygen", "kubectl")
	tf := stub(t, bin, "tf", `[ "$1" = version ] && echo "Terraform v1.99.0" && exit 0; echo "tf $* must not run before the checks" >&2; exit 1`)
	old := stub(t, bin, "tf-old", `[ "$1" = version ] && echo "Terraform v1.16.3" && exit 0; echo "tf $* must not run before the checks" >&2; exit 1`)
	hw := func(endpoint string, kv ...string) (int, string) {
		t.Helper()
		clean(t, append([]string{"TF_BIN", tf, provider.EnvVar("ENDPOINT"), endpoint, provider.EnvVar("REGION"), "r", provider.EnvVar("PROJECT"), "p",
			provider.EnvVar("CLIENT_ID"), "id", provider.EnvVar("CLIENT_SECRET"), "secret", "REAL_API_CLUSTER_TYPE", "ct", "REAL_API_VERSION", "v1.3.0-rc.5"}, kv...)...)
		return runMain(t, repo, "hardware")
	}
	for _, e := range []string{"http://localhost:14000", "http://127.0.0.1:14000", "https://localhost"} {
		code, out := hw(e, "REAL_API_CONFIRM", host(e))
		refuses(t, "hardware against "+e, code, out, "on this machine. Hardware mode runs against a landscape with hardware")
	}
	for _, c := range []struct {
		what, endpoint, want string
		kv                   []string
	}{
		{"plain http", "http://api.example.com", "Use https", []string{"REAL_API_CONFIRM", "api.example.com"}},
		{"no confirm", "https://api.example.com", "REAL_API_CONFIRM=api.example.com make real-api-check-hardware", nil},
		{"another host confirmed", "https://api.example.com", "They have to match", []string{"REAL_API_CONFIRM", "api.example.org"}},
		{"an unknown switch off", "https://api.example.com", "REAL_API_BUILD_OFF names webhook", []string{"REAL_API_CONFIRM", "api.example.com", "REAL_API_BUILD_OFF", "webhook"}},
		{"the cluster off but the peering on", "https://api.example.com", "Turn vpc_peering off too", []string{"REAL_API_CONFIRM", "api.example.com", "REAL_API_BUILD_OFF", "cluster"}},
		{"a host as its label", "https://api.example.com", "never a host name", []string{"REAL_API_CONFIRM", "api.example.com", "REAL_API_LANDSCAPE", "api.example.com"}},
		{"no API version", "https://api.example.com", "no API version", []string{"REAL_API_CONFIRM", "api.example.com", "REAL_API_VERSION", ""}},
		{"Terraform 1.16.3", "https://api.example.com", "can lose the whole state when a run is interrupted", []string{"REAL_API_CONFIRM", "api.example.com", "TF_BIN", old}},
	} {
		code, out := hw(c.endpoint, c.kv...)
		refuses(t, "hardware with "+c.what, code, out, c.want)
	}
	if _, err := os.Stat(filepath.Join(repo, ".real-api")); err == nil {
		t.Error("a refused hardware run made .real-api")
	}
}

// LIVE_KEEP=1 writes the variables a kept cluster ended on, the cluster type
// as well as its version, so the drift recipe in TESTING.md can't land on
// whichever type sorts first by then. When they can't be written, the
// cleanup warns and carries on: the destroy is still recorded as skipped.
func TestLiveKeepsTheTypeAndVersion(t *testing.T) {
	for _, broken := range []bool{false, true} {
		repo := t.TempDir()
		write(t, filepath.Join(repo, "examples/live/main.tf"), "")
		bin := t.TempDir()
		stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
		breakKept := ""
		if broken {
			breakKept = `mkdir -p "` + repo + `/.live/kept.tfvars";`
		}
		tf := stub(t, bin, "tf", `case "$1" in version) echo "Terraform v1.99.0" ;; apply) `+breakKept+` echo "Error: the apply failed on purpose"; exit 1 ;; esac`)
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
		clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
			provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_CLUSTER", "tf-live-kept-test",
			"LIVE_KEEP", "1", "LIVE_UPGRADE", "0", "LIVE_MINT_PACE", "0", "TF_VAR_cluster_type_id", "ct-picked", "TF_VAR_cluster_type_version", "ver-oldest")
		code, out := runMain(t, repo, "live", "run")
		if code == 0 {
			t.Fatalf("a run whose apply failed passed:\n%s", out)
		}
		checkKeptLiveVariables(t, repo, out, broken)
	}
}

// make live-storage keeps every KUBE_* variable and KUBECONFIG away from
// Terraform, since the kubernetes provider falls back to them when the
// handed-over host is null. A failed run whose full destroy fails, as it
// does when the kubeconfig can't open for a failed cluster, drops the
// kubernetes resources from state and destroys the cluster alone. When that
// fails too, the result says the cluster may still exist.
func TestStorageCleansUpWithoutTheKubeconfig(t *testing.T) {
	for _, targeted := range []string{"ok", "fail"} {
		repo := t.TempDir()
		write(t, filepath.Join(repo, "examples/live/storage/main.tf"), "")
		bin, calls := t.TempDir(), t.TempDir()
		stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
		tf := stub(t, bin, "tf", `echo "$*" >> "`+calls+`/argv"
env | grep '^KUBE' >> "`+calls+`/kube-env"
case "$1" in
  init) exit 0 ;;
  apply) echo "Error: Could not download the kubeconfig"; exit 1 ;;
  state) [ "$2" = list ] && printf '%s\n' data.k0rdent_cluster_type.chosen k0rdent_kubernetes_cluster.storage kubernetes_persistent_volume_claim_v1.probe kubernetes_pod_v1.probe; exit 0 ;;
  destroy) case "$*" in *-target=*) [ "`+targeted+`" = ok ]; exit ;; *) echo "Error: Could not download the kubeconfig"; exit 1 ;; esac ;;
esac`)
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
		clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
			provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_CLUSTER", "tf-live-storage-test", "LIVE_MINT_PACE", "0",
			"KUBE_HOST", "https://127.0.0.1:6443", "KUBE_TOKEN", "dummy-not-a-secret", "KUBE_CONFIG_PATH", "/dev/null", "KUBE_CTX", "kind", "KUBECONFIG", "/dev/null")
		code, out := runMain(t, repo, "storage", "run")
		if code == 0 {
			t.Fatalf("a run whose apply failed passed:\n%s", out)
		}
		if kube := []byte(readText(filepath.Join(calls, "kube-env"))); len(kube) > 0 {
			t.Errorf("a KUBE_* variable reached Terraform:\n%s", kube)
		}
		argv := []byte(readText(filepath.Join(calls, "argv")))
		var order []string
		for _, l := range strings.Split(string(argv), "\n") {
			switch {
			case strings.HasPrefix(l, "destroy") && strings.Contains(l, "-target=k0rdent_kubernetes_cluster.storage"):
				order = append(order, "targeted")
			case strings.HasPrefix(l, "destroy"):
				order = append(order, "full")
			case l == "state rm -no-color kubernetes_persistent_volume_claim_v1.probe kubernetes_pod_v1.probe":
				order = append(order, "rm")
			}
		}
		if strings.Join(order, " ") != "full rm targeted" {
			t.Errorf("the cleanup ran %q, not full, rm, targeted:\n%s", order, argv)
		}
		results := []byte(readText(filepath.Join(repo, ".live/storage/results.txt")))
		want := map[string]string{"ok": "PASS  destroy                on cleanup, targeted at the cluster after the full destroy failed", "fail": "may still exist"}[targeted]
		if !strings.Contains(string(results), want) {
			t.Errorf("targeted %s: no %q in the results:\n%s", targeted, want, results)
		}
	}
}

func TestGetLimitsResponseBodies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int
		wantError bool
	}{
		{name: "exactly the limit", size: maxResponseBytes},
		{name: "one byte over", size: maxResponseBytes + 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := bytes.Repeat([]byte("x"), tc.size)
			body, err := get(context.Background(), func(context.Context) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(content)),
				}, nil
			})
			if (err != nil) != tc.wantError {
				t.Fatalf("get returned %v for %d bytes, want error %t", err, tc.size, tc.wantError)
			}
			if !tc.wantError && len(body) != maxResponseBytes {
				t.Errorf("get returned %d bytes, want %d", len(body), maxResponseBytes)
			}
		})
	}
}

func TestLivePreflightTokenMintHasTimeout(t *testing.T) {
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/auth/token") {
			t.Errorf("unexpected request before the token mint: %s %s", r.Method, r.URL.Path)
		}
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		api.Close()
	})
	clean(t, "TF_BIN", "tf", provider.EnvVar("ENDPOINT"), api.URL,
		provider.EnvVar("CLIENT_ID"), "dummy-id", provider.EnvVar("CLIENT_SECRET"), "dummy-secret")
	var out bytes.Buffer
	start := time.Now()
	err := livePreflightWithTimeout(context.Background(), newOutput(&out, &out), t.TempDir(), 25*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "could not mint a token") {
		t.Fatalf("hanging token mint returned %v, want a mint error\n%s", err, out.String())
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("hanging token mint returned after %s, want the injected timeout", elapsed)
	}
}

// make live-preflight and make live-storage refuse a cleartext endpoint before
// they mint or build anything, as the provider does: http only to localhost
// or a loopback IP, named literally. The version picker of make live doesn't
// follow a redirect, which would replay its bearer token wherever the
// Location points, and no command the runs start is handed a credential on
// its command line, where any user can read it.
func TestCredentialsStayOnHTTPSAndOffTheCommandLine(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "examples/live/storage/main.tf"), "")
	bin, calls := t.TempDir(), t.TempDir()
	stub(t, bin, "go", `echo "$*" >> "`+calls+`/argv"; case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
	tf := stub(t, bin, "tf", `echo "$*" >> "`+calls+`/argv"; [ "$1" = version ] && echo "Terraform v1.99.0"; exit 0`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	const key, secret = "dummy-api-key-not-a-secret", "dummy-secret-not-a-secret"
	minted := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			minted++
			fmt.Fprint(w, `{"access_token":"t","token_type":"Bearer","expires_in":900}`)
			return
		}
		fmt.Fprint(w, `{"regions":[],"organizations":[],"projects":[],"clusterTypes":[]}`)
	}))
	defer api.Close()
	checkCredentialEndpoints(t, repo, tf, key)
	clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), api.URL, provider.EnvVar("REGION"), "local", provider.EnvVar("PROJECT"), "p1",
		provider.EnvVar("CLIENT_ID"), "dummy-id", provider.EnvVar("CLIENT_SECRET"), secret, "LIVE_MINT_PACE", "0")
	if code, out := runMain(t, repo, "live", "preflight"); code != 0 || minted == 0 {
		t.Errorf("the preflight against a loopback stand-in exited %d after %d mints:\n%s", code, minted, out)
	}
	if argv := []byte(readText(filepath.Join(calls, "argv"))); bytes.Contains(argv, []byte(secret)) || bytes.Contains(argv, []byte(key)) || bytes.Contains(argv, []byte("Bearer")) {
		t.Errorf("a credential reached a command line:\n%s", argv)
	}

	checkCredentialRedirect(t, repo, tf, key)
}

// A landscape with hardware's API version is read from the API's images, or
// taken as the runner states it, and a run fails when the two differ or
// neither is given, so no result reads as proof for an API it didn't run.
// api-version says it at the start of make upgrade-test-real.
func TestLandscapeAPIVersion(t *testing.T) {
	repo := t.TempDir()
	bin := t.TempDir()
	stub(t, bin, "kubectl", `echo "ghcr.io/example/k0r-compute:v1.3.1-rc.2"`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for _, c := range []struct{ stated, kube, want string }{
		{"v1.3.0", "", "API v1.3.0, stated by the runner, on hardware"},
		{"", "prod", "API v1.3.1-rc.2, read from the API's images, on hardware"},
		{"v1.3.1-rc.2", "prod", "API v1.3.1-rc.2, read from the API's images, on hardware"},
		{"v1.3.0", "prod", "REAL_API_VERSION says v1.3.0, and the API images in kube context prod carry v1.3.1-rc.2"},
		{"", "", "no API version"},
	} {
		clean(t, provider.EnvVar("ENDPOINT"), "https://api.example.com", "REAL_API_VERSION", c.stated, "REAL_API_KUBE_CONTEXT", c.kube)
		code, out := runMain(t, repo, "api-version")
		if !strings.Contains(out, c.want) || (code == 0) != strings.HasPrefix(c.want, "API ") {
			t.Errorf("stated %q, context %q: exit %d, want %q:\n%s", c.stated, c.kube, code, c.want, out)
		}
	}
}

// Terraform reads flags only before its arguments, so make live puts its own
// right after the command's words: an import's address and id come last.
func TestLiveTerraformTakesFlagsFirst(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want string }{
		{"import -var a=b k0rdent_kubernetes_cluster.live r/p/c", "import -input=false -no-color -var a=b k0rdent_kubernetes_cluster.live r/p/c"},
		{"state rm k0rdent_kubernetes_cluster.live", "state rm -no-color k0rdent_kubernetes_cluster.live"},
		{"output -json project", "output -no-color -json project"},
	} {
		if got := strings.Join(withFlags(strings.Fields(c.in)), " "); got != c.want {
			t.Errorf("%s: got %q, want %q", c.in, got, c.want)
		}
	}
}

// A run whose import fails has already taken the cluster out of state, so
// the cleanup imports it back before its destroy, or the destroy would find
// nothing and leave the cluster on the landscape.
func TestLiveCleanupBringsBackAClusterTheImportLeftOut(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		failRecovery         string
		wantTail, wantResult string
	}{
		{"recovery import fails", "1", "import import", "FAIL  destroy"},
		{"recovery import succeeds", "0", "import import destroy", "PASS  destroy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			write(t, filepath.Join(repo, "examples/live/main.tf"), "")
			bin, calls := t.TempDir(), t.TempDir()
			stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
			tf := stub(t, bin, "tf", `echo "$1" >> "`+calls+`/argv"
case "$1" in
  version) echo "Terraform v1.99.0" ;;
  output) case "$*" in *worker_nodes*) printf 0 ;; *project*) printf '{"id":"p1"}' ;; *) echo '{}' ;; esac ;;
  import)
    n=0; [ ! -f "`+calls+`/imports" ] || n=$(cat "`+calls+`/imports")
    n=$((n+1)); echo "$n" > "`+calls+`/imports"
    if [ "$n" -eq 1 ] || [ "`+tc.failRecovery+`" = 1 ]; then exit 1; fi
    ;;
esac
exit 0`)
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "p1",
				provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_UPGRADE", "0", "LIVE_MINT_PACE", "0")
			code, out := runMain(t, repo, "live", "run")
			if code == 0 {
				t.Fatalf("a run whose initial import failed passed:\n%s", out)
			}
			if tc.failRecovery == "1" {
				for _, want := range []string{"TF_CLI_CONFIG_FILE=", keptVarsFile, "import", "k0rdent_kubernetes_cluster.live", "r1/p1/", "confirm the import"} {
					if !strings.Contains(out, want) {
						t.Errorf("recovery guidance does not contain %q:\n%s", want, out)
					}
				}
				if strings.Contains(out, "check it by hand: cd") {
					t.Errorf("recovery guidance still recommends a bare destroy:\n%s", out)
				}
			}
			argv := strings.Fields(readText(filepath.Join(calls, "argv")))
			wantTail := strings.Fields(tc.wantTail)
			if len(argv) < len(wantTail) || !slices.Equal(argv[len(argv)-len(wantTail):], wantTail) {
				t.Errorf("cleanup commands = %q, want tail %q", argv, wantTail)
			}
			results := readText(filepath.Join(repo, ".live/results.txt"))
			if !strings.Contains(results, tc.wantResult) {
				t.Errorf("results do not contain %q:\n%s", tc.wantResult, results)
			}
			otherResult := map[string]string{"FAIL  destroy": "PASS  destroy", "PASS  destroy": "FAIL  destroy"}[tc.wantResult]
			if strings.Contains(results, otherResult) {
				t.Errorf("results also contain contradictory %q:\n%s", otherResult, results)
			}
		})
	}
}

func TestLiveQuotesRecoveryCommand(t *testing.T) {
	home := t.TempDir()
	work := filepath.Join(home, "working directory")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	tf := stub(t, t.TempDir(), "tf outside PATH", "exit 1")
	// Close the executable fixture before parallel tests can fork.
	t.Parallel()
	var out bytes.Buffer
	l := &live{o: newOutput(&out, &out), bin: tf, dir: work, rc: filepath.Join(home, "cli's config"),
		runDir: filepath.Join(home, "kept state"), cluster: "example", outOfState: "r1/p1/example"}
	if l.cleanup(t.Context(), "example.invalid") {
		t.Fatal("the failed recovery import passed")
	}
	want := "cd '" + work + "' && TF_CLI_CONFIG_FILE='" + home + "/cli'\"'\"'s config' '" + tf +
		"' import -var-file='" + filepath.Join(l.runDir, keptVarsFile) + "' 'k0rdent_kubernetes_cluster.live' 'r1/p1/example'"
	if !strings.Contains(out.String(), want) {
		t.Errorf("recovery advice does not contain %s\n%s", want, &out)
	}
}

func TestLiveRetainsDiagnosticsAfterImportReconcileFails(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, "examples/live/main.tf"), "")
	bin := t.TempDir()
	stub(t, bin, "go", `case "$1" in env) echo test ;; build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; break; }; shift; done ;; esac`)
	tf := stub(t, bin, "tf", `case "$1" in
  version) echo "Terraform v1.99.0" ;;
  output) case "$*" in *worker_nodes*) printf 0 ;; *project*) printf '{"id":"demo"}' ;; *) echo '{}' ;; esac ;;
  import) touch "$CHECKPOINT.imported" ;;
  apply) if [ -f "$CHECKPOINT.imported" ]; then touch "$CHECKPOINT.reconciled"; fi ;;
  plan)
    if [ -f "$CHECKPOINT.reconciled" ]; then
      echo 'Error: fixture post-import plan could not reach the gateway' >&2
      exit 1
    fi
    if [ -f "$CHECKPOINT.imported" ]; then
      echo 'Plan: 0 to add, 1 to change, 0 to destroy.'
      exit 2
    fi ;;
  destroy) echo 'Error: fixture cleanup could not reach the gateway' >&2; exit 1 ;;
esac
exit 0`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("CHECKPOINT", filepath.Join(t.TempDir(), "phase"))
	clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://example.invalid", provider.EnvVar("REGION"), "r1", provider.EnvVar("PROJECT"), "demo",
		provider.EnvVar("API_KEY"), "dummy-not-a-secret", "LIVE_CONFIRM", "example.invalid", "LIVE_UPGRADE", "0", "LIVE_MINT_PACE", "0")
	code, out := runMain(t, repo, "live", "run")
	refuses(t, "post-import re-plan", code, out, "plan after reconciling failed (exit 1)", "the cleanup destroy FAILED")
	for name, want := range map[string]string{
		"import-reconciled-plan.txt": "fixture post-import plan could not reach the gateway",
		"cleanup-destroy.txt":        "fixture cleanup could not reach the gateway",
	} {
		log := filepath.Join(repo, ".live", name)
		if !strings.Contains(out, log) || strings.Contains(out, want) {
			t.Errorf("the run did not direct the reader to the private %s log:\n%s", name, out)
		}
		info, err := os.Stat(log)
		if err != nil {
			t.Errorf("missing Terraform output for %s: %v", name, err)
			continue
		}
		if info.Mode().Perm() != 0o600 || !strings.Contains(readText(log), want) {
			t.Errorf("%s did not retain the expected Terraform diagnostic in a mode-0600 file", name)
		}
	}
}

func checkKeptLiveVariables(t *testing.T, repo, out string, broken bool) {
	t.Helper()
	results := []byte(readText(filepath.Join(repo, ".live/results.txt")))
	if !strings.Contains(string(results), "SKIP  destroy") || !strings.Contains(string(results), "LIVE_KEEP=1") {
		t.Errorf("broken %t: the kept destroy isn't recorded as skipped:\n%s", broken, results)
	}
	if !strings.Contains(out, "Results: ") {
		t.Errorf("broken %t: the cleanup stopped before the results:\n%s", broken, out)
	}
	if broken {
		if !strings.Contains(out, "could not be written") {
			t.Errorf("an unwritable kept.tfvars gave no warning:\n%s", out)
		}
		return
	}
	kept := []byte(readText(filepath.Join(repo, ".live/kept.tfvars")))
	for _, want := range []string{`cluster_type_id = "ct-picked"`, `cluster_type_version = "ver-oldest"`, `cluster_name = "tf-live-kept-test"`} {
		if !strings.Contains(string(kept), want+"\n") {
			t.Errorf("kept.tfvars has no %s:\n%s", want, kept)
		}
	}
}

func checkCredentialEndpoints(t *testing.T, repo, tf, key string) {
	t.Helper()
	for _, bad := range []string{"http://example.invalid", "http://localhost.example.invalid", "http://127.0.0.1.example.invalid",
		"http://LOCALHOST:1", "http://[::1%25lo0]:1", "http://127.0.0.1@example.invalid:1", "http://10.0.0.1:1"} {
		clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), bad, provider.EnvVar("REGION"), "local", provider.EnvVar("PROJECT"), "p1",
			provider.EnvVar("API_KEY"), key, "LIVE_MINT_PACE", "0", "LIVE_CONFIRM", host(bad))
		for _, cmd := range [][]string{{"live", "preflight"}, {"storage", "run"}} {
			code, out := runMain(t, repo, cmd...)
			refuses(t, strings.Join(cmd, " ")+" against "+bad, code, out, "Use https")
			if strings.Contains(out, "built terraform-provider") {
				t.Errorf("%s built the provider for %s", cmd, bad)
			}
		}
	}
	for _, ok := range []string{"http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1", "https://example.invalid"} {
		clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), ok, provider.EnvVar("REGION"), "local", provider.EnvVar("PROJECT"), "p1", provider.EnvVar("API_KEY"), key)
		if _, out := runMain(t, repo, "storage", "run"); !strings.Contains(out, "Confirm the deployment") {
			t.Errorf("storage run refused %s before its LIVE_CONFIRM gate:\n%s", ok, out)
		}
	}
}

func checkCredentialRedirect(t *testing.T, repo, tf, key string) {
	t.Helper()
	// The picker reads the versions from A, which redirects to B. B must
	// see nothing.
	var reachedB bool
	b := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { reachedB = true }))
	defer b.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"t","token_type":"Bearer","expires_in":900}`)
			return
		}
		http.Redirect(w, r, b.URL+r.URL.Path, http.StatusFound)
	}))
	defer a.Close()
	clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), a.URL, provider.EnvVar("REGION"), "local", provider.EnvVar("PROJECT"), "p1",
		provider.EnvVar("API_KEY"), key, "LIVE_MINT_PACE", "0", "LIVE_CONFIRM", host(a.URL))
	code, out := runMain(t, repo, "live", "run")
	if code == 0 || reachedB || !strings.Contains(out, "could not read the cluster type's versions") || !strings.Contains(out, "refusing to follow") {
		t.Errorf("the upgrade picker followed a redirect, or didn't say it refused one (B reached: %t):\n%s", reachedB, out)
	}
}
