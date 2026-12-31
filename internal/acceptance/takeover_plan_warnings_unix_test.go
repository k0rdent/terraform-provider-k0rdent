//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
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

func TestAccTakeoverPlan_WebhookRenameAdvisesMoved(t *testing.T) {
	fakeOnly(t, "it stages a subscription on the local fake")
	t.Parallel()
	r := newCLIRun(t)
	config := webhookConfigFixedSecret(webhookURL("takeover-rename"), nil, "takeover-rename")
	writeAliased(r, config)
	r.must("apply", "-auto-approve")
	r.destroyOnCleanup()
	id := r.cliInstance(webhookAddr).Attributes.ID
	next := strings.Replace(config, `"test" {`, fmt.Sprintf("\"renamed\" {\n%s  adopt_uid = %q\n", inAlias, id), 1)
	writeAliased(r, next)
	plan := r.must("plan")
	mustSay(t, "the plan", plan, webhookAddr+" will be destroyed", webhookType+".renamed will be created",
		"The webhook subscription is the one in `adopt_uid`",
		"at another address, also under another provider alias, don't apply it. The apply can delete",
		"Add a `moved` block from that address to this one, and plan again", "if the next plan still destroys or replaces it", "If another address keeps the",
		"The section \"Two addresses for one object\" of the guide \"Known limitations\" has the steps")

	// Following it keeps the subscription.
	next += fmt.Sprintf("moved {\n  from = %s\n  to   = %s.renamed\n}\n", webhookAddr, webhookType)
	writeAliased(r, next)
	if plan := r.must("plan"); strings.Contains(plan, "will be destroyed") || strings.Contains(plan, "must be replaced") {
		t.Fatalf("the plan with the `moved` block still destroys the subscription:\n%s", plan)
	}
	deletes := countRequests(t, http.MethodDelete, generatedWebhooks+"/"+id)
	r.must("apply", "-auto-approve")
	deletes(0)
	if got := r.cliInstance(webhookType + ".renamed").Attributes.ID; got != id {
		t.Errorf("the new address holds %q, want %q", got, id)
	}
	r.step("the plan after the move", 0, "No changes.", "plan", "-detailed-exitcode")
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

func TestAccTakeoverPlan_WebhookReplacementNamesDroppedSecret(t *testing.T) {
	fakeOnly(t, "it stages both subscriptions on the local fake")
	t.Parallel()
	destination := newCLIRun(t)
	next := webhookConfigFixedSecret(webhookURL("replacement-next"), nil, "replacement-next")
	destination.write(next)
	destination.must("apply", "-auto-approve")
	destination.destroyOnCleanup()
	id := destination.cliInstance(webhookAddr).Attributes.ID

	current := newCLIRun(t)
	before := webhookConfigFixedSecret(webhookURL("replacement-old"), nil, "replacement-old")
	current.write(before)
	current.must("apply", "-auto-approve")
	current.destroyOnCleanup()
	t.Cleanup(func() { current.write(before) })
	for _, overlap := range []bool{true, false} {
		config := strings.Replace(next, "  url ", fmt.Sprintf("  adopt_uid = %q\n  rotation_overlap = %t\n  url ", id, overlap), 1)
		current.write(config)
		plan := current.must("plan")
		mustSay(t, "the replacement plan", plan, webhookAddr+" must be replaced")
		const warning = "Taking over drops the current signing secret"
		if overlap && strings.Contains(plan, warning) {
			t.Fatalf("a takeover with overlap warns about the current secret:\n%s", plan)
		}
		if !overlap && strings.Count(plan, warning) != 1 {
			t.Errorf("want one warning about dropping the current secret:\n%s", plan)
		}
	}
}
