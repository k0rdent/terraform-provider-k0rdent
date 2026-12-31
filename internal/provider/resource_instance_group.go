package provider

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"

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
		resp.Diagnostics.Append(noGroupCreatePools())
		return
	}

	// Instance groups have no tags for a create token. Only `adopt_uid` can
	// identify an existing group for takeover.
	key, ok := checkedCreateKey(plan.ID, false, instanceGroupKind, &resp.Diagnostics)
	key.adoptUID = plan.AdoptUID.ValueString()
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
	var made groupCreate
	create := instanceGroupStates.newCreate(operationCreateInstanceGroup, key, scopedImportID(target))
	create.waitDeleting = func(ctx context.Context, id string) error {
		return instanceGroupStates.awaitNameFree(ctx, r.meta.Wait, r.reader(target, id))
	}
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
			made = groupCreate{UID: answer.uid, Execution: deref(created.ExecutionId)}
			held.answeredWith(created, answer.uid, err)
		}
		return answer
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return held.lookup(ctx, r.reader(target, id), func(found *instancegroup.Group) createLookup {
			// The body must name the ID that was asked for.
			lookup := namedCreateLookup(found.Id, uidOf(found.Uid))
			lookup.state = stateString(found.State)
			return lookup
		})
	}
	create.timeoutID = timeoutMetadataID("instanceGroupId")
	create.freed = newFreedRetry(r.meta, target, false)
	// An address pool changed during the create, and the contract says to retry it.
	create.retryOn = []string{conflictVersion}
	create.retryWait = r.meta.Wait
	var last *instancegroup.Group
	claim := groupClaim{r: r, target: target, key: key, plan: plan, users: sshAccess, state: resp.State}
	createFinish[instanceGroupModel]{
		claimWait: func(ctx context.Context, made createdAs) error {
			return instanceGroupStates.awaitSettled(ctx, r.meta.Wait, waitForGroupSettlement, held.through(claim.reader(made)))
		},
		claim: claim.finish,
		claimed: func(ctx context.Context, made createdAs) (instanceGroupModel, diag.Diagnostics, diag.Diagnostics) {
			got, failed := claim.read(ctx, made)
			if failed.HasError() {
				return got, nil, failed
			}
			return got, claim.differs(ctx, got), failed
		},
		target:               target,
		keepOnTimeout:        keepsOnTimeout(plan.OnCreateTimeout),
		keepUpdatingReadback: true,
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
	}.run(ctx, create, createRecordingOf(r.meta, req, resp))
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, fingerprintsOf(sentKeys(sshAccess)))...)
		resp.Diagnostics.Append(made.record(ctx, resp)...)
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
	warnSurplusHosts(state.observedGroup, state.NodePool.Elements(), &resp.Diagnostics)
	refreshGroupCreate(ctx, req, resp, state.observedGroup)
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, state.SSHAccessHeld)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
}

func (r *instanceGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if refuseFixedOmissions(ctx, req, &resp.Diagnostics, path.Root(nameSSHAccess)) {
		return
	}
	defer forgetReadyGroup(ctx, resp)
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) {
		return
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return
	}
	if r.refusesFailedGroupEdit(ctx, req, &resp.Diagnostics) {
		var held instanceGroupModel
		if read := req.State.Get(ctx, &held); !read.HasError() {
			resp.Diagnostics.Append(resp.State.Set(ctx, &held)...)
		} else {
			resp.Diagnostics.Append(read...)
		}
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
	var sent *freedCapacity
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at instanceGroupModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteInstanceGroupRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.ID.ValueString()))
	}, scopedDelete(func(ctx context.Context, t clusterTarget, at instanceGroupModel) (behavior.Response, error) {
		ctx = r.recheckTakeoverRelease(ctx, req.Private, at)
		answer, err := managedDelete(ctx, func(ctx context.Context) (behavior.Response, error) {
			return r.meta.instanceGroupScope().Client.DeleteInstanceGroup(ctx, t.region, t.project, at.ID.ValueString())
		})
		// The check before the DELETE can stop it, and then this run freed nothing.
		if deleteReachOf(ctx) != deleteUnsent || errors.Is(err, errDeleteUnderWay) {
			sent = &freedCapacity{kind: nameInstanceGroup, region: t.region, project: t.project, amounts: at.freedAmounts(ctx)}
		}
		return answer, err
	}))
	if sent != nil && !resp.Diagnostics.HasError() {
		r.meta.freed.add(*sent)
	}
}

