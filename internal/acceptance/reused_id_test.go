package acceptance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// The row is for one UID. A plan that finds another cluster under the id drops
// it and offers to take the other one over by its UID. A destroy that skips the
// refresh still has the row, and sends nothing to the other cluster. The models'
// mapping has the test under this name.
func TestAccCluster_PlanKeepsTheOriginalUIDUnderAReusedID(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	fakeOnly(t, countsServed)
	const name = "acc-reused-id-plan"
	c := newCLIRun(t)
	c.write(importedFailed(name, "acceptance", ""))
	c.must("apply", "-auto-approve")
	path := clusterAPIPath(name)
	original := fakeUID(t, path)
	replacement := replaceSeededCluster(t, name, "")
	unchanged := clusterWrites(t, path)
	creates := countRequests(t, http.MethodPost, clusterCollection)
	another := fmt.Sprintf("The cluster %q is another cluster now", name)
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Fatalf("plan exited %d, want 2 for a create:\n%s", code, out)
	}
	mustSay(t, "plain plan", out, "1 to add, 0 to change, 0 to destroy", another, original, replacement,
		"The old row was dropped from state", fmt.Sprintf("adopt_uid = %q", replacement))
	out = c.must("destroy", "-auto-approve", "-refresh=false")
	mustSay(t, "plain destroy", out, "Warning: "+another, original, replacement, "sent nothing to it")
	requireNoManagedState(t, c)
	unchanged("plan and destroy")
	creates(0)
	if got := fakeUID(t, path); got != replacement {
		t.Fatalf("replacement UID = %q, want %q", got, replacement)
	}
}

// A create that stops waiting leaves its row tainted, and the platform can
// still finish the cluster. If that cluster is then deleted outside Terraform
// and another tool makes one under the same id, the row must not take the new
// one for its own: a destroy would delete it. The row has the uid the
// create's answer named, so through the real CLI:
//
//  1. `terraform apply` with a 1s create timeout fails, tainted, with the uid
//     recorded
//  2. the platform finishes it, it's deleted outside Terraform, and another
//     tool makes a cluster under the id, which gets a new uid and settles
//     `active`
//  3. plan drops the tainted row and warns about both UIDs
//  4. destroy removes only the row, with a refresh and without one. An apply
//     refuses the create. None of them writes to the platform.
//  5. the other tool's cluster is still there
func TestAccCluster_DestroyLeavesAClusterMadeUnderAReusedID(t *testing.T) { //nolint:paralleltest // it counts every create the fake serves
	fakeOnly(t, countsServed)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, first := range []string{"destroy", "unread", "apply"} {
		t.Run(first, func(t *testing.T) {
			name := "acc-reused-id-" + first
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			addr := clusterType + ".test"
			c.write(slowObject(clusterType, name, createsSlowly, `create = "1s"`))
			out, ok := c.run("apply", "-auto-approve")
			if ok {
				t.Fatalf("the create didn't time out:\n%s", out)
			}
			mustSay(t, "the apply", out, "is still being created")
			ours := c.heldUID(addr)
			if ours == "" {
				t.Fatal("the tainted row holds no uid")
			}

			awaitFakeState(t, path, "active")
			if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
				t.Fatalf("deleting it outside Terraform: %d %s %v", status, body, err)
			}
			awaitFakeGone(t, path)
			if err := postFake("/v1/regions/"+accRegion+"/projects/"+accProject+"/compute/clusters", fmt.Sprintf(
				`{"id": %q, "clusterType": %q, "displayName": "another tool's", "nodePools": [{"id": "`+accWorkerPool+`", "nodeCount": 2}]}`,
				name, clusterTypeRef)); err != nil {
				t.Fatalf("another tool's create: %v", err)
			}
			// The fake finishes a teardown only as it's read, so the cleanup reads
			// it until it's gone, or a later test meets it.
			t.Cleanup(func() {
				status, body, err := callFake(http.MethodDelete, path)
				if err != nil || (status >= 300 && status != http.StatusNotFound) {
					t.Errorf("cleanup delete of the other tool's cluster: %d %s %v", status, body, err)
					return
				}
				awaitFakeGone(t, path)
			})
			awaitFakeState(t, path, "active")
			theirs := fakeUID(t, path)
			if theirs == ours {
				t.Fatalf("the cluster made under the reused id has the deleted one's uid %s", ours)
			}
			another := fmt.Sprintf("The cluster %q is another cluster now", name)

			deletes := &requestCounter{method: http.MethodDelete, path: path}
			deletes.start(t)()
			cancels := &requestCounter{method: http.MethodPost, path: path + "/cancel"}
			cancels.start(t)()
			creates := &requestCounter{method: http.MethodPost, path: "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters"}
			creates.start(t)()
			sentNothing := func(step string) {
				t.Helper()
				for _, sent := range []*requestCounter{deletes, cancels, creates} {
					if n, err := fakeServed(sent.method, sent.path); err != nil || n != sent.before {
						t.Errorf("%s sent %d %s %s: %v", step, n-sent.before, sent.method, sent.path, err)
					}
				}
			}

			holds := fmt.Sprintf("Another cluster has the name %q", name)
			out, ok = c.run("plan")
			if !ok {
				t.Errorf("the plan was refused:\n%s", out)
			}
			mustSay(t, "the plan", out, another, ours, theirs, holds, "`terraform destroy` has nothing to delete",
				"`terraform apply` is refused when it plans again, and sends nothing", "1 to add, 0 to change, 0 to destroy", "The old row was dropped from state")
			sentNothing("the plan")

			if first == "apply" {
				out, ok = c.run("apply", "-auto-approve")
				if ok {
					t.Fatalf("the apply passed:\n%s", out)
				}
				mustSay(t, "the apply", out, holds, another, ours, theirs, "Error: A cluster named", "already exists")
				sentNothing("the apply")
				requireNoManagedState(t, c)
			}
			destroy := []string{"destroy", "-auto-approve"}
			if first == "unread" {
				destroy = append(destroy, "-refresh=false")
			}
			out, ok = c.run(destroy...)
			if !ok {
				t.Fatalf("the destroy failed:\n%s", out)
			}
			if first == "unread" {
				mustSay(t, "the destroy", out, "Warning: "+another, ours, theirs, "sent nothing to it", "1 destroyed")
			} else {
				// Terraform doesn't show what the refresh warned about.
				mustSay(t, "the destroy after a refresh", out, "0 destroyed")
			}
			// Without a refresh the plan knows only the row, which is still creating.
			if first != "unread" && strings.Contains(out, "will cancel the operation") {
				t.Errorf("destroy warned about cancelling the old cluster's operation:\n%s", out)
			}
			sentNothing("the destroy")
			if listed, ok := c.run("state", "list"); !ok || strings.TrimSpace(listed) != "" {
				t.Errorf("state isn't empty after the destroy:\n%s", listed)
			}

			status, body, err := readFake(path)
			if err != nil || status != http.StatusOK {
				t.Fatalf("the other tool's cluster is gone: %d %v", status, err)
			}
			var got struct {
				UID         string `json:"uid"`
				State       string `json:"state"`
				DisplayName string `json:"displayName"`
			}
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if got.UID != theirs || got.State != "active" || got.DisplayName != "another tool's" {
				t.Errorf("the other tool's cluster reads %+v after the destroys, want it untouched", got)
			}
		})
	}
}

