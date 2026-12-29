package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// The fake holds an upgrade posted to a cluster carrying holdsUpgrade until
// it's cancelled, and never finishes an instance group's create carrying
// createsForever.
const (
	holdsUpgrade   = "fake-holds-upgrade"
	createsForever = "fake-creates-forever"
)

// A create whose wait stops leaves the object tainted, and `terraform
// destroy` has to remove it from whatever state the platform has taken it to
// since. A destroy runs a normal plan first to refresh state, and that plan
// replaces a tainted object, which reads as a create. So each state below
// runs the real CLI:
//
//  1. `terraform apply` with a 1s create timeout fails, tainted, with the
//     uid its answer named
//  2. the fake takes the object to the state under test
//  3. `terraform plan` passes, plans the replacement, and warns what applying
//     it does
//  4. `terraform destroy` removes it with no untaint, and state is empty
//
// A cluster can carry a create token. An instance group has no such tag.
func TestAccCluster_DestroyRunsPastATaintedCreateInEveryState(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	var (
		clusters = "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/"
		groups   = "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/"
	)
	for _, tc := range []struct {
		typeName, name, markers, state string
		// warns is what the plan's warning says for this state.
		warns []string
	}{
		{clusterType, "acc-tainted-creating", neverSettles, "creating",
			[]string{"is still being created", "destroy-first", "create-before-destroy", "terraform untaint <address>"}},
		{clusterType, "acc-tainted-updating", createsSlowly + " " + holdsUpgrade, "updating",
			[]string{"is still being updated", "destroy-first", "create-before-destroy", "terraform untaint <address>"}},
		{clusterType, "acc-tainted-active", createsSlowly, "active",
			[]string{"already exists", "Replacement can destroy the held object", "terraform untaint <address>"}},
		{clusterType, "acc-tainted-failed", createsSlowly + " " + createFails, "failed",
			[]string{"as `failed`.", "Replacement can destroy the held object"}},
		{instanceGroupType, "acc-tainted-group-creating", createsForever, "creating",
			[]string{"is still being created", "destroy-first", "create-before-destroy", "terraform untaint <address>"}},
		{instanceGroupType, "acc-tainted-group-active", createsSlowly, "active",
			[]string{"already exists", "Replacement can destroy the held object", "terraform untaint <address>"}},
		{instanceGroupType, "acc-tainted-group-failed", createsSlowly + " " + createFails, "failed",
			[]string{"as `failed`.", "Replacement can destroy the held object"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			addr := tc.typeName + ".test"
			path := clusters + tc.name
			if tc.typeName == instanceGroupType {
				path = groups + tc.name
			}
			c.write(taintedObject(tc.typeName, tc.name, tc.markers))
			out, ok := c.run("apply", "-auto-approve")
			if ok {
				t.Fatalf("the apply passed while the create is still running:\n%s", out)
			}
			mustSay(t, "the apply", out, "is still being created")
			// The uid the create's answer named, so the destroy below runs
			// with the row bound to the object it made.
			if c.heldUID(addr) == "" {
				t.Error("the tainted row holds no uid")
			}
			destroyed := false
			t.Cleanup(func() {
				if destroyed {
					return
				}
				// The way out the bug left: untaint, then destroy.
				c.run("untaint", addr)
				if gone, done := c.run("destroy", "-auto-approve"); !done {
					t.Errorf("cleanup destroy failed:\n%s", gone)
				}
			})

			switch tc.state {
			case "updating":
				awaitFakeState(t, path, "active")
				if err := postFake(path+"/upgrade", `{}`); err != nil {
					t.Fatal(err)
				}
				awaitFakeState(t, path, "updating")
			case "creating":
				awaitFakeState(t, path, "creating")
			default:
				awaitFakeState(t, path, tc.state)
			}

			out, ok = c.run("plan")
			if !ok {
				t.Errorf("the plan of the tainted %s %s was refused:\n%s", tc.state, tc.typeName, out)
			}
			mustSay(t, "the plan", out, append([]string{taintedReplaced(t),
				"1 to add, 0 to change, 1 to destroy"}, tc.warns...)...)

			out, ok = c.run("destroy", "-auto-approve")
			if !ok {
				t.Fatalf("the destroy of the tainted %s %s failed:\n%s", tc.state, tc.typeName, out)
			}
			destroyed = true
			mustSay(t, "the destroy", out, "1 destroyed")
			// Terraform drops the warnings of the plan a destroy refreshes with.
			mustNotSay(t, "the destroy", out, "if this state holds it")
			if listed, ok := c.run("state", "list"); !ok || strings.TrimSpace(listed) != "" {
				t.Errorf("state isn't empty after the destroy:\n%s", listed)
			}
			if status, _, err := readFake(path); err != nil || status != http.StatusNotFound {
				t.Errorf("the fake still holds %s after the destroy: %d %v", tc.name, status, err)
			}
		})
	}
}

