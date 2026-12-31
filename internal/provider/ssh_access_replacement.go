package provider

import (
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func sshAccessRequiresReplace(ctx context.Context, req planmodifier.SetRequest, resp *setplanmodifier.RequiresReplaceIfFuncResponse) {
	if keysOnlyMoved(ctx, req, &resp.Diagnostics) || deferSSHTextOmission(ctx, req, &resp.Diagnostics, nameInstanceGroup) {
		return
	}
	none := req.ConfigValue.IsNull() || (!req.ConfigValue.IsUnknown() && len(req.ConfigValue.Elements()) == 0)
	resp.RequiresReplace = !none || !wasReleased(ctx, req.Private)
}

func deferSSHTextOmission(ctx context.Context, req planmodifier.SetRequest, ds *diag.Diagnostics, kind string) bool {
	if req.Config.Raw.IsNull() || replacementAllowed(ctx, req.Config) {
		return false
	}
	restored, removed := sshTextBeforeOmissions(ctx, req.ConfigValue, req.PlanValue, req.StateValue)
	if !removed {
		return false
	}
	req.PlanValue = restored
	if !restored.Equal(req.StateValue) && !keysOnlyMoved(ctx, req, ds) {
		return false
	}
	warnFixedOmission(ds, req.Path, kind)
	return true
}

func keysUnknown(keys types.List) bool {
	return keys.IsUnknown() || slices.ContainsFunc(keys.Elements(), attr.Value.IsUnknown)
}

func keysOnlyMoved(ctx context.Context, req planmodifier.SetRequest, diags *diag.Diagnostics) bool {
	writeOnly, unknown, d := configuredWriteOnlyKeys(ctx, req.Config)
	if d.HasError() || unknown {
		return false
	}
	return keysMoved(ctx, req.StateValue, req.PlanValue, writeOnly, loadFingerprints(ctx, req.Private), diags)
}

func keysMoved(ctx context.Context, state, plan types.Set, writeOnly, madeWith map[string][]string, diags *diag.Diagnostics) bool {
	if !hasKnownValue(state) || !hasKnownValue(plan) || state.Equal(plan) {
		return false
	}
	var held, planned []sshUserModel
	if state.ElementsAs(ctx, &held, false).HasError() || plan.ElementsAs(ctx, &planned, false).HasError() ||
		len(held) != len(planned) {
		return false
	}
	byName := sshUsersByName(held)
	for _, p := range planned {
		name := p.Username.ValueString()
		h, ok := byName[name]
		_, checked := madeWith[name]
		if !ok || !sameSSHUserForKeyMove(h, p, checked) {
			return false
		}
		// Each held user once, so a duplicate username can't replace a dropped one.
		delete(byName, name)
		if h.SSHPublicKeys.Equal(p.SSHPublicKeys) {
			continue
		}
		if !sshKeysMatchMove(ctx, h, p, writeOnly, madeWith, diags) {
			return false
		}
	}
	return true
}

func sameSSHUserForKeyMove(held, planned sshUserModel, checked bool) bool {
	blocked := !checked && planned.Credentials.IsUnknown()
	return sameText(held.Sudo, planned.Sudo) && sameText(held.DisplayName, planned.DisplayName) &&
		(blocked || !planned.Credentials.IsUnknown() && held.Credentials.Equal(planned.Credentials))
}

// sameText treats null and "" as equivalent. The platform stores neither value
// and omits the field from its response.
func sameText(a, b types.String) bool {
	return !a.IsUnknown() && !b.IsUnknown() && a.ValueString() == b.ValueString()
}

func sshKeysMatchMove(ctx context.Context, held, planned sshUserModel, writeOnly, madeWith map[string][]string, diags *diag.Diagnostics) bool {
	name := planned.Username.ValueString()
	have, known := madeWith[name]
	heldUnknown := keysUnknown(held.SSHPublicKeys)
	if !known && !heldUnknown && len(held.SSHPublicKeys.Elements()) > 0 {
		var keys []string
		diags.Append(held.SSHPublicKeys.ElementsAs(ctx, &keys, false)...)
		have, known = fingerprintList(keys), true
	}
	if keysUnknown(planned.SSHPublicKeys) || heldUnknown {
		return !known
	}
	want, supplied := writeOnly[name]
	if supplied && want == nil {
		return false
	}
	if !supplied {
		diags.Append(planned.SSHPublicKeys.ElementsAs(ctx, &want, false)...)
	}
	return len(want) == 0 || !known || sameFingerprints(fingerprintList(want), have)
}
