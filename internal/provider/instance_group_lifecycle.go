package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (r *instanceGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan instanceGroupModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, instanceGroupStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	pools := instanceGroupPoolsFrom(ctx, plan.NodePool, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(pools) == 0 {
		resp.Diagnostics.AddError(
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
	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	body.DisplayName, body.Description = md.DisplayName, md.Description
	targets := groupPoolTargets(pools, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body.NodePools = targets.CreatePools()

	create := convergingCreate{
		key: key, kind: instanceGroupKind, what: "create the instance group",
		resourceName: ResourceName(instanceGroupResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			result, sendErr := r.meta.instanceGroupScope().Client.CreateInstanceGroup(ctx, target.region, target.project, body)
			created, response, raw, err := sdkResult(result, sendErr)
			if created == nil && statusOf(response) == http.StatusCreated {
				return createAnswer{err: sendErr}
			}
			answer := createAnswer{resp: response, body: raw, err: err}
			if created != nil {
				answer.id, answer.uid = created.Id, uidOf(created.Uid)
			}
			return answer
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, id), func(found *instancegroup.Group) (string, string) {
				return "", uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("instanceGroupId"),
		// An address pool changed during the create, and the contract says to retry it.
		retryOn:   []string{conflictVersion},
		retryWait: r.meta.Wait,
	}
	var last *instancegroup.Group
	createFinish[instanceGroupModel]{
		operation: "createInstanceGroup", target: target,
		reportWait: func(diags *diag.Diagnostics, summary string, err error) {
			addAdvisedError(diags, summary, missingSSHAccessAdvice(plan.SSHAccess, last), err)
		},
		wait: func(ctx context.Context, id string) error {
			return instanceGroupStates.awaitSettled(ctx, r.meta.Wait, "the instance group to finish provisioning",
				func(ctx context.Context) (*instancegroup.Group, *http.Response, []byte, error) {
					body, resp, raw, err := r.reader(target, id)(ctx)
					last = cmp.Or(body, last)
					return body, resp, raw, err
				})
		},
		read: func(ctx context.Context, id string) (instanceGroupModel, bool, diag.Diagnostics) {
			m, found, diags := r.readAfterCreate(ctx, target, id, plan)
			m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &diags)
			return m, found, diags
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, fingerprintsOf(sentKeys(sshAccess)))...)
	}
}

func (r *instanceGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	prior, state, kept := r.ops().refresh(ctx, req, resp)
	if !kept {
		return
	}
	resp.Diagnostics.Append(recordReleased(ctx, resp.Private, state.SSHAccessHeld)...)
	resp.Diagnostics.Append(holdKeysInState(ctx, resp.Private, state.SSHAccess)...)
	resp.Diagnostics.Append(holdPlatformFingerprints(ctx, r.meta, resp.Private, state.SSHAccess, prior.SSHAccess.IsNull())...)
}

func (r *instanceGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	if refuseUncheckedKeys(ctx, req.Private, &resp.Diagnostics) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, "the instance group to finish provisioning")
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	id := state.ID.ValueString()
	leftFailed := false
	if update.changed {
		result, sendErr := r.meta.instanceGroupScope().Client.UpdateInstanceGroup(ctx, target.region, target.project, id,
			k0rdent.InstanceGroupUpdateRequest{
				DisplayName: update.metadata.DisplayName,
				Description: update.metadata.Description,
			})
		updated, response, raw, err := sdkResult(result, sendErr)
		if updated == nil {
			addAPIError(&resp.Diagnostics, "update the instance group", response, raw, err)
			return
		}
		// The PATCH leaves a failed group failed. One that failed since the plan is still waited on.
		leftFailed = state.State.ValueString() == string(k0rdent.InstanceGroupStateFailed) &&
			statusOf(response) == http.StatusOK && updated.State != nil &&
			*updated.State == k0rdent.InstanceGroupStateFailed
	}

	scaled, diags := r.scaleUp(ctx, target, id, plan, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if scaled || (update.changed && !leftFailed) {
		if err := r.waitForSettled(ctx, target, id, "the instance group to settle"); err != nil {
			addWaitError(&resp.Diagnostics, "The instance group did not settle after the change", err)
			return
		}
	}

	o.readBack(ctx, target, plan, state, "the instance group to settle", "The instance group did not settle after the change", resp)
}

func (r *instanceGroupResource) scaleUp(ctx context.Context, target clusterTarget, id string, plan, state instanceGroupModel) (bool, diag.Diagnostics) {
	want, have, diags := groupPoolCounts(ctx, plan.NodePool, state.NodePool)
	if diags.HasError() {
		return false, diags
	}

	added := addedPoolIDs(want, have)
	if len(added) > 0 {
		held, err := r.platformPools(ctx, target, id)
		if err != nil {
			addAdvisedError(&diags, "Could not read the instance group's pools",
				fmt.Sprintf("`node_pool` names pools that state doesn't hold, and reading %q to size them "+
					"failed, so nothing was scaled. Run `terraform apply` again.", id), err)
			return false, diags
		}
		for _, poolID := range added {
			current, ok := held[poolID]
			if !ok {
				addNoPoolError(&diags, id, poolID, held)
				return false, diags
			}
			if want[poolID] < current {
				diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(poolID),
					fmt.Sprintf("Pool %q holds more hosts than configured", poolID),
					fmt.Sprintf("The platform says pool %q asks for %d hosts, and `node_pool` names %d. "+
						"There is no in-place shrink, and the plan couldn't read the group to plan a "+
						"replacement, so nothing was changed. Run `terraform plan` again, which plans the "+
						"replacement, or set the size to %d.", poolID, current, want[poolID], current))
				return false, diags
			}
			have[poolID] = current
		}
	}

	grown, _ := retainedPoolChanges(want, have)
	targets := groupPoolTargets(grown, &diags)
	if diags.HasError() || targets.Len() == 0 {
		return false, diags
	}
	return true, r.scaleOnce(ctx, target, id, state.UID.ValueString(), targets.ScaleUpRequest())
}

func groupPoolTargets(counts map[string]int64, diags *diag.Diagnostics) instancegroup.PoolTargets {
	targets, invalid := instancegroup.NewPoolTargets(counts)
	if invalid != nil {
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(invalid.Pool).AtName("size"),
			"Instance group pool size is out of range", invalid.Error())
	}
	return targets
}

// A lifecycle 409 is waited out. A 503 is tolerated only for the provisional window, since some never clear.
func (r *instanceGroupResource) scaleOnce(ctx context.Context, target clusterTarget, id, uid string, body k0rdent.InstanceGroupScaleRequest) diag.Diagnostics {
	var diags diag.Diagnostics

	var admitted bool
	blocked, attempt := "", 0
	err := awaitAdmitted(ctx, r.meta.Wait, "the instance group to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			attempt++
			if err := r.confirmScaleResend(ctx, target, id, uid, attempt); err != nil {
				return nil, nil, sendRefused{err}
			}
			result, sendErr := r.meta.instanceGroupScope().Client.ScaleInstanceGroup(ctx, target.region, target.project, id, body)
			admitted = result.Decoded()
			return sdkHTTPResult(result.Answer, sendErr)
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if admitted {
				return true, nil, nil
			}
			var refusal *k0rdent.APIError
			if !errors.As(k0rdent.CheckResponse(resp, raw), &refusal) {
				return false, nil, answeredWithout(resp, instanceGroupKind)
			}
			switch {
			case refusal.StatusCode == http.StatusUnprocessableEntity && r.confirmedGroupScale(ctx, target, id, uid, body):
				return true, nil, nil
			case refusal.StatusCode == http.StatusServiceUnavailable:
				logScaleRetry(ctx, id, attempt, refusal)
				return false, refusal, provisionalFailure{err: refusal}
			case isLifecycleConflict(refusal):
				var err error
				blocked, err = r.checkGroupScaleConflict(ctx, target, id, refusal)
				if err != nil {
					return false, nil, err
				}
			default:
				return false, nil, refusal
			}
			logScaleRetry(ctx, id, attempt, refusal)
			return false, refusal, nil
		})
	if err == nil {
		return diags
	}
	addAdvisedError(&diags, "Could not scale the instance group", scaleAdvice(err, blocked), err)
	return diags
}

