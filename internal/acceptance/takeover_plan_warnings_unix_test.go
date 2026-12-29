//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccTakeoverPlan_ReplacementNamesRemovedEntries(t *testing.T) {
	fakeOnly(t, "it stages both objects on the local fake")
	t.Parallel()
	for _, tc := range []struct {
		name, resource, collection, field, removed string
		config                                     func(id string, keepAll bool) string
	}{
		{"network", networkType, "/networking/networks", "tags", "extra", func(id string, keepAll bool) string {
			config := evpnConfig(id, "takeover")
			if keepAll {
				config = strings.Replace(config, `team = "ml"`, `team = "ml", extra = "remove me"`, 1)
			}
			return config
		}},
		{"security-group", securityGroupType, "/networking/security-groups", "ingress", "allow-metrics", securityGroupConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			oldID, nextID := "acc-takeover-old-"+tc.name, "acc-takeover-next-"+tc.name
			destination := newCLIRun(t)
			destination.write(tc.config(nextID, true))
			destination.must("apply", "-auto-approve")
			destination.destroyOnCleanup()
			uid := fakeUID(t, projectAPIPath(tc.collection+"/"+nextID))

			current := newCLIRun(t)
			before := tc.config(oldID, false)
			current.write(before)
			current.must("apply", "-auto-approve")
			current.destroyOnCleanup()
			t.Cleanup(func() { current.write(before) })
			for _, keepAll := range []bool{true, false} {
				config := strings.Replace(tc.config(nextID, keepAll), "  id ", fmt.Sprintf("  adopt_uid = %q\n  id ", uid), 1)
				if tc.name == "network" {
					config = strings.Replace(config, "  id ", "  allow_replace = true\n  id ", 1)
				}
				current.write(config)
				plan := current.must("plan")
				mustSay(t, "the plan", plan, tc.resource+".test must be replaced", "already exists", "It can then take over", "can then be deleted with its data and created again", "`moved` block")
				summary := "Taking over removes entries from " + tc.field
				if keepAll {
					if strings.Contains(plan, summary) {
						t.Fatalf("a replacement that keeps all entries warns:\n%s", plan)
					}
					continue
				}
				mustSay(t, "the plan", plan, summary, "removes "+fmt.Sprintf("%q", tc.removed))
				if strings.Count(plan, summary) != 1 || strings.Contains(plan, "more similar warning") {
					t.Errorf("want one removal warning for %s.test:\n%s", tc.resource, plan)
				}
			}
		})
	}
}

func TestAccTakeoverPlan_BindingReplacementNamesRemovedGroups(t *testing.T) {
	fakeOnly(t, "it stages a binding outside Terraform")
	t.Parallel()
	const first, next, group, extra = "acc-bind-takeover-first", "acc-bind-takeover-next", "acc-bind-takeover-keep", "acc-bind-takeover-extra"
	r := newCLIRun(t)
	extraGroup := strings.Replace(securityGroupConfig(extra, false), `"test" {`, `"extra" {`, 1)
	before := vpcBindingMovedConfig(first, next, group, "test") + extraGroup
	r.write(before)
	r.must("apply", "-auto-approve")
	r.destroyOnCleanup()
	if err := setClusterVPCGroupsOutOfBand(t, accProject, next, []string{group, extra}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.write(before)
		if err := setClusterVPCGroupsOutOfBand(t, accProject, next, []string{}); err != nil {
			t.Error(err)
		}
	})
	r.write(vpcBindingMovedConfig(first, next, group, "other") + extraGroup)
	plan := r.must("plan")
	mustSay(t, "the replacement plan", plan, vpcBindingAddr+" must be replaced",
		"Taking over removes entries from security_groups", `removes "`+extra+`"`)
}
