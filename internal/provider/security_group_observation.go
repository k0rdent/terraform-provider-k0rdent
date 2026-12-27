package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func newSecurityGroupResource() resource.Resource {
	r := &securityGroupResource{}
	r.kind = r.ops
	return r
}

func (r *securityGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan securityGroupModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, securityGroupStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, ok := checkedCreateKey(plan.ID, true, securityGroupKind, &resp.Diagnostics)
	if !ok {
		return
	}

	rules := rulesRequest(plan)
	body := securitygroup.CreateRequest{Rules: &rules}
	body.Id = &key.id
	body.DisplayName, body.Description = md.DisplayName, md.Description
	body.Tags = key.taggedFreeform(freeformTags(md.Tags))
	create := convergingCreate{
		key: key, kind: securityGroupKind, what: "create the security group", claims: r.meta.claims,
		resourceName: ResourceName(securityGroupResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.networkScope().Client.CreateSecurityGroup(ctx, target.region, target.project, body)
			if securitygroup.IsScopeMismatch(err) {
				return createAnswer{rejected: err}
			}
			return createAnswerFrom(response, err, func(created *securitygroup.Group) (string, string) {
				return created.Id, uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, securityGroupReader(r.meta, target, id), func(found *securitygroup.Group) (string, string) {
				return createTokenOfFreeform(presentMap(found.Tags)), uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("securityGroupId"),
		busy: newBusyRetry("createSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", key.id),
			securityGroupReader(r.meta, target, key.id), securityGroupStates.state, string(k0rdent.SecurityGroupStateDeleting))),
	}
	createFinish[securityGroupModel]{
		operation: "createSecurityGroup", target: target,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, id, "the security group to be applied")
		},
		read: func(ctx context.Context, id string) (securityGroupModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
}

func (r *securityGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	r.ops().Read(ctx, req, resp)
}

func (r *securityGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, "the security group to be applied")
	if !ok {
		return
	}
	defer update.cancel()
	ctx, target, id := update.ctx, update.target, update.prior.ID.ValueString()
	// An omitted `rules` keeps the platform's rules, so it's always sent.
	rules := rulesRequest(update.plan)
	if update.changed || !rules.Equal(rulesRequest(update.prior)) {
		if !r.keepGroupCreateToken(ctx, target, id, req.Private, &update.metadata, &resp.Diagnostics) {
			return
		}
		busy := newBusyRetry("updateSecurityGroup", r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", id),
			securityGroupReader(r.meta, target, id), securityGroupStates.state,
			string(k0rdent.SecurityGroupStateCreating), string(k0rdent.SecurityGroupStateUpdating)))
		var updated network.Response[securitygroup.Group]
		var err error
		body := securitygroup.UpdateRequest{Rules: &rules}
		body.DisplayName, body.Description = update.metadata.DisplayName, update.metadata.Description
		body.Tags = freeformTags(update.metadata.Tags)
		waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
			updated, err = r.meta.networkScope().Client.UpdateSecurityGroup(ctx, target.region, target.project, id, body)
			return rawWriteResult(updated, err)
		})
		httpResp, raw := updated.HTTPResult()
		if waitErr != nil {
			busy.report(&resp.Diagnostics, "update the security group", httpResp, raw, waitErr)
			return
		}
		if err != nil || updated.GetJSON200() == nil {
			addAPIError(&resp.Diagnostics, "update the security group", httpResp, raw, err)
			return
		}
		if err := r.waitForSettled(ctx, target, id, "the security group change to be applied"); err != nil {
			addWaitError(&resp.Diagnostics, "The security group did not settle after the change", err)
			return
		}
	}

	o.readBack(ctx, target, update.plan, update.prior, "the security group change to be applied",
		"The security group did not settle after the change", resp)
}

func (r *securityGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at securityGroupModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteSecurityGroupRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, func(t clusterTarget, at securityGroupModel) func(context.Context) (*http.Response, []byte, error) {
		id := at.ID.ValueString()
		send := func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(r.meta.networkScope().Client.DeleteSecurityGroup(ctx, t.region, t.project, id))
		}
		if len(vpcBindingsOf(r.meta).leftHolding(t, id)) > 0 {
			send = releasedByLeftVPCs(r.meta, t, id, send)
		}
		return send
	})
}

func (r *securityGroupResource) ops() scopedOps[securityGroupModel, securitygroup.Group] {
	return scopedOps[securityGroupModel, securitygroup.Group]{
		meta: r.meta, states: securityGroupStates,
		ownedBy: nameOwnerKind, ownedValue: string(k0rdent.SecurityGroupOwnerKindVpc),
		reader: func(t clusterTarget, at securityGroupModel) stateRead[securitygroup.Group] {
			return securityGroupReader(r.meta, t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior securityGroupModel) (securityGroupModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
		refused: func(ctx context.Context, t clusterTarget, at securityGroupModel, diags *diag.Diagnostics) {
			r.nameTheHolders(ctx, t, at.ID.ValueString(), diags)
		},
	}
}

func securityGroupStateFrom(g k0rdent.SecurityGroup, prior securityGroupModel, defaults defaultTags) (securityGroupModel, diag.Diagnostics) {
	return securityGroupState(securitygroup.FromWire(g), prior, defaults)
}
