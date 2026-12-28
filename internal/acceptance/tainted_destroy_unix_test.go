//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// derivedWithToken keeps tests that share the fake off each other's IDs.
func derivedWithToken(k taintedKind, token string) string {
	return strings.Replace(derivedConfig(k), derivedToken, token, 1)
}

// Before it plans the delete, a destroy plans the configuration to refresh
// state. A tainted row looks like a create in that plan, so a refusal meant
// for a create stops the destroy.
func TestAccTaintedDestroy_EveryResourceInBothNamingModes(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, c *cliRun, k taintedKind, config string) {
		t.Helper()
		c.write(config)
		c.must("apply", "-auto-approve")
		c.must("taint", k.address())
		c.must("destroy", "-auto-approve")
		if left := strings.TrimSpace(c.must("state", "list")); left != "" {
			t.Errorf("the destroy left %s in state", left)
		}
	}
	t.Run("explicit-id", func(t *testing.T) {
		t.Parallel()
		eachTaintedKind(t, "acc-de", nil, func(t *testing.T, c *cliRun, k taintedKind) {
			check(t, c, k, k.config)
			if k.path == "" {
				return
			}
			if status, _, err := readFake(k.path); err != nil || status != http.StatusNotFound {
				t.Errorf("the object is still there: %d %v", status, err)
			}
		})
	})
	t.Run("derived-id", func(t *testing.T) {
		t.Parallel()
		eachTaintedKind(t, "acc-dd", derivesID, func(t *testing.T, c *cliRun, k taintedKind) {
			check(t, c, k, derivedWithToken(k, "acc-dd"))
		})
	})
}

// The everyday way to a tainted row is a create that outlasts its timeout.
// A project's create has no wait to run out.
func TestAccTaintedDestroy_AfterADerivedCreateTimesOut(t *testing.T) {
	fakeOnly(t, "it holds the object in `creating` past its create timeout")
	t.Parallel()
	waits := func(k taintedKind) bool { return derivesID(k) && k.typ != projectType }
	eachTaintedKind(t, "acc-do", waits, func(t *testing.T, c *cliRun, k taintedKind) {
		collection := path.Dir(k.path)
		prefix := collection + "/tf-"
		recorder := newPipelineRecorder(t, endpoint)
		c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
		recorder.setResponseEdit(func(resp *http.Response) error {
			at := resp.Request.URL.Path
			created := resp.Request.Method == http.MethodPost && at == collection
			if resp.StatusCode/100 != 2 || !created && (resp.Request.Method != http.MethodGet || !strings.HasPrefix(at, prefix)) {
				return nil
			}
			return editPipelineResponseBody(resp, func(body map[string]any) { body["state"] = "creating" })
		})
		c.write(inLast(derivedWithToken(k, "acc-do"), "  timeouts { create = \"2s\" }\n"))
		out, ok := c.run("apply", "-auto-approve")
		if ok {
			t.Fatalf("the create didn't time out:\n%s", out)
		}
		if row := c.cliInstance(k.address()); row.Status != "tainted" {
			t.Fatalf("the row's status is %q, want tainted:\n%s", row.Status, out)
		}
		recorder.setResponseEdit(nil)
		c.must("destroy", "-auto-approve")
		for _, row := range recorder.snapshot() {
			if row.method == http.MethodDelete && strings.HasPrefix(row.path, prefix) && row.status/100 == 2 {
				return
			}
		}
		t.Errorf("the destroy sent no delete under %s", prefix)
	})
}

// oldTokenEnd is how a replacement under the old create token ends: its exit
// code, what it says, and the only writes it sends.
type oldTokenEnd struct {
	exit             int
	says             string
	deletes, creates int
}

// oldTokenReplacement returns the expected result for each resource type. The
// platform refuses to delete the network because a subnet still uses it and
// isn't part of the replacement.
func oldTokenReplacement(k taintedKind, createFirst bool) oldTokenEnd {
	switch {
	case createFirst:
		return oldTokenEnd{says: "The replacement adopted the same object"}
	case k.typ == networkType:
		return oldTokenEnd{exit: 1, says: "subnet", deletes: 1}
	}
	return oldTokenEnd{says: "1 added, 0 changed, 1 destroyed", deletes: 1, creates: 1}
}

