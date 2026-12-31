package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var sshAccessRecordedKey = privateKey[bool]{"ssh_access_recorded", "the recorded SSH access"}

func recordSSHAccess(ctx context.Context, private privateWriter) diag.Diagnostics {
	return sshAccessRecordedKey.set(ctx, private, true)
}

func sshAccessRecorded(ctx context.Context, private privateState) bool {
	recorded, _ := sshAccessRecordedKey.get(ctx, private)
	return recorded
}

func noSSHUsers(v types.Set) bool {
	return v.IsNull() || (!v.IsUnknown() && len(v.Elements()) == 0)
}

func clusterSSHAccessRequiresReplace(ctx context.Context, req planmodifier.SetRequest, resp *setplanmodifier.RequiresReplaceIfFuncResponse) {
	if isAdoptOnly(ctx, req.Config) || noSSHUsers(req.PlanValue) && wasReleased(ctx, req.Private) {
		return
	}
	if keysOnlyMoved(ctx, req, &resp.Diagnostics) {
		return
	}
	resp.RequiresReplace = sshAccessRecorded(ctx, req.Private) &&
		(!noSSHUsers(req.PlanValue) || !noSSHUsers(req.StateValue)) &&
		!deferSSHTextOmission(ctx, req, &resp.Diagnostics, nameCluster)
}

func warnUnrecordedSSHAccess(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || sshAccessRecorded(ctx, req.Private) {
		return
	}
	unrecordedSSHAccessWarning(ctx, req.State, req.Plan, &resp.Diagnostics)
}

func unrecordedSSHAccessWarning(ctx context.Context, state tfsdk.State, plan tfsdk.Plan, diags *diag.Diagnostics) {
	var planned, prior types.Set
	if plan.GetAttribute(ctx, path.Root(nameSSHAccess), &planned).HasError() ||
		state.GetAttribute(ctx, path.Root(nameSSHAccess), &prior).HasError() || planned.Equal(prior) ||
		(noSSHUsers(planned) && noSSHUsers(prior)) {
		return
	}
	var id types.String
	_ = state.GetAttribute(ctx, path.Root("id"), &id)
	diags.AddWarning(
		redactDiagnosticText(fmt.Sprintf("`ssh_access` on %s is recorded, not sent", id.ValueString())),
		"The platform takes `ssh_access` only when it creates a cluster. This landscape doesn't report "+
			"a cluster's SSH users, and this cluster was imported, or created by an earlier version of the "+
			"provider, so state has no record of the users its nodes were made with. The apply records the "+
			"configured value and sends nothing, and the nodes keep whatever users they have.\n\nTo put "+
			"these users on the nodes, replace the cluster: set `allow_replace = true`, run "+shellCommands("terraform apply -replace='<address>'", ", then remove `allow_replace`.")+" That deletes it and creates it again.")
}

func clusterSSHAccessState(prior types.Set) types.Set {
	if prior.ElementType(context.Background()) == nil {
		return types.SetNull(sshUserObjectType())
	}
	return prior
}

type sshAccessScope struct{ Client cluster.SSHAccessReader }

func (m *Meta) sshAccessScope() sshAccessScope {
	return sshAccessScope{Client: cluster.SSHAccessReader{Wire: m.Client.ClientInterface}}
}

func sshAccessRouteMissing(err error) bool {
	answer, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || answer.Operation != "listClusterSshAccess" {
		return false
	}
	status := answer.StatusCode
	return status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented
}

func (r *clusterResource) readSSHAccess(ctx context.Context, target clusterTarget, id string, prior types.Set) (types.Set, bool, diag.Diagnostics) {
	prior = clusterSSHAccessState(prior)
	users, err := r.meta.sshAccessScope().Client.ListClusterSshAccess(ctx, target.region, target.project, id)
	if err == nil {
		v, diags := sshAccessState(ctx, &users, prior)
		return v, !diags.HasError(), diags
	}
	if sshAccessRouteMissing(err) {
		return prior, false, nil
	}
	var failed, diags diag.Diagnostics
	addTypedAPIError(&failed, "read the cluster's SSH access", err)
	for _, d := range failed.Errors() {
		diags.AddWarning(d.Summary(), d.Detail()+"\n\nState keeps the `ssh_access` it held. A read that "+
			"succeeds replaces it with what the platform reports.")
	}
	return prior, false, diags
}

func warnKeptTakeoverSSHUsers(ctx context.Context, access types.Set, ds *diag.Diagnostics) {
	if noSSHUsers(access) || access.IsUnknown() {
		return
	}
	var users []sshUserModel
	if access.ElementsAs(ctx, &users, false).HasError() {
		return
	}
	ds.AddAttributeWarning(path.Root(nameSSHAccess), "The takeover keeps the cluster's SSH users",
		redactDiagnosticText(fmt.Sprintf("The configuration leaves out `ssh_access`. The cluster keeps these users: %s.",
			quoteEach(sortedKeys(sshUsersByName(users))))))
}
