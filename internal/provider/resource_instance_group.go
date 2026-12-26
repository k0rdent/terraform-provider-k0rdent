package provider

import (
	"cmp"
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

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

func (r *instanceGroupResource) MoveState(context.Context) []resource.StateMover {
	return stateHistories[instanceGroupResourceSuffix].movers()
}

func (r *instanceGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.ops().runCreate(ctx, req, resp, r.createScoped)
}

func (r *instanceGroupResource) createScoped(ctx context.Context, target clusterTarget, plan instanceGroupModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	pools := instanceGroupPoolsFrom(ctx, plan.NodePool, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(pools) == 0 {
		resp.Diagnostics.AddAttributeError(path.Root(nameNodePool),
			"An instance group needs at least one node pool",
			"`node_pool` is empty. The platform creates every pool on the ClusterType, but "+
				"refuses a create that names none. Name at least one, with its size. "+
				"Pool ids come from the bound ClusterType version.",
		)
		return
	}

	// No tags, so no create token: a group found after a lost answer can't be shown to be this one.
	key, ok := checkedCreateKey(plan.ID, false, instanceGroupKind, &resp.Diagnostics)
	if !ok {
		return
	}
	writeOnly, _, diags := configuredWriteOnlyKeys(ctx, req.Config)
	resp.Diagnostics.Append(diags...)
	sshAccess, diags := sshAccessRequest(ctx, plan.SSHAccess, writeOnly)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := k0rdent.InstanceGroupCreateRequest{
		Id:          &key.id,
		ClusterType: clusterTypeCreateRef(plan.ClusterType.ValueString()),
		SshAccess:   sshAccess,
	}
	md := plan.metadata().textFields()
	body.DisplayName, body.Description = md.DisplayName, md.Description
	targets := groupPoolTargets(pools, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body.NodePools = targets.CreatePools()

	held := &heldAnswer[instancegroup.Group]{}
	create := instanceGroupStates.newCreate(operationCreateInstanceGroup, key, scopedImportID(target))
	create.send = func(ctx context.Context) createAnswer {
		result, sendErr := managedWrite(ctx, func(ctx context.Context) (behavior.Result[instancegroup.Group], error) {
			return r.meta.instanceGroupScope().Client.CreateInstanceGroup(ctx, target.region, target.project, body)
		})
		created, response, raw, err := sdkResult(result, sendErr)
		if created == nil && statusOf(response) == http.StatusCreated {
			return createAnswer{err: sendErr}
		}
		answer := createAnswer{resp: response, body: raw, err: err}
		if created != nil {
			answer.id, answer.uid = created.Id, uidOf(created.Uid)
			held.answeredWith(created, answer.uid, err)
		}
		return answer
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return held.lookup(ctx, r.reader(target, id), func(found *instancegroup.Group) createLookup {
			// A generated ID is the group's only proof, so the body must name that ID.
			lookup := namedCreateLookup(found.Id, uidOf(found.Uid))
			lookup.state = stateString(found.State)
			return lookup
		})
	}
	create.timeoutID = timeoutMetadataID("instanceGroupId")
	// An address pool changed during the create, and the contract says to retry it.
	create.retryOn = []string{conflictVersion}
	create.retryWait = r.meta.Wait
	var last *instancegroup.Group
	_, ok = createFinish[instanceGroupModel]{
		target:        target,
		keepOnTimeout: keepsOnTimeout(plan.OnCreateTimeout),
		reportWait: func(diags *diag.Diagnostics, summary string, err error) {
			addAdvisedError(diags, summary, missingSSHAccessAdvice(plan.SSHAccess, last), err)
		},
		wait: func(ctx context.Context, id string) error {
			return instanceGroupStates.awaitSettled(ctx, r.meta.Wait, "the instance group to finish provisioning",
				func(ctx context.Context) (*instancegroup.Group, *http.Response, []byte, error) {
					body, resp, raw, err := afterAcceptedWrite(r.meta.Wait, held.through(r.reader(target, id)))(ctx)
					last = cmp.Or(body, last)
					return body, resp, raw, err
				})
		},
		read: func(ctx context.Context, id string) (instanceGroupModel, bool, diag.Diagnostics) {
			m, found, diags := r.readAfterCreate(ctx, target, id, plan)
			m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &diags)
			return m, found, diags
		},
		held: heldCreateOf(held, instanceGroupStates, func(ctx context.Context, got instancegroup.Group) (instanceGroupModel, diag.Diagnostics) {
			m, diags := heldInstanceGroup(ctx, got, plan)
			m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &diags)
			return m, diags
		}),
	}.run(ctx, create, createRecordingOf(req, resp))
	if !ok {
		resp.Diagnostics.Append(markUnprovenCreate(ctx, resp.State, resp.Private, create.importID)...)
	}
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, fingerprintsOf(sentKeys(sshAccess)))...)
	}
}