// TestAccTaintedDestroy_ReplacementUnderTheOldToken checks that the row's UID
// identifies the tainted object to delete. Replacement creates a new object
// with the same derived ID, even with a saved plan. With create_before_destroy,
// the provider adopts the existing object instead. If deletion fails, the row
// still identifies the original object for a retry.
func TestAccTaintedDestroy_ReplacementUnderTheOldToken(t *testing.T) {
	fakeOnly(t, "it records every write the replacement sends")
	t.Parallel()
	const cbd = "  lifecycle { create_before_destroy = true }\n"
	for _, mode := range []struct {
		name, lifecycle string
		plan, apply     []string
	}{
		{name: "apply", apply: []string{"apply", "-auto-approve"}},
		{name: "norefresh", apply: []string{"apply", "-auto-approve", "-refresh=false"}},
		{name: "saved", plan: []string{"plan", "-out=r.tfplan"}, apply: []string{"apply", "r.tfplan"}},
		{name: "cbd", lifecycle: cbd, apply: []string{"apply", "-auto-approve"}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			token := "acc-dr-" + mode.name
			eachTaintedKind(t, token, derivesID, func(t *testing.T, c *cliRun, k taintedKind) {
				recorder := newPipelineRecorder(t, endpoint)
				c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
				config := derivedWithToken(k, token)
				if mode.lifecycle != "" {
					config = inLast(config, mode.lifecycle)
				}
				if k.typ == networkType {
					config += dependentSubnet(token)
				}
				c.write(config)
				c.must("apply", "-auto-approve")
				end := oldTokenReplacement(k, mode.lifecycle != "")
				id := c.cliInstance(k.address()).Attributes.ID
				object := path.Dir(k.path) + "/" + id
				replace := func(args ...string) {
					t.Helper()
					before, mark := fakeUID(t, object), recorder.mark()
					c.step("replace the tainted object", end.exit, end.says, args...)
					requireOnlyWrites(t, recorder, mark, object, end)
					row := c.cliInstance(k.address())
					if tainted := row.Status == "tainted"; tainted != (end.exit != 0) {
						t.Errorf("the row's status is %q after exit %d", row.Status, end.exit)
					}
					uid := fakeUID(t, object)
					if row.Attributes.ID != id || row.Attributes.UID != uid || (uid != before) != (end.creates == 1) {
						t.Errorf("state holds %v, the platform has uid %s, and it was %s before", row.Attributes, uid, before)
					}
				}
				c.must("taint", k.address())
				if mode.plan != nil {
					mustSay(t, "the plan", c.must(mode.plan...), "An object already exists at the derived ID", "change `create_token` instead")
				}
				replace(mode.apply...)

				mark := recorder.mark()
				c.must("apply", "-refresh-only", "-auto-approve")
				if end.exit != 0 {
					c.must("untaint", k.address())
				}
				c.step("plan after the replacement", 0, "No changes", "plan", "-detailed-exitcode")
				c.must("state", "rm", k.address())
				c.must("import", k.address(), path.Dir(k.importID)+"/"+id)
				c.must("plan")
				c.must("taint", k.address())
				requireOnlyWrites(t, recorder, mark, object, oldTokenEnd{})
				replace(mode.apply[0], "-auto-approve")
				c.must("destroy", "-auto-approve")
				awaitFakeGone(t, object)
			})
		})
	}
}

func dependentSubnet(name string) string {
	return fmt.Sprintf(`
resource %q "dependent" {
  id            = "%s-dependent"
  network       = %s.test.id
  address_pool  = "/v1/regions/%s/networking/address-pools/%s"
  prefix_length = 24
}
`, subnetType, name, networkType, accRegion, accAddressPool)
}

