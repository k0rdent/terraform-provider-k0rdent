//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// adoptingKind is a resource whose create token lets a create adopt an object
// that already has the configured ID.
type adoptingKind struct{ name, resource, collection, fields string }

func adoptingKinds() []adoptingKind {
	scope := generatedProjectPath + accProject
	return []adoptingKind{
		{"network", networkType, scope + "/networking/networks", generatedNetworkFabric + "  allow_replace = true\n"},
		{"security-group", securityGroupType, scope + "/networking/security-groups", ""},
		// A claim needs every pool and its live count.
		{"cluster", clusterType, clusterCollection, fmt.Sprintf("  cluster_type = %q\n  allow_replace = true\n"+
			"  node_pool = {\n    \"control-plane\" = { node_count = 1 }\n    %q = { node_count = 2 }\n  }\n", clusterTypeRef, accWorkerPool)},
	}
}

func (k adoptingKind) block(label, id, extra string) string {
	return fmt.Sprintf("resource %q %q {\n  id = %q\n  create_token = \"token-%s\"\n%s%s}\n", k.resource, label, id, id, extra, k.fields)
}

// object is the platform's answer for the ID, or "" once it's gone.
func (k adoptingKind) object(t *testing.T, id string) string {
	t.Helper()
	status, body, err := readFake(k.collection + "/" + id)
	if err != nil || status != http.StatusOK && status != http.StatusNotFound {
		t.Fatalf("reading %s: %d %v", id, status, err)
	}
	if status == http.StatusNotFound {
		return ""
	}
	var got struct {
		UID  string         `json:"uid"`
		Tags map[string]any `json:"tags"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.UID == "" {
		t.Fatalf("%s names no UID: %s %v", id, body, err)
	}
	return fmt.Sprint(got.UID, got.Tags)
}

func (k adoptingKind) addresses(c *cliRun) (held []string) {
	c.t.Helper()
	for _, address := range strings.Fields(c.must("state", "list")) {
		if strings.HasPrefix(address, k.resource+".") {
			held = append(held, address)
		}
	}
	return held
}

func eachAdoptingKind(t *testing.T, check func(*testing.T, adoptingKind)) {
	t.Helper()
	for _, k := range adoptingKinds() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			check(t, k)
		})
	}
}

// requireOneObject checks that one address holds the object and nothing is
// left to do.
func requireOneObject(t *testing.T, c *cliRun, k adoptingKind, id string) {
	t.Helper()
	if list := k.addresses(c); len(list) != 1 {
		t.Errorf("state holds %v, want one address", list)
	}
	if k.object(t, id) == "" {
		t.Errorf("%s was deleted", id)
	}
	c.must("plan", "-detailed-exitcode")
}

// An earlier apply holds the object at address a. A second address with the
// same ID and token mustn't adopt it, because removing that address would
// then delete the object a still configures.
func TestAccExplicitCreate_RefusesAnIDHeldAtAnotherAddress(t *testing.T) {
	fakeOnly(t, "it reuses an ID held in state against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, mode := range []string{"apply", "saved-plan", "no-refresh", "alias", "unknown-id"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				c.destroyOnCleanup()
				id := "acc-held-id-" + k.name + "-" + mode
				first := k.block("a", id, "")
				writeAliased(c, first)
				c.must("apply", "-auto-approve")
				before := k.object(t, id)

				second, destroy := k.block("b", id, ""), []string{"destroy", "-auto-approve", "-refresh=false"}
				args := []string{"apply", "-auto-approve"}
				switch mode {
				case "saved-plan":
					args = []string{"plan", "-out=held.tfplan"}
				case "no-refresh":
					args = append(args, "-refresh=false")
				case "alias":
					// Another provider process, so only the apply can refuse.
					second = k.block("b", id, "  provider = "+provider.ProviderTypeName+".b\n")
					destroy = destroy[:2]
				case "unknown-id":
					second = strings.Replace(second, fmt.Sprintf("%q", id), "terraform_data.id.output", 1) +
						fmt.Sprintf("resource \"terraform_data\" \"id\" {\n  input = %q\n}\n", id)
				}
				writeAliased(c, first, second)
				out, code := c.runCode(args...)
				if code != 1 {
					t.Errorf("the second address exited %d, want a refusal:\n%s", code, out)
				}
				mustSay(t, "the refusal", out, "Two addresses use the same ID", fmt.Sprintf("%q", id), "another address in this state", "Give each address its own `id`")
				if list := k.addresses(c); len(list) != 1 {
					t.Errorf("state holds %v, want address a alone", list)
				}
				if after := k.object(t, id); after != before {
					t.Errorf("the refused create changed the object from %s to %s", before, after)
				}

				writeAliased(c, first)
				c.must("apply", "-auto-approve")
				requireOneObject(t, c, k, id)
				writeAliased(c, first, second)
				c.must(destroy...)
				if left := k.object(t, id); left != "" {
					t.Errorf("destroy left %s", left)
				}
				writeAliased(c)
			})
		}
	})
}

// One apply creates both addresses, so neither is in state when it starts.
func TestAccExplicitCreate_RefusesOneIDAtTwoNewAddresses(t *testing.T) {
	fakeOnly(t, "it creates two addresses with one ID against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, alias := range []bool{false, true} {
			t.Run(fmt.Sprintf("alias=%t", alias), func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				c.destroyOnCleanup()
				id := fmt.Sprintf("acc-pair-id-%s-%t", k.name, alias)
				extra := ""
				if alias {
					extra = "  provider = " + provider.ProviderTypeName + ".b\n"
				}
				writeAliased(c, k.block("a", id, ""), k.block("b", id, extra))
				out, code := c.runCode("apply", "-auto-approve")
				if code != 1 {
					t.Errorf("creating both exited %d, want a refusal:\n%s", code, out)
				}
				mustSay(t, "the refusal", out, "Two addresses use the same ID", fmt.Sprintf("%q", id))
				if !alias {
					if got := k.object(t, id); got != "" {
						t.Errorf("the refused plan created %s", got)
					}
					writeAliased(c)
					return
				}
				list := strings.Fields(c.must("state", "list"))
				if len(list) != 1 {
					t.Fatalf("state holds %v, want one address", list)
				}
				// Keep the address that made the object and drop the other.
				keep := map[string]string{"a": "", "b": extra}
				label := strings.TrimPrefix(path.Ext(list[0]), ".")
				writeAliased(c, k.block(label, id, keep[label]))
				c.must("apply", "-auto-approve")
				requireOneObject(t, c, k, id)
			})
		}
	})
}

// Terraform doesn't order a rename's delete and its create, so each runs a
// few times.
func TestAccExplicitCreate_AllowsARename(t *testing.T) {
	fakeOnly(t, "it renames addresses against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, mode := range []string{"apply", "saved-plan", "alias"} {
			for i := range 4 {
				t.Run(fmt.Sprintf("%s/%d", mode, i), func(t *testing.T) {
					t.Parallel()
					c := newCLIRun(t)
					c.destroyOnCleanup()
					id := fmt.Sprintf("acc-rename-id-%s-%s-%d", k.name, mode, i)
					writeAliased(c, k.block("a", id, ""))
					c.must("apply", "-auto-approve")
					extra, args := "", []string{"apply", "-auto-approve"}
					if mode == "alias" {
						extra = "  provider = " + provider.ProviderTypeName + ".b\n"
					}
					writeAliased(c, k.block("b", id, extra))
					if mode == "saved-plan" {
						c.must("plan", "-out=rename.tfplan")
						args = []string{"apply", "rename.tfplan"}
					}
					// The new address can find the object while the old one's delete
					// is under way, and then refuses the claim. The next apply creates it.
					if out, ok := c.run(args...); !ok {
						if strings.Contains(out, "Two addresses use the same ID") {
							t.Fatalf("the rename was refused as a second address:\n%s", out)
						}
						c.must("apply", "-auto-approve")
					}
					requireOneObject(t, c, k, id)
				})
			}
		}
	})
}

// One address leaves out the ID its token derives and the other sets it.
func TestAccExplicitCreate_RefusesAnIDItsTokenDerives(t *testing.T) {
	fakeOnly(t, "it reuses a derived ID against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		if k.name == "cluster" {
			return // A cluster's ID is always configured.
		}
		c := newCLIRun(t)
		c.destroyOnCleanup()
		body := func(label, id string) string {
			return fmt.Sprintf("resource %q %q {\n%s  create_token = \"held-derived-%s\"\n%s}\n", k.resource, label, id, k.name, k.fields)
		}
		a, b := body("a", ""), body("b", fmt.Sprintf("  id = %s.a.id\n", k.resource))
		writeAliased(c, a, b)
		out, code := c.runCode("apply", "-auto-approve")
		if held := k.addresses(c); code != 1 || len(held) != 1 {
			t.Fatalf("one object at two addresses exited %d, state %v:\n%s", code, held, out)
		}
		mustSay(t, "apply", out, "Duplicate create token")
		writeAliased(c, a)
		c.must("apply", "-auto-approve")
		c.must("plan", "-detailed-exitcode")
		t.Run("created again", func(t *testing.T) { derivedIDIsFreeAfterDestroy(t, k) })
	})
}

// One CLI process creates, destroys and creates again an ID its token derives.
func derivedIDIsFreeAfterDestroy(t *testing.T, k adoptingKind) {
	c := newCLIRun(t)
	token, kind := "held-again-"+k.name, sdk.KindNetwork
	if k.name == "security-group" {
		kind = sdk.KindSecurityGroup
	}
	id := sdk.DeriveCreateID(accProject, accRegion, kind, token)
	t.Cleanup(func() { removeGeneratedCreateFixture(t, k.collection+"/"+id) })
	c.write(formatHCL(fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  create_token = %q\n%s}\n", k.resource, id, token, k.fields)))
	for _, name := range []string{"first", "second"} {
		writeFile(t, filepath.Join(c.dir, name+".tftest.hcl"), fmt.Sprintf("run %q {\n  command = apply\n}\n", name))
	}
	if out, ok := c.run("test", "-no-color"); !ok {
		t.Errorf("the second create of the ID was refused:\n%s", out)
	}
}

// The first element leaves a counted list, so index 0 takes the ID that
// index 1 gives up, in either order. A reversed list swaps the two.
func TestAccExplicitCreate_AllowsShiftedLists(t *testing.T) {
	fakeOnly(t, "it shifts counted lists against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, change := range []string{"shift", "swap"} {
			for _, before := range []bool{false, true} {
				for i := range 4 {
					t.Run(fmt.Sprintf("%s/cbd=%t/%d", change, before, i), func(t *testing.T) {
						t.Parallel()
						c := newCLIRun(t)
						c.destroyOnCleanup()
						x := fmt.Sprintf("acc-%s-id-%s-%t-%d-x", change, k.name, before, i)
						y := strings.TrimSuffix(x, "x") + "y"
						body := func(ids ...string) string {
							return fmt.Sprintf("locals {\n  ids = [%s]\n}\nresource %q \"test\" {\n  count = length(local.ids)\n  id = local.ids[count.index]\n"+
								"  create_token = \"token-${local.ids[count.index]}\"\n%s  lifecycle {\n    create_before_destroy = %t\n  }\n}\n",
								`"`+strings.Join(ids, `", "`)+`"`, k.resource, k.fields, before)
						}
						writeAliased(c, body(x, y))
						c.must("apply", "-auto-approve")
						want := 2
						if change == "swap" {
							writeAliased(c, body(y, x))
						} else {
							writeAliased(c, body(y))
							want = 1
						}
						// As in a rename, one address can find the object that the
						// other is deleting. The next apply settles it.
						if out, ok := c.run("apply", "-auto-approve"); !ok {
							if strings.Contains(out, "Two addresses use the same ID") {
								t.Fatalf("the %s was refused as a second address:\n%s", change, out)
							}
							c.must("apply", "-auto-approve")
						}
						c.must("plan", "-detailed-exitcode")
						if list := strings.Fields(c.must("state", "list")); len(list) != want {
							t.Errorf("state holds %v, want %d addresses", list, want)
						}
						if k.object(t, y) == "" || (k.object(t, x) == "") != (want == 1) {
							t.Errorf("the %s left x %q and y %q", change, k.object(t, x), k.object(t, y))
						}
					})
				}
			}
		}
	})
}

// Changes that leave each object at one address go through.
func TestAccExplicitCreate_AllowsOneAddressPerObject(t *testing.T) {
	fakeOnly(t, "it moves, replaces and claims objects against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		a, b := k.resource+".a", k.resource+".b"
		for _, tc := range []struct {
			name   string
			before func(c *cliRun, id string)
			after  func(id string) string
			args   []string
		}{
			{name: "replaced", args: []string{"-replace=" + a}},
			{name: "replaced-without-refresh", args: []string{"-replace=" + a, "-refresh=false"}},
			{name: "tainted", before: func(c *cliRun, _ string) { c.must("taint", a) }},
			{name: "claimed", before: func(c *cliRun, _ string) { c.must("state", "rm", a) }},
			{name: "claimed-at-a-new-address", before: func(c *cliRun, _ string) { c.must("state", "rm", a) },
				after: func(id string) string { return k.block("b", id, "") }},
			{name: "forgotten", after: func(id string) string {
				return fmt.Sprintf("removed {\n  from = %s\n  lifecycle {\n    destroy = false\n  }\n}\n", a) + k.block("b", id, "")
			}},
			{name: "imported", before: func(c *cliRun, _ string) { c.must("state", "rm", a) },
				after: func(id string) string {
					return fmt.Sprintf("import {\n  to = %s\n  id = \"%s/%s/%s\"\n}\n", b, accRegion, accProject, id) + k.block("b", id, "")
				}},
			{name: "moved", after: func(id string) string {
				return fmt.Sprintf("moved {\n  from = %s\n  to = %s\n}\n", a, b) + k.block("b", id, "")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				c.destroyOnCleanup()
				id := "acc-one-id-" + k.name + "-" + tc.name
				writeAliased(c, k.block("a", id, ""))
				c.must("apply", "-auto-approve")
				if tc.before != nil {
					tc.before(c, id)
				}
				if tc.after != nil {
					writeAliased(c, tc.after(id))
				}
				c.must(append([]string{"apply", "-auto-approve"}, tc.args...)...)
				requireOneObject(t, c, k, id)
			})
		}
	})
}

// moved carries counted objects to for_each keys while a new key is added.
func TestAccExplicitCreate_AllowsCountToForEach(t *testing.T) {
	fakeOnly(t, "it moves counted objects against the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		c := newCLIRun(t)
		c.destroyOnCleanup()
		id := "acc-each-id-" + k.name + "-"
		body := func(meta, key string) string {
			return strings.Replace(k.block("a", id+"${"+key+"}", ""), "{\n", "{\n  "+meta+"\n", 1)
		}
		writeAliased(c, body("count = 2", "count.index"))
		c.must("apply", "-auto-approve")
		moved := ""
		for i := range 2 {
			moved += fmt.Sprintf("moved {\n  from = %[1]s.a[%[2]d]\n  to = %[1]s.a[\"%[2]d\"]\n}\n", k.resource, i)
		}
		writeAliased(c, moved, body(`for_each = toset(["0", "1", "2"])`, "each.key"))
		out := c.must("apply", "-auto-approve")
		mustSay(t, "the move", out, "1 added, 0 changed, 0 destroyed")
		c.must("plan", "-detailed-exitcode")
	})
}

// The same ID names different objects in another project or resource type.
func TestAccExplicitCreate_AllowsOneIDInOtherScopesAndTypes(t *testing.T) {
	fakeOnly(t, "it reuses an ID in two projects against the fake")
	t.Parallel()
	c := newCLIRun(t)
	c.destroyOnCleanup()
	const id = "acc-shared-id"
	var first, second []string
	for _, k := range adoptingKinds() {
		first = append(first, k.block("a", id, ""))
		second = append(second, k.block("b", id, "  project = \"example\"\n"))
	}
	writeAliased(c, first[0])
	c.must("apply", "-auto-approve")
	all := append(first, second...)
	writeAliased(c, all...)
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	if list := strings.Fields(c.must("state", "list")); len(list) != len(all) {
		t.Errorf("state holds %v, want %d addresses", list, len(all))
	}
}
