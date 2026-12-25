package acceptance

import (
	"fmt"
	"maps"
	"net/http"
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

// changeOutside replaces the object's whole tag map, as the API does for any
// client that sends tags, along with the kind's other change.
func (k tagDriftKind) changeOutside(t *testing.T, tags map[string]string) {
	t.Helper()
	body := maps.Clone(k.drift)
	body["tags"] = tags
	if err := patchFake(k.path, string(mustJSON(t, body))); err != nil {
		t.Fatal(err)
	}
}

// Replacing an object's tags drops the provider's own. The plan has to show
// every other change, and the steps in the refusal have to end in a repair.
func TestAccTagDrift_ShowsOtherChanges(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for name, token := range map[string]string{"generated-token": "", "create-token": "acc-tag-drift-token"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, "acc-drift-"+name[:3], token, func(t *testing.T, c *cliRun, k tagDriftKind) {
				uid := fakeUID(t, k.path)
				k.changeOutside(t, map[string]string{"team": "ui"})
				unchanged := clusterWrites(t, k.path)

				out, code := c.runCode("plan", "-detailed-exitcode")
				if code != 2 {
					t.Fatalf("the plan exited %d and hid the change:\n%s", code, out)
				}
				mustSay(t, "the plan", out, k.shown, `"ui" -> "ml"`, "An update in place is refused", "Another deployment may own the object")
				importStep := "terraform import <address> " + scopedImport(k.id)
				for _, verb := range []string{"apply", "destroy"} {
					out, ok := c.run(verb, "-auto-approve")
					if ok {
						t.Fatalf("%s wrote to an object with no ownership tags:\n%s", verb, out)
					}
					mustSay(t, verb, out, "may have replaced the object's tags", "terraform state rm <address>", importStep)
					unchanged(verb)
				}

				c.must("state", "rm", k.address())
				c.must("import", k.address(), scopedImport(k.id))
				c.must("apply", "-auto-approve")
				if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
					t.Errorf("the repaired object still plans a change, exit %d:\n%s", code, out)
				}
				if tags := fakeTags(t, k.path); tags["team"] != "ml" || fakeUID(t, k.path) != uid {
					t.Errorf("the apply after the import didn't repair the same object: %v", tags)
				}
				c.must("destroy", "-auto-approve")
				if status, _, err := readFake(k.path); err != nil || status != http.StatusNotFound {
					t.Errorf("the destroy left the object: %d %v", status, err)
				}
			})
		})
	}
}

// Each way the ownership tags can stop matching still stops every write.
func TestAccTagDrift_SendsNoWriteWithoutProof(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const durable = "acc-proof-token"
	for _, tc := range []struct {
		name string
		// token is the configured create_token, or empty for a generated one.
		token string
		edit  func(tags map[string]string)
		// shown is whether the plan can show the other change. An object that
		// still has a token may be another deployment's.
		shown bool
		// dropped is whether a destroy drops the row and leaves the object.
		dropped bool
	}{
		{name: "tk-gone", token: durable, edit: func(tags map[string]string) { delete(tags, createTokenKey) }, shown: true},
		{name: "tk-other", token: durable, edit: func(tags map[string]string) { tags[createTokenKey] = "another" }},
		{name: "gen-other", edit: func(tags map[string]string) { tags[createTokenKey] = "another" }},
		{name: "rc-gone", token: durable, edit: func(tags map[string]string) { delete(tags, receiptTag) }},
		{name: "rc-other", token: durable, edit: func(tags map[string]string) { tags[receiptTag] = "another" }, dropped: true},
		{name: "both-other", token: durable, edit: func(tags map[string]string) {
			tags[createTokenKey], tags[receiptTag] = "another", "another"
		}, dropped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			eachTagDriftKind(t, "acc-"+tc.name, tc.token, func(t *testing.T, c *cliRun, k tagDriftKind) {
				original := fakeTags(t, k.path)
				if original[createTokenKey] == "" || (original[receiptTag] == "") != (tc.token == "") {
					t.Fatalf("the create left other ownership tags: %v", original)
				}
				tags := maps.Clone(original)
				tc.edit(tags)
				k.changeOutside(t, tags)
				unchanged := clusterWrites(t, k.path)

				out, code := c.runCode("plan", "-detailed-exitcode")
				if tc.shown {
					if code != 2 {
						t.Errorf("the plan exited %d and hid the change:\n%s", code, out)
					}
					mustSay(t, "the plan", out, k.shown)
				} else {
					if code != 0 {
						t.Errorf("the plan proposes to undo what may be another deployment's change, exit %d:\n%s", code, out)
					}
					mustSay(t, "the plan", out, "doesn't show other changes", "Another deployment may own the object", "terraform state show <address>")
				}
				// With nothing planned the apply sends nothing and passes.
				if out, ok := c.run("apply", "-auto-approve"); ok == tc.shown {
					t.Errorf("apply succeeded = %t:\n%s", ok, out)
				}
				unchanged("apply")
				c.must("apply", "-refresh-only", "-auto-approve")
				if out, ok := c.run("destroy", "-auto-approve"); ok != tc.dropped {
					t.Errorf("destroy succeeded = %t:\n%s", ok, out)
				}
				unchanged("destroy")

				// The recorded evidence survived, so the original tags are
				// enough to destroy the object again.
				if err := patchFake(k.path, string(mustJSON(t, map[string]any{"tags": original}))); err != nil {
					t.Fatal(err)
				}
				if tc.dropped {
					c.must("import", k.address(), scopedImport(k.id))
				}
				c.must("destroy", "-auto-approve")
			})
		})
	}
}

