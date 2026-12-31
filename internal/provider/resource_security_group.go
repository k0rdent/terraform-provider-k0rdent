package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

var (
	_ resource.Resource                   = (*securityGroupResource)(nil)
	_ resource.ResourceWithConfigure      = (*securityGroupResource)(nil)
	_ resource.ResourceWithImportState    = (*securityGroupResource)(nil)
	_ resource.ResourceWithIdentity       = (*securityGroupResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*securityGroupResource)(nil)
	_ resource.ResourceWithValidateConfig = (*securityGroupResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*securityGroupResource)(nil)
)

func newSecurityGroupResource() resource.Resource {
	r := &securityGroupResource{}
	r.kind = r.ops
	return r
}

func (r *securityGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.ops().runCreate(ctx, req, resp, r.createScoped)
}

func (r *securityGroupResource) createPlace(target clusterTarget) scopedCreateTarget {
	return scopedCreateTarget{
		target: target, resourceType: securityGroupResourceSuffix, tagged: true, meta: r.meta, kind: securityGroupKind,
		list: leftoversIn(func(ctx context.Context, ds *diag.Diagnostics) ([]securitygroup.Group, bool) {
			return listSecurityGroups(ctx, r.meta, target, k0rdent.ListSecurityGroupsParams{}, ds)
		}, func(g securitygroup.Group) leftover {
			if g.IsVPCDefault() {
				return leftover{}
			}
			return leftover{id: g.Id, uid: uidOf(g.Uid), token: securityGroupCreateToken(&g, g.Id), state: stateString(g.State)}
		}),
	}
}

func (r *securityGroupResource) createScoped(ctx context.Context, target clusterTarget, plan securityGroupModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	scope := r.createPlace(target)
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, scope, &resp.Diagnostics)
	if !ok {
		return
	}

	rules := rulesRequest(plan)
	body := securitygroup.CreateRequest{Rules: &rules}
	body.Id = &key.id
	body.DisplayName, body.Description = md.DisplayName, md.Description
	body.Tags = freeformTags(md.Tags)
	importID := scopedImportID(target)
	body.Tags = key.taggedFreeform(body.Tags)
	held := &heldAnswer[securitygroup.Group]{}
	create := securityGroupStates.newCreate("createSecurityGroup", key, importID)
	create.place = scope
	create.retryWait = r.meta.Wait
	create.useSDK = true
	create.waitDeleting = func(ctx context.Context, id string) error {
		return securityGroupStates.awaitNameFree(ctx, r.meta.Wait, securityGroupReader(r.meta, target, id))
	}
	create.send = func(ctx context.Context) createAnswer {
		response, err := managedWrite(ctx, func(ctx context.Context) (network.Response[securitygroup.Group], error) {
			return r.meta.networkScope().Client.CreateSecurityGroup(ctx, target.region, target.project, body)
		})
		if securitygroup.IsScopeMismatch(err) {
			return createAnswer{rejected: err}
		}
		return createAnswerFrom(response, err, func(created *securitygroup.Group) (string, string) {
			held.answeredWith(created, uidOf(created.Uid), nil)
			return created.Id, uidOf(created.Uid)
		})
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return held.lookup(ctx, securityGroupReader(r.meta, target, id), func(found *securitygroup.Group) createLookup {
			l := createLookup{
				token: securityGroupCreateToken(found, id), uid: uidOf(found.Uid),
				state: stateString(found.State), ownedBy: nameOwnerKind,
			}
			if found.IsVPCDefault() {
				l.owner = string(k0rdent.SecurityGroupOwnerKindVpc)
			}
			return l
		})
	}
	create.timeoutID = timeoutMetadataID("securityGroupId")
	create.busy = newBusyRetry(create.operation, r.meta.Wait, dependsOn(fmt.Sprintf("the security group %q", key.id),
		securityGroupReader(r.meta, target, key.id), securityGroupStates.state, string(k0rdent.SecurityGroupStateDeleting)))
	finish := newCreateFinish(target, plan, securityGroupApply, func(ctx context.Context, target clusterTarget, id, what string) error {
		return r.waitForSettled(ctx, target, id, what, held)
	}, r.read)
	finish.keepOnTimeout = keepsOnTimeout(plan.OnCreateTimeout)
	finish.held = heldCreateOf(held, securityGroupStates, func(_ context.Context, got securitygroup.Group) (securityGroupModel, diag.Diagnostics) {
		return r.projectSecurityGroup(&got, plan)
	})
	finish.claimWait = func(ctx context.Context, made createdAs) error {
		return securityGroupStates.awaitSettled(ctx, r.meta.Wait, securityGroupApply, held.through(claimedSecurityGroup(r.meta, target, made, key)))
	}
	finish.claim = func(ctx context.Context, made createdAs) diag.Diagnostics {
		_, ds := r.reconcileSecurityGroupClaim(ctx, target, made.id, key.configuredToken(), plan, claimedSecurityGroup(r.meta, target, made, key))
		return ds
	}
	finish.claimed = func(ctx context.Context, made createdAs) (securityGroupModel, diag.Diagnostics, diag.Diagnostics) {
		got, _, failed := r.readSecurityGroup(ctx, claimedSecurityGroup(r.meta, target, made, key), plan)
		if failed.HasError() {
			return got, nil, failed
		}
		return got, securityGroupClaimDiffers(ctx, plan, got), failed
	}
	finish.run(ctx, create, createRecordingOf(r.meta, req, resp))
}

