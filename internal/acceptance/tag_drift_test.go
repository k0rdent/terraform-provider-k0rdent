package acceptance

import (
	"fmt"
	"maps"
	"net/http"
	"path"
	"runtime"
	"strings"
	"testing"
)

type tagDriftKind struct {
	typ, id, path string
	// drift is a change made outside Terraform, in the platform's fields.
	drift map[string]any
	// shown is that change as a plan prints it.
	shown  string
	config string
}

func (k tagDriftKind) address() string { return k.typ + ".test" }

func tagDriftKinds(prefix, token string) []tagDriftKind {
	if token != "" {
		token = fmt.Sprintf("  create_token = %q\n", token)
	}
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject
	common := "  display_name = \"before\"\n  tags = { team = \"ml\" }\n" + token
	renamed := map[string]any{"displayName": "outside"}
	group, network, cluster := prefix+"-sg", prefix+"-net", prefix+"-cluster"
	return []tagDriftKind{
		{
			typ: securityGroupType, id: group, path: scope + "/networking/security-groups/" + group,
			drift: map[string]any{"rules": map[string]any{"egress": []any{}, "ingress": []any{map[string]any{
				"action": "permit", "protocol": "tcp", "sourcePrefix": "0.0.0.0/0", "destinationPrefix": "0.0.0.0/0",
			}}}},
			shown: `"0.0.0.0/0" -> "10.0.0.0/8"`,
			config: fmt.Sprintf("resource %q \"test\" {\n  id = %q\n%s", securityGroupType, group, common) + `
  ingress {
    action             = "permit"
    protocol           = "tcp"
    source_prefix      = "10.0.0.0/8"
    destination_prefix = "0.0.0.0/0"
  }
}
`,
		},
		{
			typ: networkType, id: network, path: scope + "/networking/networks/" + network,
			drift: renamed, shown: `"outside" -> "before"`,
			config: fmt.Sprintf("resource %q \"test\" {\n  id = %q\n%s", networkType, network, common) + `
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
`,
		},
		{
			typ: clusterType, id: cluster, path: scope + "/compute/clusters/" + cluster,
			drift: renamed, shown: `"outside" -> "before"`,
			config: inLast(taintedObject(clusterType, cluster, "before"), "  tags = { team = \"ml\" }\n"+token),
		},
	}
}

func eachTagDriftKind(t *testing.T, prefix, token string, run func(*testing.T, *cliRun, tagDriftKind)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, k := range tagDriftKinds(prefix, token) {
		t.Run(shortKind(k.typ), func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.write(formatHCL(strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1)))
			c.must("apply", "-auto-approve")
			run(t, c, k)
		})
	}
}

// changeOutside replaces the entire tag map and changes another field specific
// to the resource type. The API replaces the full map whenever a client sends
// tags.
func (k tagDriftKind) changeOutside(t *testing.T, tags map[string]string) {
	t.Helper()
	body := maps.Clone(k.drift)
	body["tags"] = tags
	if err := patchFake(k.path, string(mustJSON(t, body))); err != nil {
		t.Fatal(err)
	}
}

// repaired checks that an apply undid an outside change on the row's object. Only
// a cluster gets its create token back. The other kinds write it when they
// create the object.
func (k tagDriftKind) repaired(t *testing.T, uid, configured string, changed map[string]string) {
	t.Helper()
	want := map[string]string{"team": "ml"}
	token := changed[createTokenKey]
	if k.typ == clusterType && configured != "" {
		token = configured
	}
	if token != "" {
		want[createTokenKey] = token
	}
	if got := fakeTags(t, k.path); !maps.Equal(got, want) || fakeUID(t, k.path) != uid {
		t.Errorf("the repair left tags %v on uid %s, want %v on %s", got, fakeUID(t, k.path), want, uid)
	}
}

// TestAccTagDrift_ShowsOtherChanges replaces all tags and edits another field.
// The matching UID lets the plan show both changes. Apply restores the
// configured fields and user tags. The provider must leave a different object
// with the same name untouched.
func TestAccTagDrift_ShowsOtherChanges(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for name, token := range map[string]string{"generated-token": "", "create-token": "acc-tag-drift-token"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, "acc-drift-"+name[:3], token, func(t *testing.T, c *cliRun, k tagDriftKind) {
				uid, outside := fakeUID(t, k.path), map[string]string{"team": "ui"}
				k.changeOutside(t, outside)
				unchanged := clusterWrites(t, k.path)
				out, code := c.runCode("plan", "-detailed-exitcode")
				if code != 2 {
					t.Fatalf("the plan exited %d and hid the change:\n%s", code, out)
				}
				mustSay(t, "the plan", out, k.shown, `"ui" -> "ml"`)
				unchanged("the plan")

				c.must("apply", "-auto-approve")
				c.step("plan after the repair", 0, "No changes", "plan", "-detailed-exitcode")
				k.repaired(t, uid, token, outside)
				c.deletesOnce(k.path)

				c.must("apply", "-auto-approve")
				c.leavesRemade(k.typ, k.path, outside)
			})
		})
	}
}

