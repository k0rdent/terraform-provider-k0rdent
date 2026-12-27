package acceptance

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func taggedKindConfigs(tags string) map[string]string {
	config := func(kind, fields string) string {
		return formatHCL(fmt.Sprintf("resource %q \"test\" {\n  id   = \"acc-null-tag\"\n  tags = %s\n%s}\n", kind, tags, fields))
	}
	return map[string]string{
		"cluster":        config(clusterType, fmt.Sprintf("  cluster_type = %q\n", clusterTypeRef)),
		"network":        config(networkType, nullTagFabric),
		"security-group": config(securityGroupType, ""),
		"vpc-peering": config(peeringType, "  vpc = \"vpc-inference\"\n  remote_vpc = \"/v1/regions/"+accRegion+
			"/projects/other/networking/vpcs/vpc-inference\"\n"),
	}
}

const nullTagFabric = "  evpn = {\n    service_type = \"l3vpn\"\n    vlan_id = \"auto\"\n  }\n"

// A null tag value is refused at plan, with its key, not by a conversion error
// at apply.
func TestAccTags_NullValueRefusedAtPlan(t *testing.T) {
	t.Parallel()
	configs := taggedKindConfigs(`{ team = null }`)
	configs["default_tags"] = withDefaultTags(`{ team = null }`) + taggedKindConfigs("null")["network"]
	for name, config := range configs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			accTest(t, resource.TestCase{
				ProtoV6ProviderFactories: protoV6,
				Steps: []resource.TestStep{{
					Config: config, PlanOnly: true,
					ExpectError: regexp.MustCompile(`(?s)Null tag value.*Tag "team" is\s+null`),
				}},
			})
		})
	}
}

// A tag value no plan can know still applies, and one that turns out null gets
// the same refusal before anything is sent.
func TestAccTags_ValueKnownOnlyAtApply(t *testing.T) {
	t.Parallel()
	const name = "acc-late-tag"
	config := func(run, value string) string {
		return fmt.Sprintf("resource \"terraform_data\" \"run\" {\n  input = %q\n}\n", run) + taggedNetworkConfig(name, "{}", `{ team = `+value+` }`)
	}
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		CheckDestroy:             checkGone(networkType, networkPath),
		Steps: []resource.TestStep{
			{
				Config: config("ml", "terraform_data.run.output"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectUnknownValue(networkAddr, tfjsonpath.New("tags_all")),
				}},
				Check: recordTestCheckResourceAttr(networkAddr, "tags.team", "ml"),
			},
			{
				Config:      config("none", `terraform_data.run.output == "none" ? null : "ml"`),
				ExpectError: regexp.MustCompile(`Null tag value`),
			},
			{
				Config: config("ml", "terraform_data.run.output"),
				Check:  checkPlatformTags(networkAddr, networkPath, map[string]string{"team": "ml"}),
			},
		},
	})
}
