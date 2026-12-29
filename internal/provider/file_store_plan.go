package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *fileStoreResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config fileStoreModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	validateNullConsumerEntries(config.Consumers, &resp.Diagnostics)

	for _, consumer := range consumersOf(ctx, config.Consumers, &resp.Diagnostics) {
		r.validateConsumer(consumer, &resp.Diagnostics)
	}
}

func (r *fileStoreResource) validateConsumer(c keyedConsumer, diags *diag.Diagnostics) {
	where := path.Root(nameConsumers).AtMapKey(c.ref)
	ref := c.ref
	if c.Type.IsUnknown() {
		return
	}
	if c.Type.ValueString() != string(k0rdent.ConsumerTypeInstanceGroup) && !grantableIPv4(ref) {
		diags.AddAttributeError(where,
			"A consumer address is not an IPv4 host address",
			fmt.Sprintf("%q is not an IPv4 host address. An `ipAddress` entry is keyed by one literal "+
				"IPv4 address that names a host: not a prefix, not an IPv6 spelling, and not "+
				"`0.0.0.0`, `255.255.255.255`, a loopback, multicast or link-local address. Set "+
				"`type = \"instanceGroup\"` if this was meant to name a group.", ref))
	}

	kind := c.Type.ValueString()
	if kind == "" {
		kind = string(k0rdent.ConsumerTypeIpAddress) // the documented default
	}

	if lvl := c.AccessLevel; !lvl.IsNull() && !lvl.IsUnknown() &&
		lvl.ValueString() != string(k0rdent.ConsumerAccessLevelRw) {
		diags.AddAttributeError(where.AtName("access_level"),
			"Only read-write access can be granted",
			fmt.Sprintf("The consumer %q asks for `access_level = %q`. Only `rw` can be "+
				"granted. Ask an operator for read-only access.", ref, lvl.ValueString()))
	}

	switch {
	case kind == string(k0rdent.ConsumerTypeIpAddress) && c.Network != nil:
		diags.AddAttributeError(where.AtName("network"),
			"An address entry has no interface to select",
			fmt.Sprintf("The consumer %q is an address and also sets `network`. ", ref)+
				"`network` selects which of a resolved member's interfaces supplies the "+
				"address to grant. On an `ipAddress` entry `ref` already is the address, "+
				"so there is nothing left to select. Remove `network`, or set "+
				"`type = \"instanceGroup\"` if this was meant to name a group.")
	case kind == string(k0rdent.ConsumerTypeInstanceGroup) && c.Network == nil:
		diags.AddAttributeError(where.AtName("network"),
			"A group entry has to name a fabric",
			fmt.Sprintf("The consumer %q names an instance group and no `network`. ", ref)+
				"A member machine sits on several fabrics at once and only you know which one "+
				"the store should be mounted over, so the platform refuses an "+
				"`instanceGroup` entry that omits `network` rather than choosing an "+
				"interface on your behalf.")
	case kind == string(k0rdent.ConsumerTypeInstanceGroup):
		r.validateConsumerNetwork(*c.Network, where.AtName("network"), ref, diags)
	}
}

func validateNullConsumerEntries(consumers types.Map, diags *diag.Diagnostics) {
	if consumers.IsNull() || consumers.IsUnknown() {
		return
	}
	for ref, entry := range consumers.Elements() {
		if !entry.IsNull() {
			continue
		}
		diags.AddAttributeError(path.Root(nameConsumers).AtMapKey(ref),
			"A consumer entry is null",
			fmt.Sprintf("The consumer %q has no value. The platform has no null grant, so the "+
				"entry would never read back. Leave the key out instead, for example with a "+
				"`for` expression that filters on the condition.", ref))
	}
}

func (r *fileStoreResource) validateConsumerNetwork(n fileStoreConsumerNetworkModel, where path.Path, ref string, diags *diag.Diagnostics) {
	mac := !n.MacAddress.IsNull() && !n.MacAddress.IsUnknown()
	guid := !n.GUID.IsNull() && !n.GUID.IsUnknown()

	if mac && guid {
		diags.AddAttributeError(where,
			"An interface has one hardware identifier, not two",
			fmt.Sprintf("The consumer %q sets both `mac_address` and `guid`. ", ref)+
				"Supply the one that goes with `type`: "+
				"`mac_address` with `ethernet`, `guid` with `infiniband`.")
		return
	}

	switch n.Type.ValueString() {
	case string(k0rdent.ConsumerNetworkTypeEthernet):
		if guid {
			diags.AddAttributeError(where.AtName("guid"),
				"A GUID does not identify an Ethernet interface",
				fmt.Sprintf("The consumer %q sets `guid` with `type = \"ethernet\"`. ", ref)+
					"Use `mac_address` to narrow an Ethernet "+
					"selection, or set `type = \"infiniband\"`.")
		}
	case string(k0rdent.ConsumerNetworkTypeInfiniband):
		if mac {
			diags.AddAttributeError(where.AtName("mac_address"),
				"An InfiniBand interface has no MAC address",
				fmt.Sprintf("The consumer %q sets `mac_address` with `type = \"infiniband\"`. ", ref)+
					"Use `guid` to narrow an "+
					"InfiniBand selection, or set `type = \"ethernet\"`.")
		}
	}
}

