package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func (r *networkResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan networkModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, networkStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	key := networkCreateKey(ctx, req.Config, plan.ID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body := networkCreateRequest(ctx, plan, key, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	create := convergingCreate{
		key: key, kind: nameNetwork, what: "create the network", claims: r.meta.claims,
		resourceName:     ResourceName(networkResourceSuffix),
		importID:         scopedImportID(target),
		lookupBeforeSend: key.durableToken,
		tokenSetting:     true,
		send: func(ctx context.Context) createAnswer {
			created, resp, raw, err := sdkResult(r.meta.networkScope().Client.CreateNetwork(ctx, target.region, target.project, body))
			if fabric.IsNetworkScopeMismatch(err) {
				return createAnswer{rejected: err}
			}
			answer := createAnswer{resp: resp, body: raw, err: err}
			if created != nil {
				view := networkIdentity(created)
				answer.id, answer.uid = view.ID, uidOf(view.UID)
			}
			return answer
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.getNetwork(target, id), func(found *network.Network) (string, string) {
				view := networkIdentity(found)
				return view.createProof(key, id), uidOf(view.UID)
			})
		},
	}
	createFinish[networkModel]{
		operation: "createNetwork", target: target,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, id, networkProvisioning)
		},
		read: func(ctx context.Context, id string) (networkModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
}

func (r *networkResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	r.ops().Read(ctx, req, resp)
}

func (r *networkResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, networkProvisioning)
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target

	if update.changed {
		if !r.patchNetworkMetadata(ctx, target, state, req.Private, update.observed.createToken, update.metadata, &resp.Diagnostics) {
			return
		}
	} else if state.State.ValueString() == creatingState {
		// Imported mid-create with only a fabric value to record: nothing is sent, but the create is waited for.
		if err := o.wait(ctx, target, state, networkProvisioning); err != nil {
			addWaitError(&resp.Diagnostics, "The network did not finish provisioning", err)
			return
		}
	}

	o.readBack(ctx, target, plan, state, "the network to settle", "The network did not settle after the change", resp)
}

func (r *networkResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at networkModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteNetworkRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, func(t clusterTarget, at networkModel) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return sdkHTTPResult(r.meta.networkScope().Client.DeleteNetwork(ctx, t.region, t.project, at.ID.ValueString()))
		}
	})
}