func (r *instanceGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	mode := groupRefresh
	if explicitImport(ctx, req.Private) {
		mode = groupIdentityProof
	}
	ops := r.opsWithReadMode(mode, heldUID(ctx, req.Private))
	prior, state, kept := ops.refresh(ctx, req, resp)
	if !kept {
		return
	}
	held := deleteIdentity{id: state.ID.ValueString(), uid: state.UID.ValueString()}
	r.refreshGroupGrowth(ctx, held, state.observedGroup, resp)
	if receipt, ok := groupShrinkKey.get(ctx, resp.Private); ok {
		target, valid := resolveScope(r.meta, state.Region, state.Project, &resp.Diagnostics)
		if valid {
			r.group(target, held).refreshNamedGroupShrink(ctx, state.observedGroup, receipt, resp)
		}
	}
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, state.SSHAccessHeld)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
}

func (r *instanceGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) {
		return
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return
	}
	o := r.opsWithReadMode(groupUpdateReadback, "")
	update, ok := beginScopedUpdate(ctx, o, req, resp)
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	held := deleteIdentity{id: state.ID.ValueString(), uid: cmp.Or(heldUID(ctx, req.Private), state.UID.ValueString())}
	synchronous, leftFailed := groupUpdate{scopedUpdate: update, group: r.group(target, held), resp: resp}.updateGroupSizeAndMetadata()
	if resp.Diagnostics.HasError() {
		return
	}
	if synchronous && !leftFailed {
		o.states.settle = o.states.settle.afterMetadata()
		if err := o.wait(ctx, target, state, waitForGroupSettlement); err != nil {
			addWaitError(&resp.Diagnostics, groupSettlementFailed, err)
			return
		}
	}

	o.readBack(ctx, target, plan, state, waitForGroupSettlement, groupSettlementFailed, resp)
}

func (r *instanceGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at instanceGroupModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteInstanceGroupRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, scopedDelete(func(ctx context.Context, t clusterTarget, at instanceGroupModel) (behavior.Response, error) {
		return managedWrite(ctx, func(ctx context.Context) (behavior.Response, error) {
			return r.meta.instanceGroupScope().Client.DeleteInstanceGroup(ctx, t.region, t.project, at.ID.ValueString())
		})
	}))
}

func (r *instanceGroupResource) ops() scopedOps[instanceGroupModel, instancegroup.Group] {
	return r.opsWithReadMode(groupIdentityProof, "")
}

func (r *instanceGroupResource) opsWithReadMode(mode instanceGroupReadMode, held string) scopedOps[instanceGroupModel, instancegroup.Group] {
	return scopedOps[instanceGroupModel, instancegroup.Group]{
		meta: r.meta, states: instanceGroupStates, provisioning: "the instance group to finish provisioning",
		reader: func(t clusterTarget, at instanceGroupModel) stateRead[instancegroup.Group] {
			return r.reader(t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
			got, found, ds := r.group(t, deleteIdentity{id: at.ID.ValueString(), uid: held}).read(ctx, prior, mode)
			if found && !ds.HasError() {
				rememberFailedMetadata(ctx, prior.scoped(), got.scoped())
			}
			return got, found, ds
		},
		resumeRead: func(ctx context.Context, t clusterTarget, at, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
			return r.readAfterCreate(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func (r *instanceGroupResource) readAfterCreate(ctx context.Context, target clusterTarget, id string, prior instanceGroupModel) (instanceGroupModel, bool, diag.Diagnostics) {
	return r.group(target, deleteIdentity{id: id}).read(ctx, prior, groupCreateReadback)
}

func (r *instanceGroupResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	var missing, present bool
	found, ok := readPlanned(ctx, r.meta, plan, instanceGroupKind, instanceGroupResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, resp, body, err := r.reader(target, id)(ctx)
		missing = err == nil && isNotFound(resp, body)
		if err != nil || got == nil {
			return "", false, err
		}
		present = true
		return stateString(got.State), true, nil
	})
	if ok {
		found.warnReplacing(diags)
	}
	check := poolBoundsPlan{meta: r.meta, plan: plan, config: config, countAttr: "size"}
	if missing {
		check.checkCreatePoolCounts(ctx, "", diags)
	} else if present {
		check.warnExistingCreatePoolCounts(ctx, diags)
	}
}