func (r *fileStoreResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	defer func() { r.names().plan(ctx, req, resp, guardPlan(ctx, r, fileStoreTenantState, req, resp)) }()
	modifyScopePlan(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	// Only a create leaves a store `failed`.
	planFailedCreate(ctx, req, resp, r.meta, fileStoreKind, true)
	target, _ := planScopedID(ctx, req, resp, r.meta, projectScoped(fileStoreResourceSuffix))
	if req.State.Raw.IsNull() {
		r.createPlace(target).planLeftovers(ctx, req, resp)
		return
	}
	if req.Plan.Raw.IsNull() {
		var prior fileStoreModel
		if diags := req.State.Get(ctx, &prior); !diags.HasError() {
			warnOnDestroyingABoundStore(ctx, prior, &resp.Diagnostics)
		}
		return
	}
	planResumeWithLink(ctx, req, resp)
	planFileStoreChange(ctx, req, resp)
}

// planFileStoreChange plans a store that exists and stays in the configuration.
func planFileStoreChange(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	plan, state := decodeChange[fileStoreModel](ctx, req.Plan, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	replacing, allowed := planFileStoreReplacement(ctx, req.Private, resp, plan, state)
	if !allowed {
		return
	}

	verdicts := judgeGrants(grantReportOf(ctx, state.ConsumerStatus, &resp.Diagnostics),
		configuredRefs(plan.Consumers), readRefused(ctx, req.Private))
	resp.Diagnostics.Append(verdicts.planDiagnostics(replacing)...)
	// An unknown `consumer_status` makes the plan an update, so the apply refuses it.
	if len(verdicts.ungrantable) > 0 {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("consumer_status"),
			types.MapUnknown(fileStoreConsumerStatusType()))...)
		return
	}

	repairing := !replacing && stoppedChange(ctx, req.Private)
	if repairing {
		warnFileStoreRepair(plan, state, &resp.Diagnostics)
	}
	if len(verdicts.resend) > 0 || repairing {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("etag"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("consumer_status"),
			types.MapUnknown(fileStoreConsumerStatusType()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("export_locations"),
			types.ListUnknown(fileStoreExportLocationType()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("preferred_export_location"),
			types.ObjectUnknown(preferredExportType().AttrTypes))...)
	} else if sameButOptIn(req.Plan.Raw, req.State.Raw) {
		return
	}
	// After the re-send or repair above, so it sees that as a change.
	planSettledState(ctx, fileStoreStates.settle, req, resp)
}

func warnFileStoreRepair(plan, state fileStoreModel, diags *diag.Diagnostics) {
	id, from, to := state.ID.ValueString(), state.CapacityGiB.ValueInt64(), plan.CapacityGiB.ValueInt64()
	warnRepairPlanned(diags, fileStoreKind, id)
	switch {
	case lowered(state.CapacityGiB, plan.CapacityGiB):
		diags.AddAttributeWarning(path.Root(nameCapacityGiB), "The file store's size goes down", redactDiagnosticText(fmt.Sprintf(
			"`capacity_gib` goes from %d to %d on %q. The plan allows this only because the store's last change failed. "+
				"API v1.3.2 may accept any smaller size, because it doesn't record how much a store holds. "+
				"Check that the store holds less than %d GiB before you apply.", from, to, id, to)))
	case plan.CapacityGiB.Equal(state.CapacityGiB):
		diags.AddAttributeWarning(path.Root(nameCapacityGiB), "The failed change may include an expansion",
			"The provider can't tell if an expansion or a consumer change failed. "+
				"If you raised `capacity_gib` and that keeps failing, set it back to the size before the expansion. "+
				"If you didn't raise it, leave it as it is.")
	}
}

func planFileStoreReplacement(ctx context.Context, private privateState, resp *resource.ModifyPlanResponse, plan, state fileStoreModel) (replacing, allowed bool) {
	replacing = len(resp.RequiresReplace) > 0 || !plan.ShareType.Equal(state.ShareType) ||
		(!plan.ID.IsUnknown() && !plan.ID.Equal(state.ID))
	if replacing {
		warnOnDestroyingABoundStore(ctx, state, &resp.Diagnostics)
	} else if lowered(state.CapacityGiB, plan.CapacityGiB) && stoppedChange(ctx, private) {
		// Terraform also plans before destroy. After a failed expansion, state
		// can show the larger size, so let the platform decide whether to
		// accept the smaller request.
		return false, true
	} else if lowered(state.CapacityGiB, plan.CapacityGiB) {
		resp.Diagnostics.AddAttributeError(path.Root(nameCapacityGiB),
			"A file store cannot be shrunk",
			fmt.Sprintf("`capacity_gib` goes from %[1]d to %[2]d. To keep or destroy this store, set `capacity_gib` "+
				"to %[1]d first, the store's current size. After that, apply and destroy both work.\n\n"+
				"Capacity is expand-only: shrinking a filesystem that already holds data is not a "+
				"safe online operation, so the provider refuses it.\n\nReleasing capacity means provisioning a smaller store "+
				"and migrating the data. Terraform will not do that for you, and this resource "+
				"deliberately does not replace the store on a shrink, because that would destroy "+
				"the data it holds.",
				state.CapacityGiB.ValueInt64(), plan.CapacityGiB.ValueInt64()))
		return false, false
	}
	return replacing, true
}