// `state rm` also drops the row of the object that replaced a deposed one, so
// the message gives other steps for that. Both have to end in a clean destroy.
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
				k.changeOutside(t, map[string]string{"team": "ui"})
				unchanged := clusterWrites(t, k.path)
				c.write(inLast(strings.Replace(config, k.id, next, 1), lifecycle))
				out, ok := c.run("apply", "-auto-approve")
				if ok {
					t.Fatalf("the replacement deleted an object with no ownership tags:\n%s", out)
				}
				mustSay(t, "the refusal", out, "calls the object deposed", "delete it outside Terraform and apply again",
					"import the replacement by its own ID")
				unchanged("the refused delete")

				if owned {
					c.must("state", "rm", k.address())
					c.must("import", k.address(), scopedImport(next))
				} else {
					removeInterruptedReplacementFromFake(t, k.path)
				}
				c.must("apply", "-auto-approve")
				if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
					t.Errorf("the replacement still plans a change, exit %d:\n%s", code, out)
				}
				c.must("destroy", "-auto-approve")
				nextPath := strings.TrimSuffix(k.path, k.id) + next
				if status, _, err := readFake(nextPath); err != nil || status != http.StatusNotFound {
					t.Errorf("the destroy left the replacement: %d %v", status, err)
				}
				if owned {
					if status, _, err := readFake(k.path); err != nil || status != http.StatusOK {
						t.Errorf("the object owned elsewhere is gone: %d %v", status, err)
					}
					removeInterruptedReplacementFromFake(t, k.path)
				}
			})
		})
	}
}

// An adopt-only cluster is refused after the import too, so the message says to
// remove the setting first.
func TestAccTagDrift_AdoptOnly(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	k := tagDriftKinds("acc-drift-adopt", "acc-drift-adopt-token")[2]
	c := newCLIRun(t)
	config := strings.Replace(k.config, `create = "1s"`, `create = "60s"`, 1)
	c.write(formatHCL(config))
	c.must("apply", "-auto-approve")
	k.changeOutside(t, map[string]string{"team": "ui"})
	c.write(inLast(config, "  adopt_only = true\n  on_create_timeout = \"keep\"\n"))
	out, ok := c.run("plan")
	if ok {
		t.Fatalf("adopt_only accepted a cluster with no create token:\n%s", out)
	}
	mustSay(t, "the plan", out, "sets `adopt_only = true`, remove it before the import")
	c.write(formatHCL(config))
	c.must("state", "rm", k.address())
	c.must("import", k.address(), scopedImport(k.id))
	c.must("apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
}
