package provider

import (
	"cmp"
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type instanceGroupResource struct {
	resourceConfig
	scopedResource[instanceGroupModel, instancegroup.Group]
}

type heldGroup struct {
	r      *instanceGroupResource
	target clusterTarget
	held   deleteIdentity
}

func (r *instanceGroupResource) group(target clusterTarget, held deleteIdentity) heldGroup {
	return heldGroup{r: r, target: target, held: held}
}

type instanceGroupModel struct {
	settlement          createSettlement
	ID                  types.String `tfsdk:"id"`
	UID                 types.String `tfsdk:"uid"`
	Region              types.String `tfsdk:"region"`
	Project             types.String `tfsdk:"project"`
	ClusterType         types.String `tfsdk:"cluster_type"`
	ClusterTypeResolved types.String `tfsdk:"cluster_type_resolved"`
	DisplayName         types.String `tfsdk:"display_name"`
	Description         types.String `tfsdk:"description"`
	NodePool            types.Map    `tfsdk:"node_pool"`
	ReleaseInstances    types.Map    `tfsdk:"release_instances"`
	SSHAccess           types.Set    `tfsdk:"ssh_access"`
	SSHPublicKeysWO     types.Map    `tfsdk:"ssh_public_keys_wo"`
	// SSHAccessHeld marks a read that kept ssh_access the platform blanked. See teardown_read.go.
	SSHAccessHeld   bool           `tfsdk:"-"`
	State           types.String   `tfsdk:"state"`
	SelfLink        types.String   `tfsdk:"self_link"`
	VPC             types.String   `tfsdk:"vpc"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
	OnCreateTimeout types.String   `tfsdk:"on_create_timeout"`
	AdoptUID        types.String   `tfsdk:"adopt_uid"`
	AllowReplace    types.Bool     `tfsdk:"allow_replace"`

	uid           string
	stateReason   string
	observedGroup *instancegroup.Group
}

func (m instanceGroupModel) metadata() tenantMetadata {
	return textMetadata(m.DisplayName, m.Description)
}

type instanceGroupPoolModel struct {
	Size types.Int64 `tfsdk:"size"`
}

func instanceGroupPoolObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"size": types.Int64Type,
	}}
}

const waitForGroupSettlement = "the instance group to settle"

const groupSettlementFailed = "The instance group did not settle after the change"

func (m instanceGroupModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), cmp.Or(m.uid, m.UID.ValueString()), m.State, m.Timeouts, m.settlement}
}

type instanceGroupReadMode uint8

const (
	groupRefresh instanceGroupReadMode = iota
	groupIdentityProof
	groupUpdateReadback
	groupCreateReadback
)

// Each caller waits on a scale this provider sent, in this run or an earlier one.
func (r *instanceGroupResource) waitForSettled(ctx context.Context, target clusterTarget, id string, checks ...func(*instancegroup.Group) error) (*instancegroup.Group, error) {
	read := afterAcceptedWrite(r.meta.Wait, r.reader(target, id))
	var last *instancegroup.Group
	err := instanceGroupStates.awaitSettled(ctx, r.meta.Wait, waitForGroupSettlement,
		func(ctx context.Context) (*instancegroup.Group, *http.Response, []byte, error) {
			body, response, raw, err := read(ctx)
			last = cmp.Or(body, last)
			if err == nil && body != nil && len(checks) != 0 {
				err = checks[0](body)
			}
			return body, response, raw, err
		})
	return last, err
}

func (r *instanceGroupResource) reader(target clusterTarget, id string) stateRead[instancegroup.Group] {
	return checkedRead(target, id, func(ctx context.Context) (*instancegroup.Group, *http.Response, []byte, error) {
		return sdkResult(r.meta.instanceGroupScope().Client.GetInstanceGroup(ctx, target.region, target.project, id, nil))
	})
}

var instanceGroupStates = stateKind[instancegroup.Group]{
	name:     instanceGroupKind,
	resource: instanceGroupResourceSuffix,
	uid:      func(g instancegroup.Group) string { return uidOf(g.Uid) },
	long:     true,
	deleting: string(k0rdent.InstanceGroupStateDeleting),
	// A delete of a creating group cancels the create, so only an updating one is waited out.
	busy:             []string{string(k0rdent.InstanceGroupStateUpdating)},
	waitsOutRefusals: true,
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
			string(k0rdent.InstanceGroupStateDeleting): {
				verdict: failsTerminally, detail: true,
				says: createTeardownSays,
			},
			string(k0rdent.InstanceGroupStateFailed):  {verdict: failsTerminally, detail: true},
			string(k0rdent.InstanceGroupStateDeleted): {verdict: failsTerminally},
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

type groupUpdate struct {
	scopedUpdate[instanceGroupModel]
	group    heldGroup
	resp     *resource.UpdateResponse
	takeover bool
}

// freedAmounts is the quota the group gives back once it's gone.
func (m instanceGroupModel) freedAmounts(ctx context.Context) map[string]int64 {
	var pools map[string]instanceGroupPoolModel
	m.NodePool.ElementsAs(ctx, &pools, false)
	var nodes int64
	for _, p := range pools {
		nodes += p.Size.ValueInt64()
	}
	return map[string]int64{quotaNodes: nodes}
}
