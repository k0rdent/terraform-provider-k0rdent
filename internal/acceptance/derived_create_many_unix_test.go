//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// TestAccGeneratedCreate_UniqueTokensApplyTogether replays overlapping
// Probe steps of formal/CreateReservation.tla through the CLI: one `apply` plans
// several creates with unique tokens, then replans them at once.
func TestAccGeneratedCreate_UniqueTokensApplyTogether(t *testing.T) {
	fakeOnly(t, "it creates several derived-ID networks against the fake")
	t.Parallel()
	for round := range 5 {
		t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
			c := newCLIRun(t)
			c.write(string(hclwrite.Format([]byte(fmt.Sprintf(`provider %q {}
resource %q "many" {
  count = 10
  display_name = "acc-unique-%d-${count.index}"
  create_token = "acc-unique-%d-${count.index}"
%s}
`, provider.ProviderTypeName, networkType, round, round, generatedNetworkFabric)))))
			c.destroyOnCleanup()
			out, code := c.runCode("apply", "-auto-approve", "-no-color")
			if code != 0 {
				t.Errorf("apply exited %d with %d duplicate refusals for unique tokens:\n%.1500s", code, strings.Count(out, "Error: Duplicate create token"), out[max(0, strings.Index(out, "Error:")):])
			}
		})
	}
}
