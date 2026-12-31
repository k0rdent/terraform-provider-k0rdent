package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// The fake settles a create, and finishes a cluster's teardown, only after
// many reads when the display name carries these, so a short timeout runs
// out first.
const (
	createsSlowly = "fake-creates-slowly"
	deletesSlowly = "fake-deletes-slowly"
	// The fake settles the create `failed`, a cluster's with reason
	// RESERVATION_FAILED.
	createFails = "fake-create-fails"
)

// slowObject is a cluster or an instance group the fake builds slowly, with
// the given timeouts.
func slowObject(typeName, name, markers, timeouts string) string {
	pool := `"` + accWorkerPool + `" = { node_count = 2 }`
	if typeName == instanceGroupType {
		pool = `"` + accWorkerPool + `" = { size = 1 }`
	}
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  display_name = %q
  node_pool = {
    %s
  }
  timeouts {
    %s
  }
}
`, typeName, name, clusterTypeRef, markers, pool, timeouts)
}

// requestCounter counts one method on one path from the moment it's started,
// since the fake's count runs across every test.
type requestCounter struct {
	method, path string
	before       int
}

func (c *requestCounter) start(t *testing.T) func() {
	fakeOnly(t, countsServed)
	return func() {
		n, err := fakeServed(c.method, c.path)
		if err != nil {
			t.Fatal(err)
		}
		c.before = n
	}
}

// once checks the fake served exactly one since start.
func (c *requestCounter) once() resource.TestCheckFunc {
	return func(*terraform.State) error {
		n, err := fakeServed(c.method, c.path)
		if err != nil {
			return err
		}
		if n-c.before != 1 {
			return fmt.Errorf("the fake served %d %s %s, want one", n-c.before, c.method, c.path)
		}
		return nil
	}
}

// cliRun is one working directory driven by the terraform CLI, against a
// build of the provider through dev_overrides, the way a user's shell drives
// it. terraform-plugin-testing has no untaint step, and the sequence that
// needs one runs here.
type cliRun struct {
	t         *testing.T
	terraform string
	dir       string
	rc        string
	env       []string
}

func newCLIRun(t *testing.T) *cliRun {
	t.Helper()
	return newCLIRunWithConfig(t, func() string { return devOverridesRC(t, builtProvider(t)) })
}

// newCLIRunWithConfig delays building the CLI configuration until after the
// acceptance-only check, which lets a caller choose how Terraform installs
// the provider without building a binary for a skipped test.
func newCLIRunWithConfig(t *testing.T, config func() string) *cliRun {
	t.Helper()
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	c := &cliRun{t: t, terraform: terraformForMigration(t), dir: t.TempDir()}
	c.rc = filepath.Join(c.dir, "terraformrc")
	writeFile(t, c.rc, config())
	return c
}

// formatHCL aligns a configuration that a test builds from parts.
func formatHCL(config string) string {
	return string(hclwrite.Format([]byte(config)))
}

// write formats the config, because tests add and remove lines in it.
func (c *cliRun) write(config string) {
	c.t.Helper()
	writeFile(c.t, filepath.Join(c.dir, "main.tf"), fmt.Sprintf(
		"terraform {\n  required_providers {\n    %s = { source = %q }\n  }\n}\n%s",
		provider.ProviderTypeName, provider.RegistryNamespace+"/"+provider.ProviderTypeName, formatHCL(config)))
}

// addEnv sets one variable for commands in this run alone.
func (c *cliRun) addEnv(name, value string) {
	c.t.Helper()
	c.env = append(c.env, name+"="+value)
}

// run runs terraform with args and returns what it printed and whether it
// exited 0. The provider's settings come from this process's environment,
// which TestMain pointed at the fake.
func (c *cliRun) run(args ...string) (string, bool) {
	c.t.Helper()
	out, err := c.command(append(args, "-no-color")...).CombinedOutput()
	return string(out), err == nil
}

func (c *cliRun) must(args ...string) string {
	c.t.Helper()
	out, code := c.runCode(args...)
	if code != 0 {
		c.t.Fatalf("terraform %v exited %d:\n%s", args, code, out)
	}
	return out
}

func (c *cliRun) destroyOnCleanup() {
	c.t.Cleanup(func() { c.must("destroy", "-auto-approve") })
}

func requireNoManagedState(t *testing.T, c *cliRun) {
	t.Helper()
	out, code := c.runCode("state", "pull")
	if code != 0 && strings.Contains(out, "No state file was found") || code == 0 && strings.TrimSpace(out) == "" {
		return
	}
	var state struct {
		Resources []struct{ Mode, Type string }
	}
	if code != 0 || json.Unmarshal([]byte(out), &state) != nil {
		t.Fatalf("state pull exited %d or returned invalid JSON:\n%s", code, out)
	}
	for _, row := range state.Resources {
		if row.Mode == "managed" {
			t.Fatalf("state holds a managed %s:\n%s", row.Type, out)
		}
	}
}

// command is terraform with args, in this run's directory and environment.
func (c *cliRun) command(args ...string) *exec.Cmd {
	cmd := exec.Command(c.terraform, args...)
	cmd.Dir = c.dir
	cmd.Env = append(quietEnviron(), "TF_CLI_CONFIG_FILE="+c.rc, "TF_IN_AUTOMATION=1", "TF_INPUT=0",
		"CHECKPOINT_DISABLE=1")
	if realAPI {
		rawTerraformCommands.Add(1)
		cmd.Env = append(cmd.Env, "TF_LOG=TRACE", "TF_LOG_PATH="+os.Getenv("TF_ACC_LOG_PATH"))
	}
	cmd.Env = append(cmd.Env, matrixTestEnv(c.t)...)
	cmd.Env = append(cmd.Env, c.env...)
	if realAPI {
		recordRealCommandLog(c.t, cmd.Env)
	}
	return cmd
}

// mustSay fails unless out, folded to single spaces, says every want.
func mustSay(t *testing.T, step, out string, wants ...string) {
	t.Helper()
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	for _, want := range wants {
		if !strings.Contains(flat, want) {
			t.Errorf("%s doesn't say %q:\n%s", step, want, out)
		}
	}
}

// Count only requests from this CLI workspace. Concurrent tests create
// other objects on the same collection.
func checkSingleCreate(t *testing.T, c *cliRun, collection string) func() {
	t.Helper()
	creates := countCreates(t, c, collection)
	return func() {
		t.Helper()
		creates(1)
	}
}

// countCreates counts this workspace's POSTs to a collection, and no other's.
func countCreates(t *testing.T, c *cliRun, collection string) func(want int32) {
	t.Helper()
	var creates atomic.Int32
	proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodPost && req.URL.Path == collection {
			creates.Add(1)
		}
		return false
	})
	return func(want int32) {
		t.Helper()
		if n := creates.Load(); n != want {
			t.Errorf("workspace sent %d POSTs to %s, want %d", n, collection, want)
		}
	}
}

// The whole sequence a user sees when a cluster's or an instance group's
// create outlives its timeout, through the real CLI:
//
//  1. `terraform apply` fails, exit 1, saying it's still being created and to
//     untaint and apply
//  2. `terraform plan`, without the untaint, plans the replacement and warns
//     before any approval that applying it cancels the create
//  3. `terraform untaint` and an apply with `timeouts.create` raised, as the
//     error suggests, waits for the same object and finishes it
//
// With `on_create_timeout = "keep"`, every resource whose create waits skips
// the untaint: the apply that times out exits 0 with a warning and leaves the
// row untainted and `creating`, and the next apply waits for the same UID.
//
// One create is sent in all, and the destroy at the end cleans up.
func TestAccLifecycle_CreateThatTimesOutIsWaitedForAfterAnUntaint(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, tc := range []struct {
		typeName, name, path string
	}{
		{clusterType, "acc-untaint-cluster", "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters"},
		{instanceGroupType, "acc-untaint-group", "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups"},
	} {
		t.Run(tc.typeName, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			addr := tc.typeName + ".test"
			checkCreates := checkSingleCreate(t, c, tc.path)

			c.write(slowObject(tc.typeName, tc.name, createsSlowly, `create = "1s"`))
			out, ok := c.run("apply", "-auto-approve")
			if ok {
				t.Fatalf("the apply passed while the create is still running:\n%s", out)
			}
			mustSay(t, "the apply", out, "is still being created", "still `creating`",
				"terraform untaint '<address>' terraform apply", "Don't run `terraform apply` first")
			t.Cleanup(func() {
				if gone, destroyed := c.run("destroy", "-auto-approve"); !destroyed {
					t.Errorf("cleanup destroy failed:\n%s", gone)
				}
			})

			out, ok = c.run("plan")
			if !ok {
				t.Fatalf("the plan without the untaint was refused, so a destroy would be too:\n%s", out)
			}
			mustSay(t, "the plan without the untaint", out, taintedReplaced(t),
				"is still being created", "tainted, the apply can delete it",
				"To keep it, run `terraform untaint '<address>'` and plan again")

			if untainted, done := c.run("untaint", addr); !done {
				t.Fatalf("untaint failed:\n%s", untainted)
			}
			c.write(slowObject(tc.typeName, tc.name, createsSlowly, `create = "2m"`))
			out, ok = c.run("apply", "-auto-approve")
			if !ok {
				t.Fatalf("the apply after the untaint failed:\n%s", out)
			}
			mustSay(t, "the apply after the untaint", out, "0 added, 1 changed, 0 destroyed")
			if shown, ok := c.run("state", "show", addr); !ok || !regexp.MustCompile(`state\s+=\s+"active"`).MatchString(shown) {
				t.Errorf("the object isn't active in state:\n%s", shown)
			}
			out, _ = c.run("plan", "-detailed-exitcode")
			mustSay(t, "the plan after", out, "No changes.")
			checkCreates()
		})
	}
	for kind, w := range waitingCreates() {
		t.Run("keep/"+kind, func(t *testing.T) {
			t.Parallel()
			name := "acc-keep-" + strings.ReplaceAll(kind, "_", "-")
			c := newCLIRun(t)
			checkCreates := startWaitingCreate(t, c, w, name)
			c.write(w.config(name, createsSlowly, `"1s"`, keepCreate))
			out := c.must("apply", "-auto-approve")
			// Under `keep`, a cluster's wait stops before the timeout, keeping
			// the rest to read what a refresh records, and says so.
			stopped := "The create timeout expired with the"
			if w.typeName == clusterType {
				stopped = "The wait ended shortly before `timeouts.create` with the cluster"
			}
			mustSay(t, "the apply that timed out", out, "is still being created", stopped,
				"State records it untainted", "apply waits for this same")
			uid := requireKeptRow(t, c, w, name, "the timeout")
			requireKeptRefresh(t, c, w, name, "timeout", kind)
			c.write(w.config(name, createsSlowly, `"2m"`, keepCreate))
			requireResumed(t, c, w, uid)
			checkCreates()
		})
	}
}

// A cluster imported while it's still `creating` is waited for by the first
// apply when the plan sends the platform nothing for it: `node_pool` left
// out, or naming only some of the pools the import adopted, or the other
// changes the import guide says send nothing, a `cluster_type` pinned to the
// version the import recorded unversioned and a tag in both `tags` and
// `default_tags`. The wait runs
// under the create's timeout, not the 1s update timeout. An apply that
// changes `on_destroy_busy` doesn't wait, since it's how a destroy is told to
// stop waiting, and the next apply does.
func TestAccLifecycle_ClusterWaitsForCreatingImport(t *testing.T) {
	fakeOnly(t, "it imports a cluster while the fake holds it creating")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	var some = `node_pool = { "` + accWorkerPool + `" = { node_count = 2 } }`
	for _, tc := range []struct {
		name, lines string
		// ref follows the ClusterType reference, to pin a version.
		ref string
		// defaults is the provider's default_tags, and tags the tags the
		// cluster is made with.
		defaults, tags string
		// states is the cluster's state in Terraform after each apply.
		states []string
	}{
		{name: "acc-import-creating-all", states: []string{"active"}},
		{name: "acc-import-creating-some", lines: some, states: []string{"active"}},
		{name: "acc-import-creating-busy", lines: some + "\n  on_destroy_busy = \"cancel\"",
			states: []string{"creating", "active"}},
		{name: "acc-import-creating-pin", ref: "/versions/33333333-3333-3333-3333-333333333333",
			states: []string{"active"}},
		{name: "acc-import-creating-pin-busy", ref: "/versions/33333333-3333-3333-3333-333333333333",
			lines: `on_destroy_busy = "cancel"`, states: []string{"creating", "active"}},
		{name: "acc-import-creating-tags", lines: `tags = { team = "ml" }`, defaults: `{ team = "ml" }`,
			tags: `,"tags":{"team":"ml"}`, states: []string{"active"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			addr := clusterType + ".test"
			t.Cleanup(func() { removeFromFake(t, tc.name) })
			if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/compute/clusters", fmt.Sprintf(
				`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"`+accWorkerPool+`","nodeCount":2}]%s}`,
				tc.name, clusterTypeRef, createsSlowly, tc.tags)); err != nil {
				t.Fatal(err)
			}
			checkFakeStateNow(t, tc.name, "creating")
			config := fmt.Sprintf("resource %q \"test\" {\n  id           = %q\n  cluster_type = %q\n"+
				"  display_name = %q\n  %s\n  timeouts {\n    create = \"2m\"\n    update = \"1s\"\n  }\n}\n",
				clusterType, tc.name, clusterTypeRef+tc.ref, createsSlowly, tc.lines)
			config = formatHCL(config)
			if tc.defaults != "" {
				config += withDefaultTags(tc.defaults)
			}
			c.write(config)
			if out, ok := c.run("import", addr, tc.name); !ok {
				t.Fatalf("the import failed:\n%s", out)
			}
			for i, want := range tc.states {
				if out, ok := c.run("apply", "-auto-approve"); !ok {
					t.Fatalf("apply %d failed:\n%s", i+1, out)
				}
				if shown, ok := c.run("state", "show", addr); !ok ||
					!regexp.MustCompile(`state\s+=\s+"`+want+`"`).MatchString(shown) {
					t.Errorf("the cluster isn't %s in state after apply %d:\n%s", want, i+1, shown)
				}
			}
			out, _ := c.run("plan", "-detailed-exitcode")
			mustSay(t, "the plan after", out, "No changes.")
		})
	}
}

// The sequence a user sees when the platform fails a cluster's or an
// instance group's create, through the real CLI:
//
//  1. `terraform apply` fails, saying it didn't become active, and Terraform
//     keeps it tainted
//  2. `terraform plan` plans to replace it, not a refusal: nothing is being
//     built
//  3. `terraform destroy` runs without an untaint and leaves state empty
func TestAccLifecycle_DestroyRunsPastACreateThePlatformFailed(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, tc := range []struct {
		typeName, name, path string
	}{
		{clusterType, "acc-failed-cluster", "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters"},
		{instanceGroupType, "acc-failed-group", "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups"},
	} {
		t.Run(tc.typeName, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			checkCreates := checkSingleCreate(t, c, tc.path)

			c.write(slowObject(tc.typeName, tc.name, createFails, `create = "5m"`))
			out, ok := c.run("apply", "-auto-approve")
			if ok {
				t.Fatalf("the apply passed while the platform failed the create:\n%s", out)
			}
			mustSay(t, "the apply", out, "did not become active", "failed")
			if tc.typeName == clusterType {
				mustSay(t, "the apply", out, "RESERVATION_FAILED")
			}

			out, ok = c.run("plan")
			if !ok {
				t.Fatalf("the plan after the failed create was refused:\n%s", out)
			}
			mustSay(t, "the plan", out, taintedReplaced(t), "1 to add, 0 to change, 1 to destroy",
				"It's `failed`", "tainted, the apply can delete it", "run `terraform destroy` instead")

			out, ok = c.run("destroy", "-auto-approve")
			if !ok {
				t.Fatalf("the destroy after the failed create failed:\n%s", out)
			}
			mustSay(t, "the destroy", out, "1 destroyed")
			if listed, ok := c.run("state", "list"); !ok || strings.TrimSpace(listed) != "" {
				t.Errorf("state isn't empty after the destroy:\n%s", listed)
			}
			checkCreates()
		})
	}
}

// A destroy whose timeout runs out before the platform reaps the cluster
// fails and leaves it in state, `deleting`, and says the next destroy picks
// the delete up. That destroy, with the timeout raised, waits for the same
// delete: the fake serves one DELETE in all, and the cluster is gone.
func TestAccLifecycle_DestroyThatTimesOutResumesOnTheNextDestroy(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const name = "acc-resume-destroy"
	deletes := &requestCounter{method: "DELETE", path: "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/" + name}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(clusterType, clusterPath),
			deletes.once(),
		),
		Steps: []resource.TestStep{
			{PreConfig: deletes.start(t), Config: slowObject(clusterType, name, deletesSlowly, `delete = "1s"`)},
			{
				Config:  slowObject(clusterType, name, deletesSlowly, `delete = "1s"`),
				Destroy: true,
				ExpectError: regexp.MustCompile(`(?s)did not finish deleting.*still\s+` + "`deleting`" +
					`.*` + "`terraform destroy`" + `\s+again.*rather\s+than\s+sending\s+another`),
			},
			{
				// Raising the delete timeout is an apply, since a destroy reads
				// it from state. It sends nothing to a cluster mid-delete.
				Config: slowObject(clusterType, name, deletesSlowly, `delete = "2m"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					checkFakeState(name, "deleting"),
					deletes.once(),
				),
			},
		},
	})
}
