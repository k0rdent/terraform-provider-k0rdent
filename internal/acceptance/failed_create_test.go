package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const activeClusterPostcondition = `
  lifecycle {
    postcondition {
      condition     = self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
`

func TestAccFailedCreateReplacesTheRecordedUID(t *testing.T) { //nolint:paralleltest // Counts every cluster create the fake serves.
	const collection = "/v1/regions/us-texas-1/projects/demo/compute/clusters"
	addr := clusterType + ".test"
	for _, keep := range []bool{false, true} {
		for _, token := range []bool{false, true} {
			name := fmt.Sprintf("acc-create-failed-%t-%t", keep, token)
			t.Run(name, func(t *testing.T) {
				c := newCLIRun(t)
				path := clusterAPIPath(name)
				t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
				settings := ""
				if token {
					settings += "  create_token = \"failed-create-durable-token\"\n"
				}
				if keep {
					settings += "  on_create_timeout = \"keep\"\n" + activeClusterPostcondition
				}
				c.write(importedFailed(name, createFails, settings))
				creates := &requestCounter{method: http.MethodPost, path: collection}
				creates.start(t)()
				deletes := &requestCounter{method: http.MethodDelete, path: path}
				deletes.start(t)()

				out, code := c.runCode("apply", "-auto-approve")
				if code != 1 {
					t.Fatalf("failed create exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "failed create", out, "RESERVATION_FAILED", "no hosts could be reserved")
				if keep {
					mustSay(t, "kept create", out, "Warning: The platform failed the cluster create", "Error: Resource postcondition failed")
					if strings.Contains(out, "Error: The cluster did not become active") {
						t.Errorf("kept create returned a provider error:\n%s", out)
					}
				} else {
					mustSay(t, "tainted create", out, "Error: The cluster did not become active", "The next apply plans to replace it")
				}
				if strings.Contains(out, "terraform untaint") || strings.Contains(out, "terraform import") {
					t.Errorf("failed create advised manual recovery:\n%s", out)
				}
				uid := fakeUID(t, path)
				got := c.cliInstance(addr)
				if got.Attributes.UID != uid || got.Attributes.State != "failed" || (got.Status == "tainted") == keep || c.heldUID(addr) != uid {
					t.Fatalf("state after create = %+v, want failed UID %s and taint=%t", got, uid, !keep)
				}

				c.write(importedFailed(name, name, settings))
				out, code = c.runCode("plan", "-out=retry.tfplan", "-detailed-exitcode")
				if code != 2 {
					t.Fatalf("retry plan exited %d, want 2:\n%s", code, out)
				}
				mustSay(t, "retry plan", out, "1 to add, 0 to change, 1 to destroy", uid)
				if keep {
					mustSay(t, "retry plan", out, "after its create failed", "deletes UID "+uid, "RESERVATION_FAILED")
				} else {
					mustSay(t, "retry plan", out, taintedReplaced(t))
				}
				if out, ok := c.run("apply", "retry.tfplan"); !ok {
					t.Fatalf("saved replacement failed:\n%s", out)
				}
				if err := deletes.once()(nil); err != nil {
					t.Fatal(err)
				}
				if n, err := fakeServed(creates.method, creates.path); err != nil || n-creates.before != 2 {
					t.Fatalf("fake received %d creates, want 2: %v", n-creates.before, err)
				}
				newUID := fakeUID(t, path)
				if got := c.cliInstance(addr); newUID == uid || got.Attributes.UID != newUID || got.Attributes.State != "active" {
					t.Fatalf("state after replacement = %+v, want new active UID (old %s, current %s)", got, uid, newUID)
				}
				if out, ok := c.run("destroy", "-auto-approve"); !ok {
					t.Fatalf("destroy failed:\n%s", out)
				}
				if err := checkGoneAt(path)(nil); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestAccKeptFailedCreateCanStayOrRecover(t *testing.T) {
	t.Parallel()
	for _, marker := range []string{createFails, watchdogFails} {
		t.Run(marker, func(t *testing.T) {
			t.Parallel()
			name := "acc-left-" + marker
			c := newCLIRun(t)
			path := clusterAPIPath(name)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			settings := "  on_create_timeout = \"keep\"\n"
			if marker == createFails {
				settings += "  on_failed = \"keep\"\n"
			} else {
				c.addEnv(provider.EnvVar("POLL_INTERVAL"), "500ms")
			}
			c.write(importedFailed(name, marker, settings))
			out, ok := c.run("apply", "-auto-approve")
			if !ok {
				t.Fatalf("kept create without a postcondition failed:\n%s", out)
			}
			mustSay(t, "kept create", out, "Warning: The platform failed the cluster create")
			if marker == watchdogFails {
				awaitFakeState(t, path, "active")
			}
			out, code := c.runCode("plan", "-detailed-exitcode")
			if code != 0 {
				t.Fatalf("plan exited %d, want no change:\n%s", code, out)
			}
			mustSay(t, "plan", out, "No changes")
		})
	}
}

func TestAccFailedClusterAdoptsFromEmptyState(t *testing.T) { //nolint:paralleltest // Counts every cluster create the fake serves.
	const name, token = "acc-adopt-failed-empty", "failed-empty-token"
	const collection = "/v1/regions/us-texas-1/projects/demo/compute/clusters"
	c := newCLIRun(t)
	path := clusterAPIPath(name)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	if err := postFake(collection, fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"gpu-workers","nodeCount":2}],"tags":{%q:%q}}`,
		name, clusterTypeRef, createFails, createTokenKey, token)); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "failed")
	uid := fakeUID(t, path)
	requireNoManagedState(t, c)
	c.write(importedFailed(name, createFails, fmt.Sprintf("  on_create_timeout = \"keep\"\n  adopt_only = true\n  create_token = %q\n", token)))
	deletes := &requestCounter{method: http.MethodDelete, path: path}
	deletes.start(t)()
	creates := &requestCounter{method: http.MethodPost, path: collection}
	creates.start(t)()
	waits := &requestCounter{method: http.MethodGet, path: path + "/runtime/events"}
	waits.start(t)()
	noWrites := clusterWrites(t, path)
	if out, ok := c.run("plan", "-out=adopt.tfplan"); !ok {
		t.Fatalf("adopt plan failed:\n%s", out)
	} else {
		mustSay(t, "adopt plan", out, "applying adopts it", "sends no create request")
	}
	if out, ok := c.run("apply", "adopt.tfplan"); !ok {
		t.Fatalf("saved adopt apply failed:\n%s", out)
	} else {
		mustSay(t, "adopt apply", out, "No create request was sent")
	}
	noWrites("adopt plan and apply")
	requireCreateCount(t, creates, 0)
	if n, err := fakeServed(waits.method, waits.path); err != nil || n != waits.before {
		t.Errorf("adopt polled cluster runtime events %d times: %v", n-waits.before, err)
	}
	if got := c.cliInstance(clusterType + ".test"); got.Attributes.UID != uid || got.Attributes.State != "failed" || got.Status == "tainted" {
		t.Fatalf("adopt state = %+v, want failed and untainted UID %s", got, uid)
	}
	if out, ok := c.run("destroy", "-auto-approve"); !ok {
		t.Fatalf("destroy failed:\n%s", out)
	}
	if err := deletes.once()(nil); err != nil {
		t.Fatal(err)
	}
	if err := checkGoneAt(path)(nil); err != nil {
		t.Fatal(err)
	}
}
