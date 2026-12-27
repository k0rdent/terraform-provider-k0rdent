package acceptance

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

// v1.3.0-dev.4 locks a project to one region, and refuses every
// project-scoped request in another with a 409 PROJECT_REGION_MISMATCH that
// doesn't name the project's region. The tests ask for `demo`, in us-texas-1,
// or for a landscape's project in another region, in the run's own.

// A create the provider can tell is in the wrong region stops at plan, naming
// the project's region.
func TestAccScope_CreateInAnotherRegionThanItsProjectStopsAtPlan(t *testing.T) {
	t.Parallel()
	asked, project, home := regionMismatch()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
resource %q "test" {
  id      = "acc-wrong-region"
  region  = "`+asked+`"
  project = "`+project+`"
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}
`, networkType),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)isn't its project's.*"` + project + `" is in region "` + home + `"`),
		}},
	})
}

// A read the platform refuses as a region mismatch says which region the
// project is in and what to set.
func TestAccScope_RegionMismatchNamesTheProjectsRegion(t *testing.T) {
	t.Parallel()
	asked, project, home := regionMismatch()
	accTest(t, resource.TestCase{
		ProtoV6ProviderFactories: protoV6,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
data %q "elsewhere" {
  region  = "`+asked+`"
  project = "`+project+`"
}
`, networksType),
			ExpectError: regexp.MustCompile(`(?s)PROJECT_REGION_MISMATCH.*"` + project + `" is in region "` + home + `".*set\s+` + "`region`"),
		}},
	})
}