// requireOnlyWrites checks that the deletes and creates of one object are all
// that was sent since the mark.
func requireOnlyWrites(t *testing.T, recorder *pipelineRecorder, mark int, object string, want oldTokenEnd) {
	t.Helper()
	got := oldTokenEnd{exit: want.exit, says: want.says}
	for _, row := range recorder.snapshot()[mark:] {
		switch {
		case row.method == http.MethodGet || strings.HasSuffix(row.path, "/auth/token"):
		case row.method == http.MethodDelete && row.path == object:
			got.deletes++
		case row.method == http.MethodPost && row.path == path.Dir(object):
			got.creates++
		default:
			t.Errorf("the replacement also sent %s %s (HTTP %d)", row.method, row.path, row.status)
		}
	}
	if got != want {
		t.Errorf("the replacement sent %d deletes and %d creates, want %d and %d", got.deletes, got.creates, want.deletes, want.creates)
	}
}

// A plan saved for create-before-destroy reaches the create in a later run,
// which can't know that state holds the object. The create finds it on the
// platform by its token or derived ID and takes it over. Nothing is written.
func TestAccTaintedDestroy_SavedCreateBeforeDestroyKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it records the requests of the replacement")
	t.Parallel()
	eachTaintedKind(t, "acc-ds", derivesID, func(t *testing.T, c *cliRun, k taintedKind) {
		recorder := newPipelineRecorder(t, endpoint)
		c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
		c.write(inLast(derivedWithToken(k, "acc-ds"), "  lifecycle { create_before_destroy = true }\n"))
		c.must("apply", "-auto-approve")
		before := c.cliInstance(k.address()).Attributes
		object := path.Dir(k.path) + "/" + before.ID
		c.must("taint", k.address())
		mustSay(t, "the plan", c.must("plan", "-out=r.tfplan"), "An object already exists at the derived ID", "change `create_token` instead")
		mark := recorder.mark()
		c.step("apply the saved plan", 0, "The replacement adopted the same object", "apply", "r.tfplan")
		requireOnlyWrites(t, recorder, mark, object, oldTokenEnd{})
		row := c.cliInstance(k.address())
		if row.Status == "tainted" || row.Attributes.UID != before.UID || fakeUID(t, object) != before.UID {
			t.Errorf("state holds a row %q with UID %q, want %q", row.Status, row.Attributes.UID, before.UID)
		}
		c.step("plan after the takeover", 0, "No changes", "plan", "-detailed-exitcode")
		c.must("destroy", "-auto-approve")
		awaitFakeGone(t, object)
	})
}

// A tainted row explains one create of its ID, so a second address with the
// same token is still refused.
func TestAccTaintedDestroy_SecondAddressIsStillRefused(t *testing.T) {
	fakeOnly(t, "it reuses a token held in state against the fake")
	t.Parallel()
	for _, extra := range []string{"", "  depends_on = [" + networkType + ".a]\n"} {
		for _, tainted := range []bool{true, false} {
			name := fmt.Sprintf("ordered=%t/tainted=%t", extra != "", tainted)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				first := heldNetwork("a", "", "acc-second-"+name, "")
				c.write(first)
				c.destroyOnCleanup()
				c.must("apply", "-auto-approve")
				if tainted {
					c.must("taint", networkType+".a")
				}
				c.write(first + heldNetwork("b", "", "acc-second-"+name, extra))
				out, code := c.runCode("plan", "-out=second.tfplan", "-no-color")
				if code != 1 || !strings.Contains(out, "Duplicate create token") && !strings.Contains(out, "Two addresses use the same ID") {
					t.Errorf("the second address exited %d, want a refusal:\n%s", code, out)
				}
				mustSay(t, "the refusal", out, "terraform destroy -refresh=false")
				if list := strings.Fields(c.must("state", "list")); len(list) != 1 {
					t.Errorf("state holds %v, want one address for the one network", list)
				}
				c.must("apply", "-refresh-only", "-auto-approve")
				if tainted {
					c.must("untaint", networkType+".a")
				}
				c.must("destroy", "-auto-approve", "-refresh=false")
				c.write(first)
			})
		}
	}
}