// Check after the delete's ownership read, as close to the wire as possible.
// The platform has no delete condition that refers to a different group.
func (r *instanceGroupResource) recheckTakeoverRelease(ctx context.Context, private privateState, at instanceGroupModel) context.Context {
	mark, replacing := replacementKey.get(ctx, private)
	if !replacing || len(mark.Releases) == 0 {
		return ctx
	}
	permit := ctx.Value(permitKey{})
	return withPermit(ctx, func(ctx context.Context) error {
		own := context.WithValue(ctx, permitKey{}, permit)
		if err := ownershipGate(own); err != nil {
			return err
		}
		_, why, err := r.names().occupied(ctx, mark, cmp.Or(heldUID(ctx, private), at.UID.ValueString()))
		if err != nil {
			return err
		}
		if !why.none() {
			advice := "The old instance group stays in state. After fixing the problem, run `terraform apply` again."
			if deleteReachOf(ctx) == deleteMayHaveRun {
				advice = "The old instance group may already be deleting. Run `terraform plan` to refresh its status before applying again."
			}
			return errors.New(why.Detail + "\n\n" + advice + " To delete it instead, run `terraform destroy`.")
		}
		// The destination reads must not replace the final ownership check.
		return ownershipGate(own)
	})
}

func (r *instanceGroupResource) ops() scopedOps[instanceGroupModel, instancegroup.Group] {
	return r.opsWithReadMode(groupIdentityProof, "")
}

