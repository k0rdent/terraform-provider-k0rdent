package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// One Ctrl-C while several creates wait, through the real CLI. Every create
// answers the interrupt at once with its object and a warning, so Terraform
// writes them to state together. Terraform 1.16.0 to 1.16.4 can crash there
// and leave the state file empty (hashicorp/terraform#39283), which the
// interrupt makes likely rather than rare. So:
//
//  1. the apply stops without a crash, and still exits nonzero
//  2. state holds every cluster the platform accepted, each untainted and
//     `creating`, since each create verified its UID
//  3. `terraform destroy` removes them all
func TestAccLifecycle_OneInterruptKeepsEveryCreateInState(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const n = 8
	c := newCLIRun(t)
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("acc-interrupted-%d", i)
	}
	t.Cleanup(func() {
		for _, name := range names {
			cancelAndRemoveFromFake(t, name)
		}
	})
	c.write(fmt.Sprintf(`
resource %q "test" {
  count        = %d
  id           = "acc-interrupted-${count.index}"
  cluster_type = %q
  display_name = %q
  timeouts {
    create = "10m"
  }
}
`, clusterType, n, clusterTypeRef, neverSettles))

	var out bytes.Buffer
	apply := c.command("apply", "-auto-approve", "-no-color")
	apply.Stdout, apply.Stderr = &out, &out
	if err := apply.Start(); err != nil {
		t.Fatal(err)
	}
	accepted := 0
	if !testwait.Within(t.Context(), 2*time.Minute, 100*time.Millisecond, func(ctx context.Context) bool {
		accepted = 0
		for _, name := range names {
			if status, _, err := readFakeContext(ctx, clusterAPIPath(name)); err == nil && status == http.StatusOK {
				accepted++
			}
		}
		return accepted == n
	}) {
		t.Fatalf("%d of %d creates were accepted, and stopping the apply said: %v",
			accepted, n, apply.Process.Kill())
	}
	if err := apply.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	var exited *exec.ExitError
	if err := apply.Wait(); !errors.As(err, &exited) {
		t.Fatalf("the interrupted apply ended with %v, not a failure:\n%s", err, out.String())
	}
	for _, crash := range []string{"TERRAFORM CRASH", "panic:", "Failed to serialize"} {
		if strings.Contains(out.String(), crash) {
			t.Fatalf("the interrupted apply says %q:\n%s", crash, out.String())
		}
	}
	mustSay(t, "the interrupted apply", out.String(), "is still being created",
		"The run was interrupted while the cluster was", "State records it untainted")

	pulled, ok := c.run("state", "pull")
	if !ok {
		t.Fatalf("state pull failed:\n%s", pulled)
	}
	var state struct {
		Resources []struct {
			Mode, Type string
			Instances  []struct {
				Status     string `json:"status"`
				Attributes struct {
					ID    string `json:"id"`
					State string `json:"state"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal([]byte(pulled), &state); err != nil {
		t.Fatalf("state after the interrupt isn't JSON: %v\n%s", err, pulled)
	}
	type row struct{ status, state string }
	kept := map[string]row{}
	for _, r := range state.Resources {
		if r.Mode != "managed" || r.Type != clusterType {
			continue
		}
		for _, i := range r.Instances {
			kept[i.Attributes.ID] = row{i.Status, i.Attributes.State}
		}
	}
	for _, name := range names {
		switch got, ok := kept[name]; {
		case !ok:
			t.Errorf("%s was accepted by the platform but isn't in state", name)
		case got.status != "" || got.state != "creating":
			t.Errorf("%s is in state as %q with state %q, want untainted and creating, so the next apply waits for it",
				name, got.status, got.state)
		}
	}
	if t.Failed() {
		t.Fatalf("state after the interrupt:\n%s", pulled)
	}

	if gone, ok := c.run("destroy", "-auto-approve"); !ok {
		t.Fatalf("the destroy after the interrupt failed:\n%s", gone)
	}
	if listed, ok := c.run("state", "list"); !ok || strings.TrimSpace(listed) != "" {
		t.Errorf("state isn't empty after the destroy:\n%s", listed)
	}
	for _, name := range names {
		if status, _, err := readFakeStore(clusterAPIPath(name)); err != nil || status != http.StatusNotFound {
			t.Errorf("%s is still on the platform after the destroy: %d %v", name, status, err)
		}
	}
}

// TestAccLifecycle_KilledCreateWithoutTokenCanBeImported checks recovery after
// the platform accepts a create but the run stops before saving state. Without
// a create token, the next run can import the cluster or adopt it by UID.
//
//  1. `terraform apply` is killed while it waits, and there's no state
//  2. `terraform destroy` finds nothing to destroy and leaves the cluster
//  3. `terraform plan` warns that applying replaces nothing, and gives the
//     `adopt_uid` line the apply's error gives, for when no other state
//     manages it
//  4. `terraform apply` fails with "already exists", names the interrupted
//     apply, and gives the line
//  5. an import restores the row and `terraform state rm` removes it
//  6. the line takes the same cluster over without a create, the next plan is
//     empty, and `terraform destroy` removes it
func TestAccLifecycle_KilledCreateWithoutTokenCanBeImported(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-killed-create"
	c := newCLIRun(t)
	config := slowObject(clusterType, name, createsSlowly, `create = "10m"`)
	c.write(config)
	t.Cleanup(func() { removeFromFake(t, name) })

	oneCreate := checkSingleCreate(t, c, projectAPIPath("/compute/clusters"))
	killAfterAcceptedCreate(t, c, name, os.Kill)
	checkFakeStateNow(t, name, "creating")
	uid := fakeUID(t, clusterAPIPath(name))

	out, ok := c.run("destroy", "-auto-approve")
	if !ok {
		t.Fatalf("the destroy with nothing in state failed:\n%s", out)
	}
	mustSay(t, "the destroy", out, "No objects need to be destroyed")
	checkFakeStateNow(t, name, "creating")
	out, ok = c.run("plan")
	if !ok {
		t.Fatalf("the plan over the killed run's cluster was refused:\n%s", out)
	}
	// The other configuration's case comes first: importing an object
	// another state manages leaves two states managing it.
	mustSay(t, "the plan", out, "1 to add, 0 to change, 0 to destroy", "If this state doesn't hold it",
		`the create fails with "already exists" and nothing is deleted. If another configuration or `+
			"workspace manages it, choose another `id` for this one. If none does, take it over with this line in the resource",
		adoptLine(uid))

	out, ok = c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the apply over the killed run's cluster passed:\n%s", out)
	}
	mustSay(t, "the apply", out, "already exists", "A killed process or lost CI runner may have stopped an apply before it saved state.",
		"take it over with this line in the resource", adoptLine(uid))
	requireNoManagedState(t, c)

	c.step("import the cluster", 0, "", "import", clusterType+".test", accRegion+"/"+accProject+"/"+name)
	if held := c.heldUID(clusterType + ".test"); held != uid {
		t.Errorf("the import recorded uid %q, want %q", held, uid)
	}
	c.must("state", "rm", clusterType+".test")
	c.write(strings.Replace(config, "  timeouts {", "  "+adoptLine(uid)+"\n  timeouts {", 1))
	c.step("follow the advice", 0, "1 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
	if held := c.heldUID(clusterType + ".test"); held != uid {
		t.Errorf("the takeover recorded uid %q, want %q", held, uid)
	}
	c.step("plan after the takeover", 0, "No changes.", "plan", "-detailed-exitcode")
	oneCreate()
	if out, ok := c.run("destroy", "-auto-approve"); !ok {
		t.Fatalf("the destroy after the takeover failed:\n%s", out)
	}
	status, _, err := readFake(clusterAPIPath(name))
	if err != nil {
		t.Fatal(err)
	}
	if status == http.StatusOK {
		checkFakeStateNow(t, name, "deleting")
	}
}

// TestAccLifecycle_TaintedImportIsDestroyedByItsUID imports a cluster created
// outside Terraform and taints it manually. Even without a create token,
// destroy removes the cluster if its UID matches the row. If a different
// cluster now has the same name, destroy removes only the row.
func TestAccLifecycle_TaintedImportIsDestroyedByItsUID(t *testing.T) {
	fakeOnly(t, "it makes a cluster out of band at a version only the fake seeds")
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-tainted-import"
	c := newCLIRun(t)
	object, addr := clusterAPIPath(name), clusterType+".test"
	t.Cleanup(func() { removeFromFake(t, name) })
	c.write(taintedObject(clusterType, name, "made elsewhere"))
	importTainted := func() {
		t.Helper()
		if err := postFake(projectAPIPath("/compute/clusters"), fmt.Sprintf(
			`{"id":%q,"clusterType":%q,"displayName":"made elsewhere"}`, name, clusterTypeV2)); err != nil {
			t.Fatal(err)
		}
		awaitFakeState(t, object, "active")
		c.must("import", addr, name)
		c.must("taint", addr)
	}

	importTainted()
	out, code := c.runCode("plan")
	if code != 0 {
		t.Fatalf("the plan of a tainted cluster without a token exited %d:\n%s", code, out)
	}
	mustSay(t, "the plan", out, taintedReplaced(t), "1 to add, 0 to change, 1 to destroy",
		"already exists",
		"carries no create token", "To keep a tainted row, verify its UID and run `terraform untaint <address>` before applying again.")
	c.leavesRemade(clusterType, object, nil)

	importTainted()
	c.deletesOnce(object)
	requireNoManagedState(t, c)
}

// cancelAndRemoveFromFake cancels the create of a cluster a failed test left
// on the fake, since the fake refuses to delete one mid-create, then deletes
// it.
func cancelAndRemoveFromFake(t *testing.T, name string) {
	t.Helper()
	cancelAndRemoveClusterFromFake(t, clusterAPIPath(name), "")
}

func cancelAndRemoveClusterFromFake(t *testing.T, path, expectedUID string) {
	t.Helper()
	cancelAndRemoveClusterFromFakeWith(t, currentAcceptanceAPI(), path, expectedUID)
}

func cancelAndRemoveClusterFromFakeWith(t *testing.T, api acceptanceAPI, path, expectedUID string) {
	t.Helper()
	status, body, err := api.read(path)
	if err != nil || status != http.StatusOK {
		return
	}
	var c struct {
		UID       string `json:"uid"`
		State     string `json:"state"`
		Operation struct {
			ExecutionID string `json:"executionId"`
		} `json:"operation"`
	}
	decodeErr := json.Unmarshal(body, &c)
	if expectedUID != "" && (decodeErr != nil || c.UID != expectedUID) {
		return
	}
	cancelled := decodeErr == nil && c.State == "creating" && c.Operation.ExecutionID != ""
	if cancelled {
		if err := postFakeWith(api, path+"/cancel", fmt.Sprintf(`{"executionId":%q}`, c.Operation.ExecutionID)); err != nil {
			t.Logf("cleanup of %s: %v", path, err)
		}
	}
	if !testwait.Retry(context.WithoutCancel(t.Context()), 200, 0, func(attempt int) (bool, time.Duration) {
		firstReadCoversImmediateDelete := !cancelled && attempt == 1
		checkUID := expectedUID != "" && !firstReadCoversImmediateDelete
		if checkUID {
			held, confirmed := seedUIDStillHeld(api, path, expectedUID)
			if !confirmed {
				return false, 20 * time.Millisecond
			}
			if !held {
				return true, 0
			}
		}
		status, body, err := api.call(http.MethodDelete, path)
		if status == http.StatusNotFound {
			return true, 0
		}
		if status >= 200 && status < 300 {
			awaitFakeGoneWith(t, api, path)
			return true, 0
		}
		if err != nil || status != http.StatusConflict {
			t.Logf("cleanup of %s: %d %s %v", path, status, body, err)
			return true, 0
		}
		// The fake advances cancellation on reads. DELETE alone can't settle it.
		// UID-bound cleanup reads at the start of the next attempt.
		if expectedUID == "" {
			if _, _, err := api.read(path); err != nil {
				t.Errorf("reading %s during cleanup: %v", path, err)
				return true, 0
			}
		}
		return false, 20 * time.Millisecond
	}) {
		t.Errorf("timed out deleting %s", path)
	}
}

func seedUIDStillHeld(api acceptanceAPI, path, uid string) (held, confirmed bool) {
	status, body, err := api.read(path)
	if err == nil && status == http.StatusNotFound {
		return false, true
	}
	var object platformAnswer
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &object) != nil || object.UID == "" {
		return false, false
	}
	return object.UID == uid, true
}

// removeFromFake deletes a cluster a test left on the fake, if it's there.
func removeFromFake(t *testing.T, name string) {
	t.Helper()
	if !realAPI {
		cancelAndRemoveFromFake(t, name)
		return
	}
	status, body, err := callFake(http.MethodDelete, clusterAPIPath(name))
	// A real cluster refuses a delete with a 409 while it's still being
	// created, and nothing else would remove it.
	if err == nil && status == http.StatusConflict {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()
		testwait.Retry(ctx, 36, 5*time.Second, func(_ int) (bool, time.Duration) {
			status, body, err = callFake(http.MethodDelete, clusterAPIPath(name))
			return err != nil || status != http.StatusConflict, 5 * time.Second
		})
	}
	if err != nil || (status >= 300 && status != http.StatusNotFound && status != http.StatusConflict) {
		t.Logf("cleanup of %s: %d %s %v", name, status, body, err)
	}
}
