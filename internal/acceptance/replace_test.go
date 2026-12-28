package acceptance

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// A change that would replace a resource holding tenant
// state fails the plan unless the configuration sets `allow_replace = true`,
// and a change the platform makes in place is never refused. Each test below
// makes the same change three times: refused, permitted, and then with the
// permission removed again, which has to be an in-place update.

// permitReplace adds `allow_replace = true` to the resource block named
// `<resourceType>.test`.
func permitReplace(t *testing.T, config, resourceType string) string {
	t.Helper()
	open := fmt.Sprintf("resource %q \"test\" {\n", resourceType)
	if !strings.Contains(config, open) {
		t.Fatalf("no %s.test block in the configuration", resourceType)
	}
	return strings.Replace(config, open, open+"  allow_replace = true\n\n", 1)
}

// refusal matches the guard's message for one attribute of one resource: the
// attribute, and how to permit the replacement, so a reader can act on it.
func refusal(attribute, noun string) *regexp.Regexp {
	return regexp.MustCompile("(?s)Changing `" + regexp.QuoteMeta(attribute) + "` would replace this " + noun +
		".*add\\s+`allow_replace\\s+=\\s+true`\\s+to\\s+this\\s+resource")
}

func expect(addr string, action plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(addr, action)}}
}

// The subnet is the case the address-allocation concern is about: the API
// has no update for one, so every attribute replaces it and a replacement can
// be allocated a different CIDR. A changed description is the mildest edit that
// does that.
func TestAccReplacement_SubnetReplacementNeedsThePermission(t *testing.T) {
	t.Parallel()
	const network, name = "acc-guard-net", "acc-guard-sub"
	before := subnetConfig(network, name)
	after := strings.Replace(before, "prefix_length    = 24", "prefix_length    = 24\n  description      = \"renamed\"", 1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: before},
			{
				Config:      after,
				PlanOnly:    true,
				ExpectError: refusal("description", "subnet"),
			},
			{
				Config:           permitReplace(t, after, subnetType),
				ConfigPlanChecks: expect(subnetAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(subnetAddr, "description", "renamed"),
			},
			{
				// Removing the permission is an update with no request behind
				// it, and the guard is back for the next change.
				Config:           after,
				ConfigPlanChecks: expect(subnetAddr, plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckNoResourceAttr(subnetAddr, "allow_replace"),
			},
			{Config: after, PlanOnly: true},
		},
	})
}

// The address allocation is what a replaced subnet can lose, so the refusal
// has to hold for the attribute that sizes it as well.
func TestAccReplacement_SubnetPrefixChangeIsRefused(t *testing.T) {
	t.Parallel()
	const network, name = "acc-guard-prefix-net", "acc-guard-prefix"
	before := subnetConfig(network, name)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy: resource.ComposeAggregateTestCheckFunc(
			checkGone(subnetType, subnetPath),
			checkGone(networkType, networkPath),
		),
		Steps: []resource.TestStep{
			{Config: before},
			{
				Config:      strings.Replace(before, "prefix_length    = 24", "prefix_length    = 25", 1),
				PlanOnly:    true,
				ExpectError: refusal("prefix_length", "subnet"),
			},
		},
	})
}

func TestAccReplacement_ClusterReplacementNeedsThePermission(t *testing.T) {
	t.Parallel()
	const name, renamed = "acc-guard-cluster", "acc-guard-cluster-2"
	start := poolStart(1)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(clusterType, clusterPath),
		Steps: []resource.TestStep{
			{Config: clusterConfig(name, start)},
			{
				Config:      clusterConfig(renamed, 1),
				PlanOnly:    true,
				ExpectError: refusal("id", "cluster"),
			},
			{
				// A change the platform makes in place is not refused.
				Config:           strings.Replace(clusterConfig(name, start+1), `"acceptance"`, `"renamed"`, 1),
				ConfigPlanChecks: expect(clusterAddr, plancheck.ResourceActionUpdate),
				Check:            recordTestCheckResourceAttr(clusterAddr, "display_name", "renamed"),
			},
			{
				Config:           permitReplace(t, clusterConfig(renamed, 1), clusterType),
				ConfigPlanChecks: expect(clusterAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(clusterAddr, "id", renamed),
			},
		},
	})
}

