package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func warnFixedOmission(ds *diag.Diagnostics, at path.Path, kind string) {
	ds.AddAttributeWarning(at, "Apply refuses to remove the omitted setting", fixedOmissionDetail(at)+
		" Apply changes nothing on this "+kind+"."+dependentsGoFirst(kind))
}

func fixedOmissionDetail(at path.Path) string {
	return fmt.Sprintf("Removing the setting in `%s` requires replacing the object. Set `allow_replace = true` and run `terraform plan` to review the replacement. "+
		"To keep the object, run "+shellCommands("terraform state show '<address>'")+" for this resource. Copy the value shown in state into the configuration, then run `terraform plan` and apply it.", at)
}

func refuseFixedOmissions(ctx context.Context, req resource.UpdateRequest, ds *diag.Diagnostics, fields ...path.Path) bool {
	if req.Config.Raw.IsNull() {
		return false
	}
	for _, at := range fields {
		if updateOmitsFixedSetting(ctx, req, at) {
			ds.AddAttributeError(at, "The omitted setting needs a replacement",
				"Nothing was sent, and the row stays in state. "+fixedOmissionDetail(at))
		}
	}
	return ds.HasError()
}

func updateOmitsFixedSetting(ctx context.Context, req resource.UpdateRequest, at path.Path) bool {
	in := probeInput{ctx: ctx, req: resource.ModifyPlanRequest{Config: req.Config, State: req.State}, plan: req.Plan}
	if at.Equal(path.Root(nameSSHAccess)) {
		var config, planned, held types.Set
		if !values(in, at, &config, &planned, &held) {
			return false
		}
		_, removed := sshTextBeforeOmissions(ctx, config, planned, held)
		return removed
	}
	var config, planned, held attr.Value
	return values(in, at, &config, &planned, &held) && config.IsNull() &&
		hasKnownValue(held) && !planned.IsUnknown() && !planned.Equal(held)
}

// Restore omitted text for comparison with state so another SSH edit cannot
// use the managed omission path to bypass its usual replacement guard.
func sshTextBeforeOmissions(ctx context.Context, config, planned, held types.Set) (types.Set, bool) {
	if !hasKnownValue(config) || !hasKnownValue(planned) || !hasKnownValue(held) {
		return planned, false
	}
	var want, next, prior []sshUserModel
	if config.ElementsAs(ctx, &want, false).HasError() || planned.ElementsAs(ctx, &next, false).HasError() ||
		held.ElementsAs(ctx, &prior, false).HasError() {
		return planned, false
	}
	configured, byName := sshUsersByName(want), sshUsersByName(prior)
	for i, user := range next {
		name := user.Username.ValueString()
		old, had := byName[name]
		c, named := configured[name]
		if !had || !named {
			continue
		}
		next[i].Sudo = restoreOmittedSSHText(c.Sudo, user.Sudo, old.Sudo)
		next[i].DisplayName = restoreOmittedSSHText(c.DisplayName, user.DisplayName, old.DisplayName)
	}
	out, ds := types.SetValueFrom(ctx, sshUserObjectType(), next)
	return out, !ds.HasError() && !out.Equal(planned)
}

func restoreOmittedSSHText(configured, planned, held types.String) types.String {
	if configured.IsNull() && planned.IsNull() && held.ValueString() != "" {
		return held
	}
	return planned
}