func (r *instanceGroupResource) confirmScaleResend(ctx context.Context, target clusterTarget, id, uid string, attempt int) error {
	if attempt == 1 || uid == "" {
		return nil
	}
	group, resp, raw, err := r.reader(target, id)(ctx)
	switch {
	case err != nil && ctx.Err() == nil && gatewayOrDrop(nil, err):
		return provisionalFailure{err: err}
	case err != nil:
		return err
	case group != nil:
	case isNotFound(resp, raw):
		return fmt.Errorf("the instance group %q disappeared before the scale resend", id)
	case resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || gatewayOrDrop(resp, nil)):
		return provisionalFailure{err: k0rdent.CheckResponse(resp, raw)}
	default:
		if refused := k0rdent.CheckResponse(resp, raw); refused != nil {
			return refused
		}
		return answeredWithout(resp, instanceGroupKind)
	}
	if moved := (deleteIdentity{id: id, uid: uid}).check(instanceGroupKind, uidOf(group.Uid)); moved != nil {
		return fmt.Errorf("the instance group changed identity before the scale resend: %w", moved)
	}
	return nil
}

func (r *instanceGroupResource) checkGroupScaleConflict(ctx context.Context, target clusterTarget, id string, refusal *k0rdent.APIError) (string, error) {
	group, resp, raw, err := r.reader(target, id)(ctx)
	switch {
	case err != nil && ctx.Err() == nil && gatewayOrDrop(nil, err):
		return "", provisionalFailure{err: err}
	case err != nil:
		return "", err
	case group != nil:
	case isNotFound(resp, raw):
		return "", refusal
	case resp != nil && (resp.StatusCode == http.StatusServiceUnavailable || gatewayOrDrop(resp, nil)):
		return "", provisionalFailure{err: k0rdent.CheckResponse(resp, raw)}
	default:
		if refused := k0rdent.CheckResponse(resp, raw); refused != nil {
			return "", refused
		}
		return "", answeredWithout(resp, instanceGroupKind)
	}
	state, reported := instanceGroupStates.stateOf(group)
	if !reported {
		return "", refusal
	}
	switch k0rdent.InstanceGroupState(state) {
	case k0rdent.InstanceGroupStateActive, k0rdent.InstanceGroupStateCreating, k0rdent.InstanceGroupStateUpdating:
		return "", nil
	case k0rdent.InstanceGroupStateFailed, k0rdent.InstanceGroupStateDeleting, k0rdent.InstanceGroupStateDeleted:
		return state, refusal
	default:
		return "", unknownStateError(instanceGroupKind, state)
	}
}