func (r *securityGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// The refresh clears the mark of an unfinished create once the group fails.
	unfinished := createUnsettled(ctx, req.Private)
	if state, kept := r.ops().Read(ctx, req, resp); kept {
		recordUnfinishedFailure(ctx, resp, state.State.ValueString(), unfinished)
	}
}

func (r *securityGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at securityGroupModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteSecurityGroupRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, func(t clusterTarget, at securityGroupModel) func(context.Context) (*http.Response, []byte, error) {
		id := at.ID.ValueString()
		send := func(ctx context.Context) (*http.Response, []byte, error) {
			return rawWriteResult(managedWrite(ctx, func(ctx context.Context) (network.Response[struct{}], error) {
				return r.meta.networkScope().Client.DeleteSecurityGroup(ctx, t.region, t.project, id)
			}))
		}
		if len(vpcBindingsOf(r.meta).leftHolding(t, id)) > 0 {
			send = releasedByLeftVPCs(r.meta, t, id, send)
		}
		return send
	})
}

func (r *securityGroupResource) ops() scopedOps[securityGroupModel, securitygroup.Group] {
	return scopedOps[securityGroupModel, securitygroup.Group]{
		// UpdateSecurityGroup takes `active` and `failed`.
		takesUpdate: func(g securitygroup.Group) bool { return stateString(g.State) == failedState },
		staleRepair: func(prior securityGroupModel, g securitygroup.Group) error {
			if got, _ := r.projectSecurityGroup(&g, prior); !rulesRequest(got).Equal(rulesRequest(prior)) {
				return errStaleRules
			}
			return nil
		},
		meta: r.meta, states: securityGroupStates, provisioning: securityGroupApply, addressed: r.names().addressedKind, stops: r.names().stops,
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

var errStaleRules = errors.New("something else changed the rules after the plan. Nothing was sent. Plan again")

const securityGroupDetachAdvice = "Keep the security group in the configuration, remove its attachments and apply. " +
	"Then remove the security group and apply again."

func (r *securityGroupResource) nameTheHolders(ctx context.Context, target clusterTarget, id string, diags *diag.Diagnostics) {
	got, err := r.meta.networkScope().Client.ListSecurityGroupAttachments(ctx, target.region, target.project, id)
	if err != nil {
		diags.AddWarning("Couldn't read the security group's attachments",
			"If the group is attached, follow these steps. "+securityGroupDetachAdvice)
		return
	}

	holders := make([]string, 0, len(got.Attachments))
	for _, a := range got.Attachments {
		holders = append(holders, fmt.Sprintf("%s %s (%s)", a.Kind, a.Id, a.State))
	}
	if len(holders) == 0 {
		diags.AddWarning(
			"Nothing live is holding this security group",
			"The platform refused the delete, but the attachment list is empty. Only live holders "+
				"are listed, so a VPC or cluster that is still tearing down would not appear here. "+
				"Try again once it has finished.",
		)
		return
	}

	detail := fmt.Sprintf("Detach it from these before deleting it:\n\n  %s", strings.Join(holders, "\n  "))
	if got.HasFailedHolder() {
		detail += "\n\nA `failed` holder is usually a delete the platform couldn't finish. Nothing can " +
			"detach the group from it: the platform releases the group when it finishes deleting the " +
			"holder, so report the holder to whoever runs the landscape. " +
			removedBlockAdvice(securityGroupKind, ResourceName(securityGroupResourceSuffix))
	} else {
		detail += "\n\n" + securityGroupDetachAdvice
	}
	diags.AddWarning("What is holding this security group", redactDiagnosticText(detail))
}

func (r *securityGroupResource) read(ctx context.Context, target clusterTarget, id string, prior securityGroupModel) (securityGroupModel, bool, diag.Diagnostics) {
	return r.readSecurityGroup(ctx, securityGroupReader(r.meta, target, id), prior)
}

func (r *securityGroupResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string, held *heldAnswer[securitygroup.Group]) error {
	return securityGroupStates.awaitSettled(ctx, r.meta.Wait, what, held.through(securityGroupReader(r.meta, target, id)))
}

func (r *securityGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOwnership(ctx, resp)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	if onlyLocalWhileDeleting(ctx, req) {
		return
	}
	o := r.ops()
	if priorState(ctx, req.State) == failedState && unfinishedFailure(ctx, req.Private) {
		r.refuseUnfinished(ctx, req, resp)
		return
	}
	update, ok := beginScopedUpdate(ctx, o, req, resp)
	if !ok {
		return
	}
	defer update.cancel()
	ctx, target, id := update.ctx, update.target, update.prior.ID.ValueString()
	// An omitted `rules` keeps the platform's rules, so it's always sent.
	rules := rulesRequest(update.plan)
	repairing := update.observed.State.ValueString() == failedState
	if update.prior.State.ValueString() == failedState && !rulesRequest(update.observed).Equal(rulesRequest(update.prior)) {
		addStaleRepair(&resp.Diagnostics, securityGroupKind, id)
		return
	}
	if update.changed || repairing || !rules.Equal(rulesRequest(update.prior)) {
		change := securityGroupUpdate{metadata: update.metadata, rules: &rules, read: securityGroupReader(r.meta, target, id)}
		if !change.prepareTags(ctx, update.prior, req.Private, &resp.Diagnostics) {
			return
		}
		rendered := r.patchSecurityGroup(ctx, target, id, change, &resp.Diagnostics)
		if rendered == nil {
			return
		}
		next, ds := r.projectSecurityGroup(rendered, update.plan)
		resp.Diagnostics.Append(ds...)
		if !resp.Diagnostics.HasError() {
			resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
		}
		return
	}

	o.readBack(ctx, target, update.plan, update.prior, securityGroupChange,
		securityGroupSettleFailure, resp)
}

// refuseUnfinished stops the apply if the group failed and state never
// recorded successful creation. The provider sends no rules because the
// platform could then report the group as `active` even if creation failed.
func (r *securityGroupResource) refuseUnfinished(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	state := decodeModel[securityGroupModel](ctx, req.State.Get, &resp.Diagnostics)
	target, ok := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
	if !ok || resp.Diagnostics.HasError() {
		return
	}
	id, detail := state.ID.ValueString(), ""
	if got, _, _, err := securityGroupReader(r.meta, target, id)(ctx); err == nil && got != nil {
		detail = securityGroupStates.detail(*got)
	}
	refuseUnprovenFailure(&resp.Diagnostics, securityGroupKind, id, detail, ResourceName(securityGroupResourceSuffix))
}

func (r *securityGroupResource) names() nameView {
	owned := string(k0rdent.SecurityGroupOwnerKindVpc)
	v := viewNames(projectScoped(securityGroupResourceSuffix), r.meta, securityGroupStates, func(at plannedID) stateRead[securitygroup.Group] {
		return securityGroupReader(r.meta, at.target(), at.id)
	}, func(at plannedID, g *securitygroup.Group) createLookup {
		l := createLookup{token: securityGroupCreateToken(g, at.id), uid: uidOf(g.Uid), state: stateString(g.State), ownedBy: nameOwnerKind}
		if g.IsVPCDefault() {
			l.owner = owned
		}
		return l
	})
	v.tagged, v.ownedBy, v.ownedValue = true, nameOwnerKind, owned
	v.planTakeover = takeoverWarnings(r.warnTakeoverRemovals)
	// The takeover can change every setting of a group, once it has settled.
	return comparing(v, securityGroupStates, comparison[securitygroup.Group]{
		func(context.Context, *plannedCreate, plannedID, *securitygroup.Group) diag.Diagnostics { return nil },
		func(context.Context, plannedID, *securitygroup.Group, bool) (any, error) { return nil, nil },
	})
}
