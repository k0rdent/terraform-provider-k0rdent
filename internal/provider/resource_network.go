package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fabric"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

var (
	_ resource.Resource                   = (*networkResource)(nil)
	_ resource.ResourceWithConfigure      = (*networkResource)(nil)
	_ resource.ResourceWithImportState    = (*networkResource)(nil)
	_ resource.ResourceWithIdentity       = (*networkResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*networkResource)(nil)
	_ resource.ResourceWithValidateConfig = (*networkResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*networkResource)(nil)
)

func newNetworkResource() resource.Resource {
	r := &networkResource{}
	r.kind = r.ops
	return r
}

const networkRecoveryText = "Recovering the network updates `display_name`, `description` and `tags` to the " +
	"configuration. One that the configuration leaves out stays, and the next plan shows its removal. " +
	"With a matching token, recovery checks the fabric type and the settings you specify. " +
	"It keeps the platform's values for settings you omit, including EVPN `mtu` and `dns_servers`, " +
	"InfiniBand `partition` and `pkey`, and NVLink `partition`."

func (r *networkResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.ops().runCreate(ctx, req, resp, r.createScoped)
}

func (r *networkResource) createPlace(target clusterTarget) scopedCreateTarget {
	return scopedCreateTarget{
		target: target, resourceType: networkResourceSuffix, tagged: true, meta: r.meta, kind: nameNetwork,
		list: leftoversIn(func(ctx context.Context, ds *diag.Diagnostics) ([]catalogNetwork, bool) {
			return listNetworks(ctx, r.meta, target, ds)
		}, func(n catalogNetwork) leftover {
			if n.Err != nil || deref(n.ClusterID) != "" {
				return leftover{}
			}
			return leftover{id: n.ID, uid: uidOf(n.UID), token: createTokenOf(n.Tags), state: n.State}
		}),
	}
}

func (r *networkResource) createScoped(ctx context.Context, target clusterTarget, plan networkModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	scope := r.createPlace(target)
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, scope, &resp.Diagnostics)
	if !ok {
		return
	}
	createPlan := plan
	createPlan.TagsAll = r.meta.createTagsAll(ctx, plan.Tags, plan.TagsAll, &resp.Diagnostics)
	body := networkCreateRequest(ctx, createPlan, &key, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	held := &heldAnswer[networkView]{}
	create := networkStates.newCreate(operationCreateNetwork, key, scopedImportID(target))
	create.place = scope
	create.waitDeleting = func(ctx context.Context, id string) error {
		return networkStates.awaitNameFree(ctx, r.meta.Wait, r.reader(target, id))
	}
	create.send = func(ctx context.Context) createAnswer {
		return r.submitNetworkCreate(ctx, target, body, held)
	}
	create.retryWait = r.meta.Wait
	create.lookup = func(ctx context.Context, id string) createLookup {
		return lookupCreate(ctx, r.getNetwork(target, id), func(found *network.Network) createLookup {
			view := networkIdentity(found)
			// Held under its UID, like heldAnswer.lookup: a claim adopts only that UID once proved.
			holdNetworkAnswer(held, found, uidOf(view.UID), nil)
			return createLookup{
				token: view.createProof(key, id), uid: uidOf(view.UID),
				state: view.State, owner: stateString(view.ClusterID), ownedBy: nameClusterID,
			}
		})
	}
	finish := newCreateFinish(target, plan, networkProvisioning, func(ctx context.Context, target clusterTarget, id, what string) error {
		return r.waitForSettled(ctx, target, id, what, held)
	}, r.read)
	finish.keepOnTimeout = keepsOnTimeout(plan.OnCreateTimeout)
	finish.held = heldCreateOf(held, networkStates, func(ctx context.Context, got networkView) (networkModel, diag.Diagnostics) {
		return r.projectNetwork(ctx, got.Network, plan)
	})
	finish.claimWait = func(ctx context.Context, made createdAs) error {
		return r.waitForNetwork(ctx, networkProvisioning, held.through(networkReader(r.claimedNetwork(target, made, key))))
	}
	finish.claim = func(ctx context.Context, made createdAs) diag.Diagnostics {
		_, ds := r.finishNetworkClaim(ctx, target, made, key, plan)
		return ds
	}
	finish.claimed = func(ctx context.Context, made createdAs) (networkModel, diag.Diagnostics, diag.Diagnostics) {
		got, _, failed := r.readNetwork(ctx, r.claimedNetwork(target, made, key), plan)
		var differs diag.Diagnostics
		if !failed.HasError() {
			refuseDifferentSettings(&differs, nameNetwork, networkFixedSettings(plan, got)...)
			differs.Append(networkClaimDiffers(ctx, plan, got)...)
		}
		return got, differs, failed
	}
	recording := createRecordingOf(r.meta, req, resp)
	if plan.EVPN != nil && leftOut(plan.EVPN.DHCPEnabled) {
		// Apply sends false for an omitted value. Record it if this create
		// needs a provisional row before readback.
		submitted := req.Plan
		resp.Diagnostics.Append(submitted.SetAttribute(ctx, path.Root(nameEVPNFabric).AtName("dhcp_enabled"), types.BoolValue(false))...)
		if resp.Diagnostics.HasError() {
			return
		}
		recording.submittedPlan = &submitted
	}
	finish.run(ctx, create, recording)
}