func (r *instanceGroupResource) opsWithReadMode(mode instanceGroupReadMode, held string) scopedOps[instanceGroupModel, instancegroup.Group] {
	return scopedOps[instanceGroupModel, instancegroup.Group]{
		meta: r.meta, states: instanceGroupStates, provisioning: "the instance group to finish provisioning", addressed: r.names().addressedKind, stops: r.names().stops,
		sameFailure: sameGroupFailure,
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

func (r *instanceGroupResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) (seen seenCreate) {
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok {
		return seen
	}
	got, resp, body, err := r.reader(target, id)(ctx)
	check := poolBoundsPlan{meta: r.meta, plan: plan, config: config, countAttr: "size"}
	switch {
	case err == nil && isNotFound(resp, body):
		check.checkCreatePoolCounts(ctx, "", diags)
		return seen
	case err != nil || got == nil:
		return seen
	}
	check.warnExistingCreatePoolCounts(ctx, diags)
	if goingAway(stateString(got.State)) {
		return seen
	}
	live := namedCreateLookup(got.Id, uidOf(got.Uid))
	live.found, live.state, live.object = true, stateString(got.State), got
	key, known := plannedKey(ctx, config, id, false, false, diags)
	seen = seenCreate{key: key, undecided: !known, live: live, importID: scopedImportID(target)(id)}
	if !known {
		if !diags.HasError() {
			foundObject{kind: instanceGroupKind, key: key, live: live}.warnUndecided(diags)
		}
		return seen
	}
	if key.proves(id, live) != "" {
		foundObject{kind: instanceGroupKind, key: key, live: live, takes: "Apply adopts the instance group, " +
			"scales its pools and updates its display name and description."}.warn(diags)
		return seen
	}
	existing{kind: instanceGroupKind, target: target, id: id,
		state: live.state, key: key, live: live}.warnReplacing(diags)
	return seen
}

func (r *instanceGroupResource) names() nameView {
	v := viewNames(projectScoped(instanceGroupResourceSuffix), r.meta, instanceGroupStates, func(at plannedID) stateRead[instancegroup.Group] {
		return r.reader(at.target(), at.id)
	}, func(_ plannedID, g *instancegroup.Group) createLookup {
		l := namedCreateLookup(g.Id, uidOf(g.Uid))
		l.state = stateString(g.State)
		return l
	})
	v.needs = func(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, _ plannedID) string {
		return plannedString(ctx, plan, nameClusterType)
	}
	v.references, v.unmetAtApply = []string{nameClusterType}, r.meta.unmetClusterType
	v.invalid = invalidGroupCreate
	v.unfit = func(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) createRefusal {
		return refusalOf(r.groupCreateBoundsRefusals(ctx, plan, config))
	}
	v.unreleasable = r.unreleasable
	return comparing(v, instanceGroupStates, comparison[instancegroup.Group]{r.refusesTakeover, r.takeoverSettings})
}

func (r *instanceGroupResource) refusesTakeover(ctx context.Context, p *plannedCreate, at plannedID, got *instancegroup.Group) (ds diag.Diagnostics) {
	var failed diag.Diagnostics
	want := decodeModel[instanceGroupModel](ctx, p.plan.Get, &failed)
	if failed.HasError() {
		p.open = true
		return nil
	}
	settings := []fixedSetting{{path.Root(nameClusterType), clusterTypeRefEquivalent(want.ClusterType.ValueString(), got.ClusterType) != refMismatch}}
	if users, known := p.sshUsers(ctx, want.SSHAccess); known {
		keys := clusterResource{resourceConfig: r.resourceConfig}
		same, _ := keys.claimSSHMatches(ctx, derefOrNil(got.SshAccess), users)
		settings = append(settings, fixedSetting{path.Root(nameSSHAccess), same})
	}
	refuseDifferentSettings(&ds, instanceGroupKind, p.decided(ctx, settings...)...)
	if !ds.HasError() {
		r.refusesResize(ctx, p, at, want, got, &ds)
	}
	return ds
}

// refusesResize plans the resize that the takeover would send. A pool holds
// more hosts than configured until `release_instances` names the extra ones.
func (r *instanceGroupResource) refusesResize(ctx context.Context, p *plannedCreate, at plannedID, want instanceGroupModel, got *instancegroup.Group, ds *diag.Diagnostics) {
	counts, known := configuredPoolCounts(ctx, p.config, "size")
	if !known || !p.decides(ctx, path.Root(nameGroupReleaseInstances)) && p.open {
		p.open = true
		return
	}
	prior, d := instanceGroupState(ctx, *got, want, nil)
	if d.HasError() {
		p.open = true
		return
	}
	prior.observedGroup = got
	resp := &resource.UpdateResponse{}
	u := groupUpdate{
		scopedUpdate: scopedUpdate[instanceGroupModel]{ctx: ctx, plan: want, prior: prior, observed: prior, target: at.target()},
		group:        r.group(at.target(), deleteIdentity{id: at.id, uid: uidOf(got.Uid)}), resp: resp,
	}
	sizes, before, d := groupPoolCounts(ctx, want.NodePool, prior.NodePool)
	resp.Diagnostics.Append(d...)
	names := groupReleaseIDs(ctx, path.Root(nameGroupReleaseInstances), want.ReleaseInstances, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() && u.resizes(sizes, before, names) {
		if u.group.checkSettled(got, poolsToSettle(sizes, before, names)) != nil {
			p.open = true
			return
		}
		p.releases = u.planResize(got, sizes, before, names).release.pools()
	}
	ds.Append(resp.Diagnostics.Errors()...)
	ds.Append(refusePoolBounds(ctx, r.meta, at.region, got.ClusterType, poolResizeCounts{want: counts, have: before}, "size", false)...)
}

// unreleasable reads the hosts again that a takeover releases. One can have
// started to run since the plan.
func (r *instanceGroupResource) unreleasable(ctx context.Context, at plannedID, live createLookup, hosts map[string]string) (createRefusal, error) {
	got, isKind := live.object.(*instancegroup.Group)
	if !isKind || got == nil {
		return createRefusal{}, errMissingProof
	}
	present, err := r.group(at.target(), deleteIdentity{id: at.id, uid: live.uid}).presentHosts(ctx, got, hosts)
	if err != nil {
		return createRefusal{}, err
	}
	return refusedRelease(present.checkIdle()), nil
}

func refusedRelease(busy error) createRefusal {
	if busy == nil {
		return createRefusal{}
	}
	return createRefusal{releaseRefusal, busy.Error()}
}

func (r *instanceGroupResource) takeoverSettings(ctx context.Context, _ plannedID, got *instancegroup.Group, users bool) (any, error) {
	type pool struct {
		ID            string
		Desired, Held int64
		Known         bool
	}
	pools := make([]pool, 0, len(got.NodePools))
	for _, p := range got.NodePools {
		held, known := heldHosts(p)
		pools = append(pools, pool{p.NodePool, p.DesiredCount, held, known})
	}
	slices.SortFunc(pools, func(a, b pool) int { return cmp.Compare(a.ID, b.ID) })
	var access any
	if users {
		keys := clusterResource{resourceConfig: r.resourceConfig}
		access = keys.liveUsers(ctx, derefOrNil(got.SshAccess))
	}
	return []any{got.ClusterType, pools, access}, nil
}
