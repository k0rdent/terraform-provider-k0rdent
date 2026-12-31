//go:build unix

package acceptance

import (
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccReplacement_LateInheritedTagsKeepOriginal(t *testing.T) {
	fakeOnly(t, "it edits tags between a saved plan and apply")
	t.Parallel()
	for name, kind := range takeoverTagKinds() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const old, next = "acc-inherited-old", "acc-inherited-next"
			addr := kind.resource + ".test"
			c, dest := newCLIRun(t), newCLIRun(t)
			dest.write(kind.block(fmt.Sprintf("%q", next), ""))
			dest.destroyOnCleanup()
			dest.must("apply", "-auto-approve")
			uid := dest.heldUID(addr)
			dest.must("state", "rm", addr)
			path := kind.collection + "/" + next
			t.Cleanup(func() { removeInterruptedReplacementFromFake(t, path) })
			c.write(kind.block(fmt.Sprintf("%q", old), ""))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			oldUID := c.heldUID(addr)

			c.write(kind.block(fmt.Sprintf("%q", next), fmt.Sprintf("  adopt_uid = %q\n", uid)))
			c.must("plan", "-out=before.tfplan")
			tags := fakeTags(t, path)
			tags["outside"] = "kept"
			if err := patchFake(path, fmt.Sprintf(`{"tags":%s}`, mustJSON(t, tags))); err != nil {
				t.Fatal(err)
			}
			awaitSettled(t, path)
			originalUnchanged := c.sendsOnly(nil, kind.collection+"/"+old)
			destinationUnchanged := c.sendsOnly(nil, path)
			out, code := c.runCode("apply", "before.tfplan")
			if code != 1 {
				t.Fatalf("saved apply exited %d, want 1:\n%s", code, out)
			}
			destinationUnchanged("refused replacement")
			originalUnchanged("refused replacement")
			mustSay(t, "saved apply", out, "row stays in state")
			c.holds(addr, kind.collection+"/"+old)
			if got := c.heldUID(addr); got != oldUID {
				t.Fatalf("state holds UID %q, want the original %q", got, oldUID)
			}
			if got := fakeTags(t, path); !maps.Equal(got, tags) {
				t.Fatalf("destination tags are %v, want %v", got, tags)
			}

			c.must("apply", "-auto-approve")
			c.holds(addr, path)
			if got := c.heldUID(addr); got != uid {
				t.Fatalf("state holds UID %q, want the adopted %q", got, uid)
			}
			if status, _, err := readFake(kind.collection + "/" + old); err != nil || status != http.StatusNotFound {
				t.Fatalf("old object answers %d %v, want 404", status, err)
			}
			mustSay(t, "adopted state", c.must("state", "show", addr), `"outside" = "kept"`)
		})
	}
}

type destinationChangeKind struct {
	config                func(string, string) string
	collection, resource  string
	ownerAttribute, owner string
	parent                string
}

func destinationChangeKinds(network string) map[string]destinationChangeKind {
	return map[string]destinationChangeKind{
		"network": {
			config:     takeoverTagKinds()["network"].block,
			collection: projectAPIPath("/networking/networks"), resource: networkType,
			ownerAttribute: "clusterId", owner: "cluster",
		},
		"security-group": {
			config:     takeoverTagKinds()["security-group"].block,
			collection: projectAPIPath("/networking/security-groups"), resource: securityGroupType,
			ownerAttribute: "ownerKind", owner: "vpc",
		},
		"subnet": {
			config: func(id, settings string) string {
				_, subnet, _ := strings.Cut(subnetConfig(network, "fixture-subnet"), "resource \""+subnetType+"\"")
				subnet = strings.Replace(subnet, `"fixture-subnet"`, id, 1)
				subnet = strings.Replace(subnet, networkAddr+".id", fmt.Sprintf("%q", network), 1)
				return inLast("resource \""+subnetType+"\""+subnet, "  allow_replace = true\n"+settings)
			},
			collection: projectAPIPath("/networking/networks/" + network + "/subnets"), resource: subnetType,
			ownerAttribute: "clusterId", owner: "cluster", parent: evpnConfig(network, "acceptance"),
		},
	}
}

