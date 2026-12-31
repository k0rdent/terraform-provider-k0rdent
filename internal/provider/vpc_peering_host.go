package provider

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

// otherAPIHost refuses an absolute VPC URL on another host than the provider's
// endpoint. The create sends only the path, which can name another VPC here.
func (m *Meta) otherAPIHost(remote string) createRefusal {
	if m == nil || m.Endpoint == "" {
		return createRefusal{}
	}
	own, ok := absoluteURL(m.Endpoint)
	named, absolute := absoluteURL(remote)
	if !ok || !absolute || hostAndPort(named) == hostAndPort(own) {
		return createRefusal{}
	}
	ref, ok := vpcref.ParseReference(remote)
	if !ok {
		return createRefusal{}
	}
	return createRefusal{"The remote VPC's URL is on another host", fmt.Sprintf("`%[1]s` names a VPC on %[2]q, and this provider's "+
		"`endpoint` is on %[3]q. If you mean the VPC at the same path on %[3]q, set `%[1]s` to the path alone:\n\n"+
		"    %[1]s = %[4]q", nameRemoteVPC, named.Host, own.Host, ref.APIPath())}
}

// hostAndPort leaves out a default port, so that http and https name one host.
func hostAndPort(u *url.URL) string {
	port := u.Port()
	if u.Scheme == "https" && port == "443" || u.Scheme == "http" && port == "80" {
		port = ""
	}
	return strings.ToLower(u.Hostname()) + ":" + port
}

// planRemoteVPCHost only warns, because `terraform destroy` makes this plan
// first, and the apply refuses. A replacement gets its warning from
// sameDirection, or here if the URL isn't known yet. A change in place sends
// nothing, so it can name any host.
func (r *vpcPeeringResource) planRemoteVPCHost(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return
	}
	if !req.State.Raw.IsNull() {
		warnUncheckedRemoteVPC(ctx, resp)
		return
	}
	remote, known := knownPlanString(ctx, resp.Plan, nameRemoteVPC)
	if !known {
		return
	}
	if why := r.meta.otherAPIHost(remote); !why.none() {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameRemoteVPC), why.Summary,
			redactDiagnosticText("Apply refuses this peering and sends nothing for it. "+why.Detail))
	}
}

// warnUncheckedRemoteVPC covers a peering that is replaced because its
// remote_vpc is unknown. The delete comes first and can't check the new URL.
// It advises against -target: if the remote VPC is replaced too, applying that
// alone keeps the old peering, and no later plan shows a change.
func warnUncheckedRemoteVPC(ctx context.Context, resp *resource.ModifyPlanResponse) {
	var remote types.String
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(nameRemoteVPC), &remote)...)
	if resp.Diagnostics.HasError() || !remote.IsUnknown() {
		return
	}
	resp.Diagnostics.AddAttributeWarning(path.Root(nameRemoteVPC), "The peering is deleted before its new remote VPC can be checked",
		fmt.Sprintf("`%[1]s` isn't known until apply, so this plan replaces the peering. Unless `create_before_destroy` is set, the apply "+
			"deletes the peering first. If `%[1]s` then turns out to be a URL on another host than the provider's `endpoint`, the "+
			"create is refused, and no peering is left until you correct `%[1]s` and apply again. A VPC ID or a path has no host "+
			"and isn't refused for this.\n\n"+
			"If you want the changes this plan shows, apply them together:\n\n"+
			"    terraform apply\n\n"+
			"Don't use `-target` to apply only what `%[1]s` comes from. If that replaces the remote VPC under the same ID, the old "+
			"peering stays, and the next plan shows no change for it.", nameRemoteVPC))
}

// refuseRemoteVPCHost refuses a create that names another host.
func (r *vpcPeeringResource) refuseRemoteVPCHost(remote string, diags *diag.Diagnostics) bool {
	why := r.meta.otherAPIHost(remote)
	if why.none() {
		return false
	}
	diags.AddAttributeError(path.Root(nameRemoteVPC), why.Summary, redactDiagnosticText("Nothing was sent. "+why.Detail))
	return true
}