func (r *networkResource) submitNetworkCreate(ctx context.Context, target clusterTarget, body k0rdent.NetworkCreateRequest, held *heldAnswer[networkView]) createAnswer {
	result, sendErr := managedWrite(ctx, func(ctx context.Context) (behavior.Result[network.Network], error) {
		return r.meta.networkScope().Client.CreateNetwork(ctx, target.region, target.project, body)
	})
	if fabric.IsNetworkScopeMismatch(sendErr) {
		return createAnswer{rejected: sendErr}
	}
	created, resp, raw, err := sdkResult(result, sendErr)
	answer := createAnswer{resp: resp, body: raw, err: err}
	if created != nil {
		view := networkIdentity(created)
		answer.id, answer.uid = view.ID, uidOf(view.UID)
		holdNetworkAnswer(held, created, answer.uid, err)
	}
	if statusOf(resp)/100 == 2 && answer.id == "" && answer.uid == "" {
		if sendErr == nil {
			failure := k0rdent.NewAPIErrorForOperation(resp, nil, "createNetwork")
			failure.Message = "The network create reply did not identify the network"
			sendErr = failure
		}
		return createAnswer{resp: resp, body: raw, err: sendErr}
	}
	return answer
}

func holdNetworkAnswer(held *heldAnswer[networkView], created *network.Network, uid string, err error) {
	if known, knownErr := knownNetwork(*created); knownErr == nil {
		held.answeredWith(&known, uid, err)
	}
}

func (r *networkResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	r.ops().Read(ctx, req, resp)
}

func (r *networkResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at networkModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteNetworkRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, scopedDelete(func(ctx context.Context, t clusterTarget, at networkModel) (behavior.Response, error) {
		return managedDelete(ctx, func(ctx context.Context) (behavior.Response, error) {
			return r.meta.networkScope().Client.DeleteNetwork(ctx, t.region, t.project, at.ID.ValueString())
		})
	}))
}

func (r *networkResource) ops() scopedOps[networkModel, networkView] {
	return scopedOps[networkModel, networkView]{
		meta: r.meta, states: networkStates, provisioning: networkProvisioning, ownedBy: nameClusterID, addressed: r.names().addressedKind, stops: r.names().stops,
		reader: func(t clusterTarget, at networkModel) stateRead[networkView] { return r.reader(t, at.ID.ValueString()) },
		blockersLeave: func(t clusterTarget, at networkModel) func(context.Context) bool {
			return subnetsLeave(r.meta, t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior networkModel) (networkModel, bool, diag.Diagnostics) {
			got, found, ds := r.read(ctx, t, at.ID.ValueString(), prior)
			if found && !ds.HasError() {
				rememberFailedMetadata(ctx, prior.scoped(), got.scoped())
			}
			return got, found, ds
		},
	}
}

func (m networkModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, m.settlement}
}