func (r *networkResource) ops() scopedOps[networkModel, networkView] {
	return scopedOps[networkModel, networkView]{
		meta: r.meta, states: networkStates, ownedBy: nameClusterID,
		reader: func(t clusterTarget, at networkModel) stateRead[networkView] { return r.reader(t, at.ID.ValueString()) },
		read: func(ctx context.Context, t clusterTarget, at, prior networkModel) (networkModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func newNetworkResource() resource.Resource {
	r := &networkResource{}
	r.kind = r.ops
	return r
}

func (r *networkResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	set, unknown := fabricBlocksIn(ctx, req.Config.GetAttribute, &resp.Diagnostics)
	switch {
	case resp.Diagnostics.HasError(), len(set) == 1, unknown && len(set) < 2:
		return
	case len(set) == 0:
		resp.Diagnostics.AddError(
			"A network needs a fabric",
			"Set exactly one of `evpn`, `infiniband` or `nvlink`. The one you set decides the "+
				"network's `type`, which is why there is no `type` to write.",
		)
	default:
		names := make([]string, len(set))
		for i, f := range set {
			names[i] = f.block
		}
		resp.Diagnostics.AddError(
			"A network has one fabric, not several",
			fmt.Sprintf("`%s` are all set. A network is one of the three, and the platform has no "+
				"request body that carries two.", joinWithAnd(names)),
		)
	}
}

type networkFabric struct{ block, kind string }

var networkFabrics = []networkFabric{
	{"evpn", string(k0rdent.NetworkEVPNTypeEvpn)},
	{"infiniband", string(k0rdent.NetworkInfiniBandTypeInfiniband)},
	{"nvlink", string(k0rdent.NetworkNVLinkTypeNvlink)},
}

func fabricBlocksIn(ctx context.Context, read func(context.Context, path.Path, any) diag.Diagnostics, diags *diag.Diagnostics) (set []networkFabric, unknown bool) {
	for _, f := range networkFabrics {
		var block types.Object
		diags.Append(read(ctx, path.Root(f.block), &block)...)
		switch {
		case diags.HasError():
			return nil, false
		case block.IsUnknown():
			unknown = true
		case !block.IsNull():
			set = append(set, f)
		}
	}
	return set, unknown
}

type networkTypeFromFabric struct{ described }

func (networkTypeFromFabric) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if set, unknown := fabricBlocksIn(ctx, req.Plan.GetAttribute, &resp.Diagnostics); len(set) == 1 && !unknown {
		resp.PlanValue = types.StringValue(set[0].kind)
	}
}

// "auto" is satisfied by any allocated id, and a configured id by the same one reached through "auto".
func evpnRequiresReplace(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if fabricChanged(req) {
		resp.RequiresReplace = true
		return
	}
	var plan, state networkEVPNModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	if v := plan.VlanID; !v.IsUnknown() && (v.ValueString() == "auto" || v.Equal(state.VlanIDResolved)) {
		plan.VlanID = state.VlanID
	}
	resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
}

// An import records no pkey, so the first one configured is recorded rather than replaced.
func infinibandRequiresReplace(ctx context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if fabricChanged(req) {
		resp.RequiresReplace = true
		return
	}
	var plan, state networkIBModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.Pkey.IsNull() && !state.PkeyAllocated.IsNull() && !state.PkeyAllocated.IsUnknown() &&
		!plan.Pkey.IsNull() && !plan.Pkey.IsUnknown() {
		if !plan.Pkey.Equal(state.PkeyAllocated) {
			resp.Diagnostics.AddAttributeWarning(req.Path.AtName("pkey"),
				"Recording the configured `pkey` without replacing the network",
				fmt.Sprintf("The configuration says %s and the platform reports %s. The `nico` backend "+
					"ignores a requested PKey, so the provider cannot tell that from a network created with a "+
					"different one. If it really differs, replace the network with "+
					"`terraform apply -replace`.", plan.Pkey, state.PkeyAllocated))
		}
		plan.Pkey = state.Pkey
	}
	resp.RequiresReplace = !sameObject(ctx, plan, req, &resp.Diagnostics)
}

type autoKeepsAllocated struct{ described }

func (autoKeepsAllocated) PlanModifyString(_ context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.ConfigValue.ValueString() == "auto" && !req.StateValue.IsNull() && !req.StateValue.IsUnknown() {
		resp.PlanValue = req.StateValue
	}
}

type recordPkey struct{ described }

func (recordPkey) PlanModifyObject(ctx context.Context, req planmodifier.ObjectRequest, resp *planmodifier.ObjectResponse) {
	if req.StateValue.IsNull() || req.PlanValue.IsNull() || req.PlanValue.IsUnknown() || req.ConfigValue.IsNull() {
		return
	}
	var plan, state, config networkIBModel
	resp.Diagnostics.Append(req.PlanValue.As(ctx, &plan, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.StateValue.As(ctx, &state, basetypes.ObjectAsOptions{})...)
	resp.Diagnostics.Append(req.ConfigValue.As(ctx, &config, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() || !state.Pkey.IsNull() || !config.Pkey.IsNull() {
		return
	}
	plan.Pkey = state.PkeyAllocated
	obj, d := types.ObjectValueFrom(ctx, req.PlanValue.AttributeTypes(ctx), plan)
	resp.Diagnostics.Append(d...)
	resp.PlanValue = obj
}

func fabricChanged(req planmodifier.ObjectRequest) bool {
	return req.PlanValue.IsNull() || req.StateValue.IsNull() || req.PlanValue.IsUnknown()
}

// The block's modifiers run before its attributes' UseStateForUnknown, so an attribute the
// configuration leaves unset is still unknown here and counts as unchanged.
func sameObject(ctx context.Context, model any, req planmodifier.ObjectRequest, diags *diag.Diagnostics) bool {
	got, d := types.ObjectValueFrom(ctx, req.StateValue.AttributeTypes(ctx), model)
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	prior, config := req.StateValue.Attributes(), req.ConfigValue.Attributes()
	for name, v := range got.Attributes() {
		if v.IsUnknown() && config[name] != nil && config[name].IsNull() {
			continue
		}
		if !v.Equal(prior[name]) {
			return false
		}
	}
	return true
}
