//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

type takeoverTagKind struct {
	resource, collection, settings string
}

func takeoverTagKinds() map[string]takeoverTagKind {
	return map[string]takeoverTagKind{
		"network": {
			networkType, projectAPIPath("/networking/networks"),
			"  allow_replace = true\n  evpn = { service_type = \"l3vpn\", vlan_id = \"auto\" }\n",
		},
		"security-group": {securityGroupType, projectAPIPath("/networking/security-groups"), ""},
	}
}

func (k takeoverTagKind) block(id, settings string) string {
	return fmt.Sprintf("resource %q \"test\" {\n  id = %s\n%s%s}\n", k.resource, id, k.settings, settings)
}

func TestAccTakeover_LateTargetKeepsInheritedTags(t *testing.T) {
	fakeOnly(t, "it changes what the platform lists or holds after a saved plan")
	t.Parallel()
	for name, kind := range takeoverTagKinds() {
		for _, mode := range []string{"create-token", "replacement-token", "replacement-adopt"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				checkLateTagTakeover(t, kind, mode)
			})
		}
	}
}

func TestAccTakeover_LateIDWithExtraTags(t *testing.T) {
	fakeOnly(t, "it changes the destination or its collection response before a saved apply")
	t.Parallel()
	for name, kind := range takeoverTagKinds() {
		for _, source := range []string{"late-arrival", "empty-tags", "visible-tags"} {
			for _, replace := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/replace=%t", name, source, replace), func(t *testing.T) {
					t.Parallel()
					checkLateIDWithExtraTags(t, kind, source, replace)
				})
			}
		}
	}
}

func checkLateIDWithExtraTags(t *testing.T, kind takeoverTagKind, source string, replace bool) {
	t.Helper()
	name := "acc-extra-" + source
	if replace {
		name += "-replace"
	}
	old, next := name+"-old", name+"-next"
	extra := fmt.Sprintf("  create_token = %q\n", name)
	addr := kind.resource + ".test"
	oldAddr := addr
	oldConfig := kind.block(fmt.Sprintf("%q", old), "")
	if !replace {
		oldConfig = strings.Replace(oldConfig, `"test"`, `"original"`, 1)
		oldAddr = kind.resource + ".original"
	}
	c := newCLIRun(t)
	c.destroyOnCleanup()
	c.write(oldConfig)
	c.must("apply", "-auto-approve")
	oldUID := c.heldUID(oldAddr)
	if replace {
		oldConfig = ""
	}
	dest := newCLIRun(t)
	seed := func() string {
		dest.write(kind.block(fmt.Sprintf("%q", next), extra+"  tags = { outside = \"kept\" }\n"))
		dest.must("apply", "-auto-approve")
		uid := dest.heldUID(addr)
		dest.must("state", "rm", addr)
		t.Cleanup(func() { removeInterruptedReplacementFromFake(t, kind.collection+"/"+next) })
		return uid
	}
	var destUID string
	if source != "late-arrival" {
		destUID = seed()
		reportListedTakeoverTags(t, c, kind, next, source)
	}
	c.write(oldConfig + fmt.Sprintf("resource \"terraform_data\" \"id\" { input = %q }\n", next) + kind.block("terraform_data.id.output", extra))
	c.must("plan", "-out=before.tfplan")
	if source == "late-arrival" {
		destUID = seed()
	}
	oldPath, destPath := kind.collection+"/"+old, kind.collection+"/"+next
	var writes []string
	if replace {
		writes = []string{"DELETE " + oldPath}
	}
	checkWrites := c.sendsOnly(writes, oldPath)
	out, code := c.runCode("apply", "before.tfplan")
	checkWrites("saved apply")
	if code != 0 {
		status, _, err := readFake(oldPath)
		t.Fatalf("saved apply exited %d, original GET returned %d (%v), state has %q:\n%s", code, status, err, c.must("state", "list"), out)
	}
	c.holds(addr, destPath)
	if got := c.heldUID(addr); got != destUID {
		t.Fatalf("state holds UID %q, want the destination %q", got, destUID)
	}
	mustSay(t, "adopted state", c.must("state", "show", addr), `"outside" = "kept"`)
	if !replace {
		c.holds(oldAddr, oldPath)
		if got := c.heldUID(oldAddr); got != oldUID {
			t.Fatalf("state holds UID %q, want the original %q", got, oldUID)
		}
	}
	c.must("destroy", "-auto-approve")
}