// heldUID is the uid the provider keeps for addr in this run's state, "" for
// none.
func (c *cliRun) heldUID(addr string) string {
	c.t.Helper()
	var uid string
	if held, ok := c.privateState(addr)["uid"]; ok {
		if err := json.Unmarshal(held, &uid); err != nil {
			c.t.Fatalf("reading %s's uid %s: %v", addr, held, err)
		}
	}
	return uid
}

func (c *cliRun) privateState(addr string) map[string][]byte {
	c.t.Helper()
	cmd := c.command("state", "pull")
	out, err := cmd.Output()
	if err != nil {
		c.t.Fatalf("terraform state pull: %v", err)
	}
	var st struct {
		Resources []struct {
			Type, Name string
			Instances  []struct {
				Private string `json:"private"`
			}
		}
	}
	if err := json.Unmarshal(out, &st); err != nil {
		c.t.Fatal(err)
	}
	for _, r := range st.Resources {
		if r.Type+"."+r.Name != addr || len(r.Instances) == 0 {
			continue
		}
		if r.Instances[0].Private == "" {
			return nil
		}
		// Terraform keeps the provider's private state base64 encoded, and
		// the framework keeps each key's JSON value base64 encoded in it.
		raw, err := base64.StdEncoding.DecodeString(r.Instances[0].Private)
		if err != nil {
			c.t.Fatalf("decoding %s's private state: %v", addr, err)
		}
		var private map[string][]byte
		if err := json.Unmarshal(raw, &private); err != nil {
			c.t.Fatalf("reading %s's private state %s: %v", addr, raw, err)
		}
		return private
	}
	c.t.Fatalf("no %s in state:\n%s", addr, out)
	return nil
}

// fakeUID reads an object's uid from the fake, past the provider.
func fakeUID(t *testing.T, path string) string {
	t.Helper()
	status, body, err := readFake(path)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %v", path, status, err)
	}
	var got struct {
		UID string `json:"uid"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.UID == "" {
		t.Fatalf("%s names no uid: %s %v", path, body, err)
	}
	return got.UID
}

// awaitFakeGone reads path from the fake until it answers 404. Each read is
// one step of the fake's teardown.
func awaitFakeGone(t *testing.T, path string) {
	t.Helper()
	awaitFakeGoneWith(t, currentAcceptanceAPI(), path)
}

func awaitFakeGoneWith(t *testing.T, api acceptanceAPI, path string) {
	t.Helper()
	if !testwait.Retry(context.WithoutCancel(t.Context()), 200, 0, func(_ int) (bool, time.Duration) {
		status, _, err := api.read(path)
		if err != nil {
			t.Fatal(err)
		}
		return status == http.StatusNotFound, 20 * time.Millisecond
	}) {
		t.Fatalf("%s is still there", path)
	}
}
