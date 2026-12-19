package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func isLifecycleConflict(e *k0rdent.APIError) bool {
	return e.StatusCode == http.StatusConflict && onlyReasons(e, conflictInUse, conflictState)
}

func scaleAdvice(err error, blocked string) string {
	var e *k0rdent.APIError
	errors.As(err, &e)
	switch {
	case isWriteInFlight(err):
		return "The timeout ran out while a scale request was on its way, so the platform may have " +
			"admitted it. Run `terraform apply -refresh-only` before applying again."
	case e == nil:
		return ""
	case e.StatusCode == http.StatusServiceUnavailable:
		return "The platform kept answering 503 to the scale, and its message above says why. Some of " +
			"these clear on their own and some need an operator. Nothing was scaled. Apply again later, " +
			"and quote the request id if it persists."
	case isRefusedUntilTimeout(err):
		return "The platform was still refusing the scale when the `update` timeout ran out: another " +
			"operation on the group was in flight, or its quota accounting had not settled. Nothing was " +
			"scaled. Apply again, or raise the timeout."
	case blocked != "":
		return fmt.Sprintf("The instance group is %s, and the platform scales only an active group, "+
			"so waiting would not help.", blocked)
	case e.HasReason("QUOTA_EXCEEDED"):
		return quotaAdvice(quotaRefusals(e))
	case e.HasReason("POOL_COUNT_MISMATCH"):
		return "A pool's desired size disagrees with the hosts it holds, usually after a scale that " +
			"failed, and the platform will not scale it until that is corrected. The message above names " +
			"the number it holds. The correction is a scale naming exactly that number, which provisions " +
			"nothing. This provider does not send it, because a size below the one in state plans a " +
			"replacement. Send it outside Terraform, run `terraform apply -refresh-only`, then apply again."
	case e.HasReason("POOL_EMPTY"):
		return "The pool holds no hosts, and the platform cannot grow an empty pool yet: a scale extends " +
			"the pool's existing reservation, and an empty pool has none. Replacing the group with " +
			"`terraform apply -replace` provisions it at the configured size, along with every other pool."
	case e.HasReason("POOL_HOSTS_NOT_PROVISIONED"):
		return "A host in the pool has not finished provisioning, and the platform scales a pool only " +
			"once every host it holds has. Apply again when it finishes. A host that cannot recover has to " +
			"be removed from the pool's reservation first."
	case e.HasReason("RESERVATION_RELEASED"):
		return "The pool's reservation was released, so it holds no hosts and can never grow. The " +
			"platform's answer is a new instance group: replace this one with `terraform apply -replace`."
	case e.HasReason("RESERVATION_DRIFTED"):
		return "The compute and infrastructure services disagree about this pool's reservation, and " +
			"nothing was changed. This clears once they agree again. If it does not, an administrator has " +
			"to reconcile them, and the request id is what to quote."
	}
	return ""
}

func quotaAdvice(refusals []quotaRefusal) string {
	const unchanged = " Applying again unchanged gets the same answer."
	if len(refusals) == 0 {
		return "The scale does not fit the quota. Grow the pools by less, free capacity, or have the limit raised." +
			unchanged
	}
	tightest := refusals[0]
	for _, q := range refusals[1:] {
		if q.Admissible < tightest.Admissible {
			tightest = q
		}
	}
	room := "free capacity in the organization or the project, or have the binding limit raised."
	if tightest.BindingScope != "" {
		room = "free capacity under the " + tightest.BindingScope + " limit, or have it raised."
	}
	const increases = "Requested and admissible are increases summed across the pools this apply grows, " +
		"not target sizes. "
	if tightest.Admissible <= 0 {
		return increases + "No increase fits: " + room + unchanged
	}
	hosts := "hosts"
	if tightest.Admissible == 1 {
		hosts = "host"
	}
	return increases + fmt.Sprintf("Grow them by at most %d %s in total, or %s", tightest.Admissible, hosts, room) +
		unchanged
}

func (r *instanceGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at instanceGroupModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteInstanceGroupRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, func(t clusterTarget, at instanceGroupModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return sdkHTTPResult(r.meta.instanceGroupScope().Client.DeleteInstanceGroup(ctx, t.region, t.project, at.ID.ValueString()))
		}
	})
}