func checkLateTagTakeover(t *testing.T, kind takeoverTagKind, mode string) {
	t.Helper()
	old := "acc-late-" + mode + "-old"
	next := "acc-late-" + mode + "-next"
	const token = "  create_token = \"acc-late-takeover-token\"\n"
	addr := kind.resource + ".test"
	path := kind.collection + "/" + next
	c, dest := newCLIRun(t), newCLIRun(t)
	seed, proof := token, token
	if mode == "replacement-adopt" {
		seed = "  tags = { outside = \"kept\" }\n"
	}
	dest.write(kind.block(fmt.Sprintf("%q", next), seed))
	dest.destroyOnCleanup()
	dest.must("apply", "-auto-approve")
	uid := dest.heldUID(addr)
	dest.must("state", "rm", addr)
	t.Cleanup(func() { removeInterruptedReplacementFromFake(t, path) })

	c.destroyOnCleanup()
	if mode != "create-token" {
		c.write(kind.block(fmt.Sprintf("%q", old), ""))
		c.must("apply", "-auto-approve")
	}
	if mode == "replacement-adopt" {
		proof = fmt.Sprintf("  adopt_uid = %q\n", uid)
		reportListedTakeoverTags(t, c, kind, next, "omitted-tags")
	}
	c.write(withDefaultTags(`{ env = "prod" }`) +
		fmt.Sprintf("resource \"terraform_data\" \"id\" { input = %q }\n", next) +
		kind.block("terraform_data.id.output", proof))
	c.must("plan", "-out=before.tfplan")
	if mode != "replacement-adopt" {
		setOutsideTakeoverTag(t, path)
	}
	c.must("apply", "before.tfplan")
	c.holds(addr, path)
	if got := c.heldUID(addr); got != uid {
		t.Fatalf("state holds UID %q, want the destination %q", got, uid)
	}
	mustSay(t, "adopted state", c.must("state", "show", addr), `"outside" = "kept"`, `"env" = "prod"`)
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Fatalf("convergence plan exited %d, want a tag update:\n%s", code, out)
	}
	mustSay(t, "convergence plan", out, `"outside" = "kept" -> null`)
	c.must("destroy", "-auto-approve")
}

func setOutsideTakeoverTag(t *testing.T, path string) {
	t.Helper()
	tags := fakeTags(t, path)
	tags["outside"] = "kept"
	if err := patchFake(path, fmt.Sprintf(`{"tags":%s}`, mustJSON(t, tags))); err != nil {
		t.Fatal(err)
	}
	awaitSettled(t, path)
}

func reportListedTakeoverTags(t *testing.T, c *cliRun, kind takeoverTagKind, id, source string) {
	t.Helper()
	upstream := c.endpoint()
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, kind.collection, func(page map[string]any) int {
			for _, field := range []string{"networks", "securityGroups"} {
				rows, ok := page[field].([]any)
				if !ok {
					continue
				}
				for _, item := range rows {
					row, ok := item.(map[string]any)
					if ok && row["id"] == id {
						switch source {
						case "empty-tags":
							row["tags"] = map[string]string{}
						case "visible-tags":
							row["tags"] = map[string]string{"outside": "kept"}
						default:
							delete(row, "tags")
						}
					}
				}
			}
			return http.StatusOK
		})
	}, nil)
	t.Cleanup(func() { c.addEnv(provider.EnvVar("ENDPOINT"), upstream) })
}
