package provider

import (
	"context"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// plannedCreate is a create whose object can be there already.
type plannedCreate struct {
	plan   tfsdk.Plan
	config tfsdk.Config
	// first is set in the first plan of a replacement. A computed setting that
	// the configuration leaves out has the old row's value there.
	first bool
	// open is set once something couldn't be compared, because this plan doesn't
	// know it yet. users is set once the SSH users were compared.
	open, users bool
	// releases has the pool of each host that the takeover would release.
	releases map[string]string
}

// decided leaves out the settings that this plan can't compare.
func (p *plannedCreate) decided(ctx context.Context, settings ...fixedSetting) []fixedSetting {
	return slices.DeleteFunc(settings, func(s fixedSetting) bool { return !p.decides(ctx, s.at) })
}

func (p *plannedCreate) decides(ctx context.Context, at path.Path) bool {
	var planned, configured attr.Value
	if p.plan.GetAttribute(ctx, at, &planned).HasError() || p.config.GetAttribute(ctx, at, &configured).HasError() {
		p.open = true
		return false
	}
	if configured.IsNull() {
		// The platform chooses what the configuration leaves out.
		return !planned.IsUnknown() && (!p.first || planned.IsNull())
	}
	raw, err := configured.ToTerraformValue(ctx)
	if err != nil || !raw.IsFullyKnown() || planned.IsUnknown() {
		p.open = true
		return false
	}
	return true
}

// sshUsers are the SSH users the create would send. It's false while one isn't
// known, and for a configuration without `ssh_access`.
func (p *plannedCreate) sshUsers(ctx context.Context, access types.Set) ([]k0rdent.SshUser, bool) {
	if access.IsNull() || !p.decides(ctx, path.Root(nameSSHAccess)) || !p.decides(ctx, path.Root(nameSSHPublicKeysWO)) {
		return nil, false
	}
	writeOnly, _, ds := configuredWriteOnlyKeys(ctx, p.config)
	sent, d := sshAccessRequest(ctx, access, writeOnly)
	ds.Append(d...)
	if ds.HasError() {
		p.open = true
		return nil, false
	}
	p.users = true
	return derefOrNil(sent), true
}