// Whatever happens to the ownership tags, the row's object is the one with its
// UID, and only that one gets a write.
func TestAccTagDrift_SendsNoWriteWithoutProof(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const durable = "acc-proof-token"
	for _, tc := range []struct {
		name string
		// token is the configured create_token, or empty for a random one.
		token string
		edit  func(tags map[string]string)
		// matches indicates whether the configured token remains after the edit. A
		// matching token permits takeover of another object.
		matches bool
	}{
		{name: "tk-gone", token: durable, edit: func(tags map[string]string) { delete(tags, createTokenKey) }},
		{name: "tk-other", token: durable, edit: func(tags map[string]string) { tags[createTokenKey] = "another" }},
		{name: "gen-other", edit: func(tags map[string]string) { tags[createTokenKey] = "another" }},
		{name: "rc-gone", token: durable, edit: func(tags map[string]string) { delete(tags, receiptTag) }, matches: true},
		{name: "rc-other", token: durable, edit: func(tags map[string]string) { tags[receiptTag] = "another" }, matches: true},
		{name: "both-other", token: durable, edit: func(tags map[string]string) {
			tags[createTokenKey], tags[receiptTag] = "another", "another"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, "acc-"+tc.name, tc.token, func(t *testing.T, c *cliRun, k tagDriftKind) {
				original := fakeTags(t, k.path)
				token := original[createTokenKey]
				if token == "" || tc.token != "" && token != tc.token || original[receiptTag] != "" {
					t.Fatalf("the create left other ownership tags: %v", original)
				}
				uid, tags := fakeUID(t, k.path), maps.Clone(original)
				if tc.name == "rc-gone" {
					tags[receiptTag] = "legacy-receipt"
					k.changeOutside(t, tags)
					requireLegacyReceipt(t, k.path, true)
				}
				tc.edit(tags)
				k.changeOutside(t, tags)
				if tc.name == "rc-gone" {
					requireLegacyReceipt(t, k.path, false)
				}
				c.step("plan the repair", 2, k.shown, "plan", "-detailed-exitcode")
				c.must("apply", "-auto-approve")
				c.step("plan after the repair", 0, "No changes", "plan", "-detailed-exitcode")
				k.repaired(t, uid, tc.token, tags)

				k.changeOutside(t, tags)
				c.deletesOnce(k.path, "-refresh=false")
				if !tc.matches {
					c.must("apply", "-auto-approve")
					c.leavesRemade(k.typ, k.path, tags)
				}
			})
		})
	}
}

// A create_before_destroy replacement deletes its old object by the UID, though
// that one lost its ownership tags. If another object has the old name by then,
// the delete leaves it alone.
func TestAccTagDrift_DeposedObject(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, owned := range []bool{false, true} {
		t.Run(fmt.Sprintf("owned-elsewhere=%t", owned), func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, fmt.Sprintf("acc-deposed-%t", owned), "", func(t *testing.T, c *cliRun, k tagDriftKind) {
				next := k.id + "-next"
				config := strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1)
				lifecycle := "  lifecycle { create_before_destroy = true }\n"
				if k.typ != securityGroupType {
					lifecycle += "  allow_replace = true\n"
				}
				c.write(inLast(config, lifecycle))
				c.must("apply", "-auto-approve")
				tags := map[string]string{"team": "ui"}
				k.changeOutside(t, tags)
				c.write(inLast(strings.Replace(config, k.id, next, 1), lifecycle))
				if owned {
					remadeOutside(t, k.typ, k.path, tags)
					create := http.MethodPost + " " + path.Dir(k.path)
					c.leavesAfter([]string{create}, k.path, 0, "sent nothing to it", "apply", "-auto-approve", "-refresh=false")
				} else {
					deletes := countRequests(t, http.MethodDelete, k.path)
					c.step("replace the object", 0, "1 added, 0 changed, 1 destroyed", "apply", "-auto-approve")
					deletes(1)
					awaitFakeGone(t, k.path)
				}
				c.step("plan after the replacement", 0, "No changes", "plan", "-detailed-exitcode")
				nextPath := strings.TrimSuffix(k.path, k.id) + next
				if got := c.heldUID(k.address()); got != fakeUID(t, nextPath) {
					t.Errorf("state holds uid %q, not the replacement's", got)
				}
				c.deletesOnce(nextPath)
			})
		})
	}
}

// With `adopt_only` the UID of the row is enough, so a cluster that lost its
// tags is kept as it is. The next ordinary plan shows the lost tags.
func TestAccTagDrift_AdoptOnly(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	k := tagDriftKinds("acc-drift-adopt", "acc-drift-adopt-token")[2]
	c := newCLIRun(t)
	config := strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1)
	c.write(formatHCL(config))
	c.must("apply", "-auto-approve")
	k.changeOutside(t, map[string]string{"team": "ui"})
	uid, tags := fakeUID(t, k.path), fakeTags(t, k.path)
	c.write(inLast(config, "  adopt_only = true\n"))
	c.must("apply", "-auto-approve")
	if got := c.cliInstance(k.address()).Attributes.UID; got != uid || !maps.Equal(fakeTags(t, k.path), tags) {
		t.Errorf("the adopt-only apply left UID %q in the row and the tags %v, want %q and %v", got, fakeTags(t, k.path), uid, tags)
	}
	c.write(formatHCL(config))
	mustSay(t, "the plan", c.must("plan"), "0 to add, 1 to change, 0 to destroy")
	c.must("apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
	awaitFakeGone(t, k.path)
}