// TestAccReplacement_NetworkWithAGeneratedIDChangesInPlace checks an update
// with a token-derived ID. The ID is computed, and Terraform marks it unknown
// on any update before the plan modifiers put the prior value back. The id's
// RequiresReplace sees that unknown first, so a guard that trusted it would
// refuse every in-place change to such a network. A cluster and an instance
// group take their id from configuration, so a network stands in.
func TestAccReplacement_NetworkWithAGeneratedIDChangesInPlace(t *testing.T) {
	t.Parallel()
	config := func(displayName string) string {
		return fmt.Sprintf(`
resource %q "test" {
  create_token = "acc-replacement-in-place"
  display_name = %q
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}
`, networkType, displayName)
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: config("first")},
			{
				Config:           config("second"),
				ConfigPlanChecks: expect(networkAddr, plancheck.ResourceActionUpdate),
				Check:            recordTestCheckResourceAttr(networkAddr, "display_name", "second"),
			},
		},
	})
}

// Growing a pool scales in place. Shrinking one is a replacement, because the
// API scales an instance group up only.
func TestAccReplacement_InstanceGroupShrinkNeedsThePermission(t *testing.T) {
	t.Parallel()
	const name = "acc-guard-hosts"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(instanceGroupType, instanceGroupPath),
		Steps: []resource.TestStep{
			{Config: instanceGroupConfig(name, 1)},
			{
				Config:           instanceGroupConfig(name, 2),
				ConfigPlanChecks: expect(instanceGroupAddr, plancheck.ResourceActionUpdate),
			},
			{
				Config:      instanceGroupConfig(name, 1),
				PlanOnly:    true,
				ExpectError: refusal("node_pool", "instance group"),
			},
			{
				Config:           permitReplace(t, instanceGroupConfig(name, 1), instanceGroupType),
				ConfigPlanChecks: expect(instanceGroupAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(instanceGroupAddr, "node_pool."+accWorkerPool+".size", "1"),
			},
		},
	})
}

func TestAccReplacement_NetworkReplacementNeedsThePermission(t *testing.T) {
	t.Parallel()
	const name = "acc-guard-fabric"
	ib := fmt.Sprintf(`
resource %q "test" {
  id = %q
  infiniband = {
    partition = "training"
  }
}
`, networkType, name)
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{Config: evpnConfig(name, "acceptance")},
			{
				Config:      ib,
				PlanOnly:    true,
				ExpectError: refusal("evpn", "network"),
			},
			{
				Config:           evpnConfig(name, "renamed"),
				ConfigPlanChecks: expect(networkAddr, plancheck.ResourceActionUpdate),
			},
		},
	})
}

func TestAccReplacement_ProjectReplacementNeedsThePermission(t *testing.T) {
	t.Parallel()
	const id, renamed = "acc-guard-project", "acc-guard-project-2"
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(projectType, projectPath),
		Steps: []resource.TestStep{
			{Config: projectConfig(id, "Acceptance", "guarded")},
			{
				Config:      projectConfig(renamed, "Acceptance", "guarded"),
				PlanOnly:    true,
				ExpectError: refusal("id", "project"),
			},
			{
				Config:           projectConfig(id, "Renamed", "guarded"),
				ConfigPlanChecks: expect(projectAddr, plancheck.ResourceActionUpdate),
			},
			{
				Config:           permitReplace(t, projectConfig(renamed, "Renamed", "guarded"), projectType),
				ConfigPlanChecks: expect(projectAddr, plancheck.ResourceActionReplace),
				Check:            recordTestCheckResourceAttr(projectAddr, "id", renamed),
			},
		},
	})
}

// A resource that holds no tenant state is replaced without asking, as
// before: the guard is not a blanket refusal.
func TestAccReplacement_SecurityGroupReplacesWithoutAsking(t *testing.T) {
	t.Parallel()
	config := func(id string) string {
		return fmt.Sprintf(`
resource %q "test" {
  id = %q
  egress {
    action             = "permit"
    protocol           = "any"
    source_prefix      = "0.0.0.0/0"
    destination_prefix = "0.0.0.0/0"
  }
}
`, securityGroupType, id)
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{
			{Config: config("acc-guard-sg")},
			{
				Config:           config("acc-guard-sg-2"),
				ConfigPlanChecks: expect(securityGroupType+".test", plancheck.ResourceActionReplace),
			},
		},
	})
}
