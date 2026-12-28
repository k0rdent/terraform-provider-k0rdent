package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// refusePlatformOwned rejects attribute changes. The delete phase rejects
// replacements requested without an attribute change, such as `-replace`.
// During planning, the provider can't distinguish these from the preliminary
// plan for `terraform destroy`.
func refusePlatformOwned(ctx context.Context, attribute, owned string, sent []string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	value, ok := platformOwner(ctx, attribute, owned, req.State)
	if !ok {
		return
	}
	replacing, known := plannedReplacements(ctx, req, resp)
	var changed []string
	for _, r := range replacing {
		changed = append(changed, "`"+r.path.String()+"`")
	}
	var plan, prior map[string]tftypes.Value
	readable := known && resp.Plan.Raw.As(&plan) == nil && req.State.Raw.As(&prior) == nil
	for _, name := range sent {
		if readable && !plan[name].Equal(prior[name]) {
			changed = append(changed, "`"+name+"`")
		}
	}
	if readable && len(changed) == 0 {
		return
	}
	what, undo := "it", "undo the change"
	switch n := len(changed); {
	case n == 1:
		what, undo = changed[0], "undo that change"
	case n > 1:
		what, undo = strings.Join(changed[:n-1], ", ")+" and "+changed[n-1], "undo those changes"
	}
	resp.Diagnostics.AddError(
		"This object is owned by the platform, not by the tenant",
		fmt.Sprintf("`%s` is %q, which means the platform provisioned this object and the tenant "+
			"API rejects any write to it. This plan would change %s, so the plan is refused and "+
			"nothing's changed.\n\n"+
			"To keep managing it here, %s in the configuration. To stop managing it, "+
			"remove its block from the configuration and run `terraform state rm` with its address.\n\n"+
			"`terraform destroy` plans first, so while the change is in the configuration it fails "+
			"here too. If you're destroying the whole configuration, run `terraform destroy "+
			"-refresh=false` instead. It removes this object from state, leaves it on the platform, "+
			"and destroys the rest as usual.",
			attribute, value, what, undo),
	)
}