// TestAccCluster_PlanToCreateOverAClusterMadeElsewhereIsRefused checks that
// apply refuses to adopt an unrelated cluster without proof of ownership. The
// plan only warns, so destroy can succeed without deleting that cluster.
func TestAccCluster_PlanToCreateOverAClusterMadeElsewhereIsRefused(t *testing.T) {
	fakeOnly(t, "it makes a cluster out of band at a version only the fake seeds")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-made-elsewhere"
	c := newCLIRun(t)
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters"
	creates := countCreates(t, c, path)
	if err := postFake(path, fmt.Sprintf(`{"id":%q,"clusterType":%q,"displayName":%q}`,
		name, clusterTypeV2, neverSettles)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.write(taintedObject(clusterType, name, neverSettles))
		if out, ok := c.run("import", clusterType+".test", name); !ok {
			t.Errorf("cleanup import failed:\n%s", out)
		}
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	c.write(taintedObject(clusterType, name, neverSettles))
	object := path + "/" + name
	before, unchanged := platformRow(t, object), clusterWrites(t, object)
	plan, code := c.runCode("plan", "-out=create.tfplan")
	if code != 0 {
		t.Fatalf("the plan to create over a cluster made elsewhere exited %d:\n%s", code, plan)
	}
	mustSay(t, "the plan", plan, "1 to add, 0 to change, 0 to destroy", "Warning: The cluster",
		"is still being created", "carries no create token", "terraform untaint <address>",
		`If this state doesn't hold it, applying refuses the create with "already exists" and deletes nothing.`)
	refused, code := c.runCode("apply", "create.tfplan")
	if code != 1 {
		t.Fatalf("the apply over a cluster made elsewhere exited %d:\n%s", code, refused)
	}
	mustSay(t, "the refused apply", refused, "already exists", "was stopped before sending it",
		"it is not taken over", "take it over with this line in the resource", adoptLine(fakeUID(t, object)))
	// No token doesn't mean no apply made it: an imported cluster has none.
	mustNotSay(t, "the plan and the refusal", plan+refused, "wasn't made by a")
	requireNoManagedState(t, c)
	c.step("destroy nothing", 0, "0 destroyed", "destroy", "-auto-approve")
	creates(0)
	unchanged("the plan, the apply and the destroy")
	if after := platformRow(t, object); !reflect.DeepEqual(after, before) {
		t.Errorf("another configuration's cluster changed from %v to %v", before, after)
	}
}

// taintedObject is a cluster or an instance group whose create stops waiting
// after a second. A held upgrade needs a version to upgrade to, so a cluster
// is pinned to one that has a next.
func taintedObject(typeName, name, markers string) string {
	ref, pool := clusterTypeV2, `"`+accWorkerPool+`" = { node_count = 1 }`
	if typeName == instanceGroupType {
		ref, pool = clusterTypeRef, `"`+accWorkerPool+`" = { size = 1 }`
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
    create = "1s"
  }
}
`, typeName, name, ref, markers, pool)
}

// awaitFakeState reads the object from the fake, past the provider, until it
// reports want. Each read is one step of the fake's settle.
func awaitFakeState(t *testing.T, path, want string) {
	t.Helper()
	awaitFakeStateWith(t, currentAcceptanceAPI(), path, want)
}

func awaitFakeStateWith(t *testing.T, api acceptanceAPI, path, want string) {
	t.Helper()
	last := ""
	if !testwait.Retry(context.WithoutCancel(t.Context()), 200, 0, func(_ int) (bool, time.Duration) {
		status, body, err := api.read(path)
		if err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK {
			t.Fatalf("reading %s answered %d", path, status)
		}
		var got struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		last = got.State
		return last == want, 20 * time.Millisecond
	}) {
		t.Fatalf("%s never read %q, last %q", path, want, last)
	}
}