// The destination can become unusable while keeping its UID.
func TestAccReplacement_DestinationChangesAfterPlan(t *testing.T) {
	fakeOnly(t, "it changes the destination readback after planning")
	t.Parallel()
	for _, mode := range []string{"owner", "state", "identity"} {
		for name, tc := range destinationChangeKinds("acc-parent-" + mode) {
			change := map[string]struct{ attribute, value string }{
				"owner":    {tc.ownerAttribute, tc.owner},
				"state":    {"state", "unexpected"},
				"identity": {"id", "different-object"},
			}[mode]
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				old, next := "acc-"+mode+"-old", "acc-"+mode+"-next"
				c := newCLIRun(t)
				c.write(tc.parent + tc.config(fmt.Sprintf("%q", old), ""))
				upstream := c.endpoint()
				c.destroyOnCleanup()
				if tc.parent != "" {
					c.must("apply", "-auto-approve", "-target="+networkAddr)
				}
				c.must("apply", "-auto-approve")
				addr := tc.resource + ".test"
				original := c.heldUID(addr)

				dest := newCLIRun(t)
				dest.write(tc.config(fmt.Sprintf("%q", next), ""))
				dest.must("apply", "-auto-approve")
				uid := dest.heldUID(addr)
				dest.must("state", "rm", addr)
				path := tc.collection + "/" + next
				t.Cleanup(func() { removeInterruptedReplacementFromFake(t, path) })

				var changed atomic.Bool
				proxyClusterRequests(t, c, func(resp *http.Response) error {
					return editClusterRead(resp, path, func(row map[string]any) int {
						if tags, ok := row["tags"].(map[string]any); ok {
							delete(tags, createTokenKey)
						}
						if changed.Load() {
							row[change.attribute] = change.value
						}
						return http.StatusOK
					})
				}, nil)
				t.Cleanup(func() { c.addEnv(provider.EnvVar("ENDPOINT"), upstream) })
				c.write(tc.parent + tc.config(fmt.Sprintf("%q", next), fmt.Sprintf("  adopt_uid = %q\n", uid)))
				c.must("plan", "-out=before.tfplan")
				changed.Store(true)
				out, code := c.runCode("apply", "before.tfplan")
				if code != 1 {
					t.Fatalf("saved replacement exited %d, want 1:\n%s", code, out)
				}
				c.holds(addr, tc.collection+"/"+old)
				if got := c.heldUID(addr); got != original {
					t.Fatalf("state holds UID %q, want the original %q", got, original)
				}
				mustSay(t, "saved replacement", out, "row stays in state")
				c.must("destroy", "-auto-approve", "-target="+addr)
				if got := fakeUID(t, path); got != uid {
					t.Fatalf("destination UID is %q, want %q", got, uid)
				}
			})
		}
	}
}

func TestAccReplacement_DestinationStateRecoversAfterPlan(t *testing.T) {
	fakeOnly(t, "it changes the destination lifecycle state reported by the fake")
	t.Parallel()
	for name, kind := range takeoverTagKinds() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const old, next = "acc-state-recovery-old", "acc-state-recovery-next"
			addr, path := kind.resource+".test", kind.collection+"/"+next
			c, dest := newCLIRun(t), newCLIRun(t)
			dest.write(kind.block(fmt.Sprintf("%q", next), ""))
			dest.destroyOnCleanup()
			dest.must("apply", "-auto-approve")
			uid := dest.heldUID(addr)
			dest.must("state", "rm", addr)
			t.Cleanup(func() { removeInterruptedReplacementFromFake(t, path) })

			c.write(kind.block(fmt.Sprintf("%q", old), ""))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			original := c.heldUID(addr)
			var planning atomic.Bool
			planning.Store(true)
			upstream := c.endpoint()
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, path, func(row map[string]any) int {
					if planning.Load() {
						row["state"] = "unexpected"
					}
					return http.StatusOK
				})
			}, nil)
			t.Cleanup(func() { c.addEnv(provider.EnvVar("ENDPOINT"), upstream) })
			c.write(kind.block(fmt.Sprintf("%q", next), fmt.Sprintf("  adopt_uid = %q\n", uid)))
			plan := c.must("plan", "-out=before.tfplan")
			mustSay(t, "replacement warning", plan, replacementChecksWarning)
			c.step("apply while the destination state is unexpected", 1, "row stays in state", "apply", "before.tfplan")
			c.holds(addr, kind.collection+"/"+old)
			if got := c.heldUID(addr); got != original {
				t.Fatalf("state holds UID %q, want the original %q", got, original)
			}
			c.must("plan", "-out=recover.tfplan")
			planning.Store(false)
			c.must("apply", "recover.tfplan")
			c.holds(addr, path)
			if got := c.heldUID(addr); got != uid {
				t.Fatalf("state holds UID %q, want the destination %q", got, uid)
			}
			c.must("plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}
