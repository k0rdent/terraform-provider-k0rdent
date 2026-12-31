package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// Terraform can plan the create at a new address before or after it reads the
// marked row at the old one. The plan warns once either way.
func TestDoubtIsWarnedOfInEitherOrder(t *testing.T) {
	t.Parallel()
	for name, markedFirst := range map[string]bool{"marked row first": true, "create first": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := &clusterResource{}
			r.meta = &Meta{}
			known := &r.meta.doubtful
			var diags diag.Diagnostics
			if markedFirst {
				known.mark("uid", failedState)
			}
			known.planUnwarned("uid", failedState)
			r.warnOfDoubt("uid", "a-cluster", &diags)
			known.mark("uid", failedState)
			known.mark("another", failedState)
			r.warnOfDoubt("another", "another-cluster", &diags)
			r.warnOfDoubt("uid", "a-cluster", &diags)
			if diags.WarningsCount() != 1 || diags.HasError() {
				t.Fatalf("got %v, want one warning", diags)
			}
		})
	}
}