func (r *networkResource) read(ctx context.Context, target clusterTarget, id string, prior networkModel) (networkModel, bool, diag.Diagnostics) {
	return r.readNetwork(ctx, r.getNetwork(target, id), prior)
}

func (r *networkResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string, held *heldAnswer[networkView]) error {
	return r.waitForNetwork(ctx, what, held.through(r.reader(target, id)))
}

func networkCreateRequest(ctx context.Context, plan networkModel, key *createKey, diags *diag.Diagnostics) k0rdent.NetworkCreateRequest {
	md, d := plan.metadata().create(ctx)
	diags.Append(d...)
	if diags.HasError() {
		return k0rdent.NetworkCreateRequest{}
	}
	options := network.CreateOptions{ID: &key.id, DisplayName: md.DisplayName, Description: md.Description, Tags: md.Tags}
	var build func() (k0rdent.NetworkCreateRequest, error)
	var kind string
	switch {
	case plan.EVPN != nil:
		servers, d := optionalStringList(ctx, plan.EVPN.DNSServers)
		diags.Append(d...)
		if diags.HasError() {
			return k0rdent.NetworkCreateRequest{}
		}
		kind = "EVPN"
		settings := network.EVPNOptions{
			ServiceType: plan.EVPN.ServiceType.ValueString(), DHCPEnabled: new(plan.EVPN.DHCPEnabled.ValueBool()),
			MTU: optionalInt64(plan.EVPN.MTU), DNSServers: servers, VLANID: optionalString(plan.EVPN.VlanID),
		}
		build = func() (k0rdent.NetworkCreateRequest, error) { return network.NewEVPNCreate(options, settings) }
	case plan.InfiniBand != nil:
		kind = "InfiniBand"
		settings := network.InfiniBandOptions{
			Partition: optionalString(plan.InfiniBand.Partition), PKey: optionalString(plan.InfiniBand.Pkey),
			Index0: optionalBool(plan.InfiniBand.Index0), IPOverIB: optionalBool(plan.InfiniBand.IPOverIB),
		}
		build = func() (k0rdent.NetworkCreateRequest, error) { return network.NewInfiniBandCreate(options, settings) }
	case plan.NVLink != nil:
		kind = "NVLink"
		partition := optionalString(plan.NVLink.Partition)
		build = func() (k0rdent.NetworkCreateRequest, error) { return network.NewNVLinkCreate(options, partition) }
	default:
		diags.AddError(
			"A network reached create with no fabric",
			"This is always a bug in the provider: ValidateConfig should have rejected it.",
		)
		return k0rdent.NetworkCreateRequest{}
	}

	options.Tags = key.tagged(options.Tags)
	body, err := build()
	if err != nil {
		diags.AddError("The "+kind+" network request could not be encoded", err.Error())
	}
	return body
}

type catalogNetwork = network.CatalogEntry

type networkCatalogScope struct {
	Client network.Catalog
}

func listNetworks(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]catalogNetwork, bool) {
	scope := networkCatalogScope{Client: network.Catalog{Client: meta.networkScope().Client}}
	read := network.CatalogReader(func(ctx context.Context, params *k0rdent.ListNetworksParams) (fabric.InventoryPage[network.CatalogEntry], error) {
		return scope.Client.ListNetworks(ctx, target.region, target.project, params)
	})
	p := cappedPager(OffsetPageLimit)
	rows, stable, err := read.All(ctx, p.size, p.maxPages, 1+offsetRereads)
	return reportOffsetCatalog(diags, "networks", rows, stable, err)
}