func (r *instanceGroupResource) ops() scopedOps[instanceGroupModel, instancegroup.Group] {
	return scopedOps[instanceGroupModel, instancegroup.Group]{
		meta: r.meta, states: instanceGroupStates,
		reader: func(t clusterTarget, at instanceGroupModel) stateRead[instancegroup.Group] {
			return r.reader(t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
		resumeRead: func(ctx context.Context, t clusterTarget, at, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
			return r.readAfterCreate(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func (m instanceGroupModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), cmp.Or(m.uid, m.UID.ValueString()), m.State, m.Timeouts}
}

func (r *instanceGroupResource) read(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
	return r.readVPC(ctx, target, id, prior, false)
}

func (r *instanceGroupResource) readAfterCreate(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
	return r.readVPC(ctx, target, id, prior, true)
}

func (r *instanceGroupResource) readVPC(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel, waitVPC bool) (instanceGroupModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, instanceGroupKind, r.reader(target, id))
	if got == nil {
		return instanceGroupModel{}, false, diags
	}
	out, d := instanceGroupState(ctx, *got, prior)
	diags.Append(d...)
	out.VPC = types.StringNull()
	if uid := out.UID.ValueString(); uid != "" {
		if waitVPC && got.State != nil && *got.State == k0rdent.InstanceGroupStateActive {
			out.VPC, d = r.vpcAfterCreate(ctx, target, *got, uid)
		} else {
			out.VPC, d = ownedVPC(ctx, r.meta, target, k0rdent.VPCOwnerKindInstanceGroup, uid)
		}
		diags.Append(d...)
	}
	if !diags.HasError() {
		out.VPC = holdVPCThroughTeardown(r.meta, target, releasedInputs(instanceGroupStates, *got), out.VPC, prior.VPC)
	}
	if !diags.HasError() && prior.ClusterType.IsNull() {
		out.ClusterType = importedClusterTypeRef(ctx, r.meta, target.region, out.ClusterType)
	}
	out.uid = out.UID.ValueString()
	return out, true, diags
}

func (r *instanceGroupResource) vpcAfterCreate(ctx context.Context, target clusterTarget, group instancegroup.Group, uid string) (types.String, diag.Diagnostics) {
	out, diags := ownedVPC(ctx, r.meta, target, k0rdent.VPCOwnerKindInstanceGroup, uid)
	if diags.HasError() || !out.IsNull() || r.meta.Wait.OwnedVPCWindow <= 0 {
		return out, diags
	}

	expected, d := r.typeDeclaresVPCs(ctx, target.region, group)
	diags.Append(d...)
	if !expected {
		return out, diags
	}
	out, d = ownedVPCAfterCreate(ctx, r.meta, target, instanceGroupKind, group.Id, k0rdent.VPCOwnerKindInstanceGroup, uid)
	diags.Append(d...)
	return out, diags
}

func (r *instanceGroupResource) typeDeclaresVPCs(ctx context.Context, region string, group instancegroup.Group) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	warn := func(failed diag.Diagnostics) (bool, diag.Diagnostics) {
		detail := fmt.Sprintf("The instance group %q settled, but its bound ClusterType version couldn't be read, "+
			"so whether it owns a VPC couldn't be confirmed. The instance group is ready to use, and state keeps it "+
			"with `vpc` null after one lookup. Run apply again: it reads the VPC's id and creates anything that uses `vpc`.", group.Id)
		for _, e := range failed.Errors() {
			detail += "\n\n" + e.Summary() + "\n\n" + e.Detail()
		}
		diags.AddWarning("The instance group's VPC couldn't be confirmed", detail)
		return false, diags
	}

	typeID, versionID := refTypeAndVersion(group.ClusterType)
	id, err := uuid.Parse(versionID)
	if typeID == "" || err != nil {
		return warn(diags)
	}
	got, err := r.meta.clusterTypeScope().Client.GetClusterTypeVersion(ctx, region, typeID, id)
	if err != nil {
		var failed diag.Diagnostics
		addWaitError(&failed, "Could not read the instance group's version of the cluster type", err)
		return warn(failed)
	}
	return len(got.NetworkSchema.Vpcs) > 0, diags
}

func instanceGroupSummary(g instancegroup.Group) instanceGroupModel {
	return instanceGroupModel{
		ID:                  types.StringValue(g.Id),
		SelfLink:            stringOrNull(g.SelfLink),
		UID:                 uidValue(g.Uid),
		ClusterTypeResolved: types.StringValue(g.ClusterType),
		State:               enumOrNull(g.State),
	}
}

func instanceGroupStateFrom(ctx context.Context, g k0rdent.InstanceGroup, prior instanceGroupModel) (instanceGroupModel, diag.Diagnostics) {
	return instanceGroupState(ctx, instancegroup.FromWire(g), prior)
}

func instanceGroupState(ctx context.Context, g instancegroup.Group, prior instanceGroupModel) (instanceGroupModel, diag.Diagnostics) {
	var diags diag.Diagnostics

	md := prior.metadata().read(metadataAnswer{DisplayName: g.DisplayName, Description: g.Description})
	out := instanceGroupSummary(g)
	out.Region, out.Project, out.Timeouts = prior.Region, prior.Project, prior.Timeouts
	out.DisplayName, out.Description = md.DisplayName, md.Description
	out.SSHPublicKeysWO = types.MapNull(types.ListType{ElemType: types.StringType})
	sshAccess, d := sshAccessState(ctx, g.SshAccess, prior.SSHAccess)
	diags.Append(d...)
	out.SSHAccess, out.SSHAccessHeld = heldThroughTeardown(releasedInputs(instanceGroupStates, g),
		g.SshAccess == nil || len(*g.SshAccess) == 0, sshAccess, prior.SSHAccess)
	if out.SSHAccessHeld && out.State.ValueString() == string(k0rdent.InstanceGroupStateFailed) {
		diags.AddWarning(
			"The platform reports no SSH users on this failed instance group",
			fmt.Sprintf("%q is `failed` and the platform answers no SSH users for it, which is what a "+
				"delete whose teardown failed leaves. State keeps the configured `ssh_access` so a "+
				"destroy can run again. If the group is meant to stay, only the platform's record of "+
				"those users is gone: SSH access is set when a host is provisioned and isn't removed "+
				"from a running one, so its hosts may still take their keys. To revoke them, destroy "+
				"the group or replace it with `terraform apply -replace`. Removing `ssh_access` from "+
				"the configuration only records that state has none, and changes nothing on the hosts.", out.ID.ValueString()),
		)
	}

	out.ClusterType = out.ClusterTypeResolved
	if configured := prior.ClusterType.ValueString(); configured != "" &&
		clusterTypeRefEquivalent(configured, out.ClusterTypeResolved.ValueString()) != refMismatch {
		out.ClusterType = prior.ClusterType
	}

	sizes := g.DesiredPoolSizes()
	keepKnown := !prior.NodePool.IsNull() && !prior.NodePool.IsUnknown()
	if sizes == nil && keepKnown {
		out.NodePool = prior.NodePool
		diags.AddWarning(
			"The platform did not report the node pools",
			fmt.Sprintf("`getInstanceGroup` returned %q with no `nodePools`. The known pools "+
				"are kept in state.", out.ID.ValueString()),
		)
		return out, diags
	}
	// The platform creates every pool on the ClusterType, so only the pools state holds are kept. An import takes all.
	known := prior.NodePool.Elements()
	pools := map[string]instanceGroupPoolModel{}
	for name, size := range sizes {
		if _, ok := known[name]; ok || !keepKnown {
			pools[name] = instanceGroupPoolModel{Size: types.Int64Value(size)}
		}
	}

	m, d := types.MapValueFrom(ctx, instanceGroupPoolObjectType(), pools)
	diags.Append(d...)
	out.NodePool = m

	return out, diags
}

func (r *instanceGroupResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return instanceGroupStates.awaitSettled(ctx, r.meta.Wait, what, r.reader(target, id))
}

func (r *instanceGroupResource) reader(target clusterTarget, id string) stateRead[instancegroup.Group] {
	return func(ctx context.Context) (*instancegroup.Group, *http.Response, []byte, error) {
		return sdkResult(r.meta.instanceGroupScope().Client.GetInstanceGroup(ctx, target.region, target.project, id, nil))
	}
}

var instanceGroupStates = stateKind[instancegroup.Group]{
	name:     instanceGroupKind,
	resource: instanceGroupResourceSuffix,
	uid:      func(g instancegroup.Group) string { return uidOf(g.Uid) },
	long:     true,
	deleting: string(k0rdent.InstanceGroupStateDeleting),
	// A delete of a creating group cancels the create, so only an updating one is waited out.
	busy: []string{string(k0rdent.InstanceGroupStateUpdating)},
	released: []string{string(k0rdent.InstanceGroupStateDeleting), string(k0rdent.InstanceGroupStateFailed),
		string(k0rdent.InstanceGroupStateDeleted)},
	state: func(g instancegroup.Group) (string, bool) {
		if g.State == nil {
			return "", false
		}
		return string(*g.State), true
	},
	detail: func(g instancegroup.Group) string {
		return stateDetail(g.StateMessage, reasonString(g.StateReason))
	},
	reason: func(g instancegroup.Group) string { return reasonString(g.StateReason) },
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			// active can carry the reason an earlier scale failed, which doesn't fail the wait.
			string(k0rdent.InstanceGroupStateActive):   {verdict: settled},
			string(k0rdent.InstanceGroupStateCreating): {verdict: keepWaiting},
			string(k0rdent.InstanceGroupStateUpdating): {verdict: keepWaiting},
			string(k0rdent.InstanceGroupStateDeleting): {verdict: keepWaiting},
			string(k0rdent.InstanceGroupStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.InstanceGroupStateDeleted):  {verdict: failsTerminally},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.InstanceGroupStateDeleted):  {verdict: settled},
			string(k0rdent.InstanceGroupStateDeleting): {verdict: keepWaiting},
			// A delete that cancels a create reads creating, then briefly failed, then 404.
			string(k0rdent.InstanceGroupStateCreating): {verdict: keepWaiting},
			// A failed teardown stays failed, so failed is tolerated only for the provisional window.
			string(k0rdent.InstanceGroupStateFailed):   {verdict: failsProvisionally, detail: true},
			string(k0rdent.InstanceGroupStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.InstanceGroupStateUpdating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func instanceGroupPoolsFrom(ctx context.Context, m types.Map, diags *diag.Diagnostics) map[string]int64 {
	out := map[string]int64{}
	if m.IsNull() || m.IsUnknown() {
		return out
	}
	var pools map[string]instanceGroupPoolModel
	diags.Append(m.ElementsAs(ctx, &pools, false)...)
	for id, p := range pools {
		if p.Size.IsNull() || p.Size.IsUnknown() {
			continue
		}
		out[id] = p.Size.ValueInt64()
	}
	return out
}

func (r *instanceGroupResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	found, ok := readPlanned(ctx, r.meta, plan, instanceGroupKind, instanceGroupResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, _, _, err := r.reader(target, id)(ctx)
		if err != nil || got == nil {
			return "", false, err
		}
		return stateString(got.State), true, nil
	})
	if ok {
		found.warnReplacing(diags)
	}
}

const instanceGroupKind = "instance group"

var (
	_ resource.Resource                 = (*instanceGroupResource)(nil)
	_ resource.ResourceWithConfigure    = (*instanceGroupResource)(nil)
	_ resource.ResourceWithImportState  = (*instanceGroupResource)(nil)
	_ resource.ResourceWithIdentity     = (*instanceGroupResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*instanceGroupResource)(nil)
	_ resource.ResourceWithUpgradeState = (*instanceGroupResource)(nil)
	_ resource.ResourceWithMoveState    = (*instanceGroupResource)(nil)
)

func newInstanceGroupResource() resource.Resource {
	r := &instanceGroupResource{}
	r.kind = r.ops
	return r
}

type instanceGroupResource struct {
	meta *Meta
	scopedResource[instanceGroupModel, instancegroup.Group]
}

type instanceGroupModel struct {
	ID                  types.String `tfsdk:"id"`
	UID                 types.String `tfsdk:"uid"`
	Region              types.String `tfsdk:"region"`
	Project             types.String `tfsdk:"project"`
	ClusterType         types.String `tfsdk:"cluster_type"`
	ClusterTypeResolved types.String `tfsdk:"cluster_type_resolved"`
	DisplayName         types.String `tfsdk:"display_name"`
	Description         types.String `tfsdk:"description"`
	NodePool            types.Map    `tfsdk:"node_pool"`
	SSHAccess           types.Set    `tfsdk:"ssh_access"`
	SSHPublicKeysWO     types.Map    `tfsdk:"ssh_public_keys_wo"`
	// SSHAccessHeld marks a read that kept ssh_access the platform blanked. See teardown_read.go.
	SSHAccessHeld bool           `tfsdk:"-"`
	State         types.String   `tfsdk:"state"`
	SelfLink      types.String   `tfsdk:"self_link"`
	VPC           types.String   `tfsdk:"vpc"`
	Timeouts      timeouts.Value `tfsdk:"timeouts"`
	AllowReplace  types.Bool     `tfsdk:"allow_replace"`

	uid string
}

func (m instanceGroupModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
	}
}

type instanceGroupPoolModel struct {
	Size types.Int64 `tfsdk:"size"`
}

func instanceGroupPoolObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"size": types.Int64Type,
	}}
}

func (r *instanceGroupResource) MoveState(context.Context) []resource.StateMover {
	return stateHistories[instanceGroupResourceSuffix].movers()
}

func instanceGroupPoolsRequireReplace(ctx context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return // the platform's counts are being adopted, not changed
	}

	have := instanceGroupPoolsFrom(ctx, req.StateValue, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	want := req.ConfigValue.Elements()
	for id, pool := range want {
		current, known := have[id]
		if !known {
			continue
		}
		if size, ok := poolSize(pool); ok && size < current {
			resp.RequiresReplace = true
			return
		}
	}
}

func poolSize(pool attr.Value) (int64, bool) {
	obj, ok := pool.(types.Object)
	if !ok || obj.IsNull() || obj.IsUnknown() {
		return 0, false
	}
	size, ok := obj.Attributes()["size"].(types.Int64)
	if !ok || size.IsNull() || size.IsUnknown() {
		return 0, false
	}
	return size.ValueInt64(), true
}
