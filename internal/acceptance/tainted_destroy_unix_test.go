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

// Applying the replacement of a tainted object under its old token stops
// before any write, in either order and with a plan saved earlier. The row
// survives it, so every way on from there still works.
func TestAccTaintedDestroy_RefusedReplacementChangesNothing(t *testing.T) {
	fakeOnly(t, "it records every write the refused replacement sends")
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
				before := c.cliInstance(k.address()).Attributes.UID
				c.must("taint", k.address())

				mark := recorder.mark()
				if mode.plan != nil {
					mustSay(t, "the plan", c.must(mode.plan...), "Change `create_token`", "terraform untaint <address>")
				}
				out, code := c.runCode(mode.apply...)
				if code != 1 {
					t.Fatalf("the replacement under the old token exited %d, want 1:\n%s", code, out)
				}
				requireNoWrites(t, recorder, mark)

				c.must("apply", "-refresh-only", "-auto-approve")
				c.must("untaint", k.address())
				c.must("plan", "-detailed-exitcode")
				if got := c.cliInstance(k.address()).Attributes.UID; got != before {
					t.Errorf("state holds UID %q after the refusal, want %q", got, before)
				}
				requireNoWrites(t, recorder, mark)
				id := c.cliInstance(k.address()).Attributes.ID
				c.must("state", "rm", k.address())
				c.must("import", k.address(), path.Dir(k.importID)+"/"+id)
				c.must("plan")
				c.must("taint", k.address())
				if out, code := c.runCode(mode.apply[0], "-auto-approve"); code != 1 {
					t.Fatalf("the second replacement exited %d, want 1:\n%s", code, out)
				}
				c.must("destroy", "-auto-approve")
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

func requireNoWrites(t *testing.T, recorder *pipelineRecorder, mark int) {
	t.Helper()
	for _, row := range recorder.snapshot()[mark:] {
		if row.method != http.MethodGet && !strings.HasSuffix(row.path, "/auth/token") {
			t.Errorf("the refused replacement sent %s %s (HTTP %d)", row.method, row.path, row.status)
		}
	}
}

// A plan saved for create-before-destroy reaches the create in a later run,
// which can't know that state holds the object. The create finds it on the
// platform, and either takes it over or asks for an import. Neither deletes it.
func TestAccTaintedDestroy_SavedCreateBeforeDestroyKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it records the requests of the replacement")
	t.Parallel()
	eachTaintedKind(t, "acc-ds", derivesID, func(t *testing.T, c *cliRun, k taintedKind) {
		recorder := newPipelineRecorder(t, endpoint)
		c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
		c.write(inLast(derivedWithToken(k, "acc-ds"), "  lifecycle { create_before_destroy = true }\n"))
		c.must("apply", "-auto-approve")
		before := c.cliInstance(k.address()).Attributes.UID
		c.must("taint", k.address())
		mustSay(t, "the plan", c.must("plan", "-out=r.tfplan"), "Change `create_token`")
		mark := recorder.mark()
		out, code := c.runCode("apply", "r.tfplan")
		if onlyKinds(networkType, securityGroupType)(k) {
			mustSay(t, "the claim", out, "The replacement adopted the same object")
			if code != 0 {
				t.Errorf("the replacement exited %d, want 0", code)
			}
		} else {
			mustSay(t, "the refusal", out, "already exists", "terraform import <address>")
			if code != 1 {
				t.Errorf("the replacement exited %d, want 1", code)
			}
		}
		for _, row := range recorder.snapshot()[mark:] {
			if row.method == http.MethodDelete {
				t.Errorf("the replacement sent DELETE %s", row.path)
			}
		}
		if got := c.cliInstance(k.address()).Attributes.UID; got != before {
			t.Errorf("state holds UID %q, want %q", got, before)
		}
		c.must("destroy", "-auto-approve")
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
				if code == 0 {
					// Terraform planned the second address before it read the first.
					mustSay(t, "the plan", out, "The create token is already used by an object in state")
					out, code = c.runCode("apply", "-auto-approve", "-no-color")
				}
				if code != 1 || !strings.Contains(out, "Duplicate create token") && !strings.Contains(out, "already held in state") {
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