func (r *networkResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if refuseFixedOmissions(ctx, req, &resp.Diagnostics, path.Root(nameEVPNFabric).AtName("dhcp_enabled")) {
		return
	}
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOwnership(ctx, resp)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) || onlyLocalWhileDeleting(ctx, req) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp)
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target

	if update.changed {
		held := heldUID(ctx, req.Private) != ""
		updated, answer := r.patchNetworkMetadata(ctx, target, networkOwnership{prior: state, held: held, observed: update.observed}, update.metadata, &resp.Diagnostics)
		if updated == nil {
			return
		}
		if !networkMetadataKeptFailure(state, updated) {
			if statusOf(answer) == http.StatusOK && state.State.ValueString() == settledState {
				o.states.settle = o.states.settle.afterMetadata()
			}
			if err := o.wait(ctx, target, state, networkSettling); err != nil {
				addWaitError(&resp.Diagnostics, networkSettleChange, err)
				return
			}
		}
	} else if state.State.ValueString() == creatingState {
		// Imported mid-create with only a fabric value to record: nothing is sent, but the create is waited for.
		if err := o.wait(ctx, target, state, networkProvisioning); err != nil {
			addWaitError(&resp.Diagnostics, "The network did not finish provisioning", err)
			return
		}
	}

	o.readBack(ctx, target, plan, state, networkSettling, networkSettleChange, resp)
}

func (r *networkResource) names() nameView {
	v := viewNames(projectScoped(networkResourceSuffix), r.meta, networkStates, func(at plannedID) stateRead[networkView] {
		return r.reader(at.target(), at.id)
	}, func(at plannedID, n *networkView) createLookup {
		return createLookup{token: n.createProof(createKey{id: at.id, durableToken: true}, at.id), uid: uidOf(n.UID), state: n.State,
			owner: stateString(n.ClusterID), ownedBy: nameClusterID}
	})
	v.tagged, v.ownedBy = true, nameClusterID
	v.planTakeover = takeoverWarnings(r.warnTakeoverTagRemovals)
	return comparing(v, networkStates, comparison[networkView]{r.refusesTakeover, r.takeoverSettings})
}

func (r *networkResource) warnTakeoverTagRemovals(ctx context.Context, p *plannedCreate, got *networkView, diags *diag.Diagnostics) {
	var ds diag.Diagnostics
	want := decodeModel[networkModel](ctx, p.plan.Get, &ds)
	have, more := r.projectNetwork(ctx, got.Network, want)
	if !ds.HasError() && !more.HasError() {
		warnTakeoverTags(ctx, p, nameNetwork, got.ID, want.metadata(), have.metadata(), diags)
	}
}

func (r *networkResource) refusesTakeover(ctx context.Context, p *plannedCreate, _ plannedID, got *networkView) (ds diag.Diagnostics) {
	var failed diag.Diagnostics
	want := decodeModel[networkModel](ctx, p.plan.Get, &failed)
	have, d := r.projectNetwork(ctx, got.Network, want)
	if failed.Append(d...); failed.HasError() {
		p.open = true // The plan doesn't know the fabric yet.
		return nil
	}
	settings := networkFixedSettings(want, have)
	if !settings[0].at.Equal(path.Root("type")) {
		settings = p.decided(ctx, settings...)
	}
	refuseDifferentSettings(&ds, nameNetwork, settings...)
	return ds
}

func (r *networkResource) takeoverSettings(ctx context.Context, _ plannedID, got *networkView, _ bool) (any, error) {
	have, ds := r.projectNetwork(ctx, got.Network, networkModel{})
	if ds.HasError() {
		return nil, errors.New(ds.Errors()[0].Detail())
	}
	switch {
	case have.EVPN != nil:
		return fmt.Sprintf("%s %v", got.Type, *have.EVPN), nil
	case have.InfiniBand != nil:
		return fmt.Sprintf("%s %v", got.Type, *have.InfiniBand), nil
	case have.NVLink != nil:
		return fmt.Sprintf("%s %v", got.Type, *have.NVLink), nil
	}
	return got.Type, nil
}