func (r *instanceGroupResource) confirmedGroupScale(ctx context.Context, target clusterTarget, id, uid string, body k0rdent.InstanceGroupScaleRequest) bool {
	requested := derefOrNil(body.NodePools)
	if len(requested) == 0 {
		return false
	}
	group, _, _, err := r.reader(target, id)(ctx)
	if err != nil || group == nil || group.State == nil || group.NodePools == nil {
		return false
	}
	switch *group.State {
	case k0rdent.InstanceGroupStateActive, k0rdent.InstanceGroupStateUpdating:
	default:
		return false
	}
	if uid != "" && uidOf(group.Uid) != uid {
		return false
	}
	pools := make(map[string]instancegroup.NodePool, len(group.NodePools))
	for _, pool := range group.NodePools {
		pools[pool.NodePool] = pool
	}
	for _, want := range requested {
		pool, ok := pools[want.NodePool]
		held, reported := pool.HeldCount()
		if !ok || !reported || pool.DesiredCount != int64(want.Size) || held != int64(want.Size) {
			return false
		}
	}
	return true
}

func logScaleRetry(ctx context.Context, id string, attempt int, refusal *k0rdent.APIError) {
	tflog.Info(ctx, "the platform has not admitted the instance group scale yet, retrying", map[string]any{
		nameInstanceGroup: id,
		nameAttempt:       attempt,
		nameStatus:        refusal.StatusCode,
		"request_id":      refusal.RequestID,
	})
}
