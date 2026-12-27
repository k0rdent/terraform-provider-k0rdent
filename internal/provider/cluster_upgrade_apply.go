package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *clusterResource) upgrade(ctx context.Context, h heldCluster, plan clusterModel, st *tfsdk.State) diag.Diagnostics {
	var diags diag.Diagnostics
	want := plan.ClusterType.ValueString()
	wantPools, d := clusterPoolsFromModel(ctx, plan.NodePool)
	diags.Append(d...)
	if diags.HasError() {
		return diags
	}
	if err := r.waitForCluster(ctx, h, "the cluster to settle before upgrading", h.reader("upgrade preflight")); err != nil {
		addWaitError(&diags, "The cluster did not settle before the upgrade", err)
		return diags
	}

	attempted := ""
	busy := &upgradeBusy{}
	for {
		bound, have, ok := r.recordPass(ctx, h, plan, st, &diags)
		if !ok {
			return diags
		}
		if change, _ := classifyRefChange(want, bound, ""); change == refUnchanged {
			up, down := poolChanges(wantPools, have)
			diags.Append(r.scaleEach(ctx, h, up, down)...)
			return diags
		}

		typeID, boundVersion := refTypeAndVersion(bound)
		if boundVersion == attempted {
			diags.AddError("The upgrade settled without changing the version",
				redactDiagnosticText(fmt.Sprintf("The platform reports the cluster `active` and still bound to %s after an "+
					"upgrade was accepted. Nothing was deleted.", bound)))
			return diags
		}
		rt, at, ok := r.replan(ctx, h.target, want, bound, have, wantPools, &diags)
		if !ok {
			return diags
		}
		step := upgradeStepPlan{typeID: typeID, route: rt, at: at, have: have, wantPools: wantPools}
		took, again := r.takeStep(ctx, h, plan, st, step, busy, &diags)
		if !took {
			return diags
		}
		if again {
			// Another run's operation was waited out and may have moved the version, so the step isn't counted.
			continue
		}
		attempted = boundVersion
	}
}

func (r *clusterResource) takeStep(ctx context.Context, h heldCluster, plan clusterModel, st *tfsdk.State, step upgradeStepPlan, busy *upgradeBusy, diags *diag.Diagnostics) (took, again bool) {
	now := map[string]int{}
	for pool, k := range step.at {
		if k == 0 {
			now[pool] = step.wantPools[pool]
		}
	}
	up, down := poolChanges(now, step.have)
	if diags.Append(r.scaleEach(ctx, h, up, down)...); diags.HasError() {
		r.recordReached(ctx, h, plan, st)
		return false, false
	}

	from, to := step.route.bounds[0].number, *step.route.steps[0].Version
	accepted, again, waitErr := r.upgradeStep(ctx, h, step.typeID, from, step.route.steps[0], busy, diags)
	if again {
		return true, true
	}
	if !accepted || waitErr != nil {
		failed := r.recordReached(ctx, h, plan, st)
		if waitErr != nil {
			upgradeWaitError(diags, waitErr, from, to, failed)
		}
		return false, false
	}
	return true, false
}

func upgradeWaitError(diags *diag.Diagnostics, waitErr error, from, to int32, failed bool) {
	if failed {
		addAdvisedError(diags, fmt.Sprintf("The cluster is failed at version %d of its ClusterType", from),
			fmt.Sprintf("The upgrade to version %d did not complete, and the platform reports the cluster "+
				"`failed` and still bound to version %d, which state now records. The platform does not "+
				"retry an upgrade from `failed` and has no call to resume one, so applying again can't "+
				"continue it. Nothing was deleted.", to, from), waitErr)
		return
	}
	advice := fmt.Sprintf("State records the version the platform reports, version %d unless the upgrade has "+
		"since finished. Nothing was deleted.", from)
	if errors.Is(waitErr, errWaitTimeout) {
		advice += " " + changeKeepsRunning
	}
	addAdvisedError(diags, fmt.Sprintf("The upgrade to version %d did not settle", to), advice, waitErr)
}

func (r *clusterResource) upgradeStep(ctx context.Context, h heldCluster, typeID string, from int32, next k0rdent.ClusterTypeVersion, busy *upgradeBusy, diags *diag.Diagnostics) (accepted, again bool, waitErr error) {
	result, sendErr := r.meta.clusterScope().Client.UpgradeCluster(ctx, h.target.region, h.target.project, h.id,
		k0rdent.UpgradeClusterRequest{ClusterTypeVersionId: next.VersionId})
	answer := sdkAnswer(result.Answer, sendErr)
	resp, raw, err := answer.result()
	if err != nil {
		addAPIError(diags, opUpgradeCluster, nil, nil, err)
		return false, false, nil
	}
	if !result.Decoded() {
		again, state, busyErr := r.afterRefusedUpgrade(ctx, h, result.Answer, busy)
		switch {
		case again:
			return false, true, nil
		case busyErr != nil:
			var refused diag.Diagnostics
			addAPIError(&refused, opUpgradeCluster, resp, raw, nil)
			advice := fmt.Sprintf("The platform refused the upgrade to version %d because the cluster was "+
				"`%s`, busy with another operation, so this apply waited for it to finish, and the update "+
				"timeout ran out first. This step changed nothing: the cluster is at version %d, which state "+
				"records. Nothing was deleted. Apply again once the cluster reads `active`, or raise "+
				"`timeouts.update`.", *next.Version, state, from)
			for _, d := range refused.Errors() {
				diags.AddError(d.Summary(), d.Detail()+"\n\n"+advice+"\n\n"+
					redactDiagnosticText(busyErr.Error()+requestIDLine(requestIDIn(busyErr))))
			}
			return false, false, nil
		}
		r.upgradeRefused(ctx, h, typeID, from, next, answer, diags)
		return false, false, nil
	}
	noteSent(ctx, "upgrade request")
	return true, false, r.waitForCluster(ctx, h, fmt.Sprintf("the cluster to finish upgrading to version %d", *next.Version), h.reader("upgrade poll"))
}

type upgradeBusy struct {
	waits         int
	resentSettled bool
}

func (r *clusterResource) afterRefusedUpgrade(ctx context.Context, h heldCluster, up k0rdent.HTTPResulter, busy *upgradeBusy) (again bool, state k0rdent.ClusterState, err error) {
	resp, raw := up.HTTPResult()
	if statusOf(resp) != http.StatusConflict {
		return false, "", nil
	}
	var refusal *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(resp, raw), &refusal) && refusal.Reason == "PROJECT_REGION_MISMATCH" {
		return false, "", nil
	}
	read := h.nowReader(func(_ context.Context, a clusterAnswer) (clusterNow, error) {
		if !a.accepted() {
			return clusterNow{}, nil
		}
		return a.snapshot(), nil
	})
	now, readErr := read(ctx)
	if readErr != nil {
		tflog.Debug(ctx, "could not read the cluster after a refused upgrade step, so the refusal stands",
			map[string]any{nameCluster: h.id, nameError: redactDiagnosticText(readErr.Error())})
		return false, "", nil //nolint:nilerr // the refusal is what's reported, as busyDependency does
	}
	if !now.found {
		return false, "", nil
	}
	active := now.state == k0rdent.ClusterStateActive
	if !active && !cancellable(now.state) {
		return false, "", nil
	}
	if active && busy.resentSettled {
		return false, "", nil
	}
	if pauseErr := busy.pauseBeforeRetry(ctx, r.meta.Wait, active); pauseErr != nil {
		return false, now.state, pauseErr
	}
	if active {
		busy.resentSettled = true
		tflog.Info(ctx, "the platform refused the upgrade step, and the cluster already reads active, "+
			"so it's sent once more", withRequestID(map[string]any{nameCluster: h.id}, resp, raw))
		return true, "", nil
	}
	busy.waits++
	tflog.Info(ctx, "the platform refused the upgrade step while the cluster runs another operation, "+
		"so it's planned again once that finishes", withRequestID(map[string]any{
		nameCluster: h.id, nameState: string(now.state), nameExecution: now.execution, "waits": busy.waits,
	}, resp, raw))
	after, err := waitForClusterOperation(ctx, r.meta.Wait, "the cluster's other operation to finish", read, nil)
	if err != nil {
		return false, now.state, err
	}
	return after.found, "", nil
}

func (b upgradeBusy) pauseBeforeRetry(ctx context.Context, cfg waitConfig, settled bool) error {
	attempt := b.waits - 1
	if settled {
		attempt = 0
	}
	if attempt < 0 {
		return nil
	}
	return sleepOrCancel(ctx, fullJitter(backoffCeiling(cfg, attempt, time.Minute)))
}

func (r *clusterResource) upgradeRefused(ctx context.Context, h heldCluster, typeID string, from int32, next k0rdent.ClusterTypeVersion, answer sdkHTTPAnswer, diags *diag.Diagnostics) {
	resp, raw := answer.response, answer.body
	checked := k0rdent.CheckResponse(resp, raw)
	var apiErr *k0rdent.APIError
	if !errors.As(checked, &apiErr) {
		addAPIError(diags, opUpgradeCluster, resp, raw, nil)
		return
	}
	to := *next.Version
	unchanged := fmt.Sprintf("This step changed nothing: the cluster is at version %d, which state records.", from)
	switch apiErr.StatusCode {
	case http.StatusNotFound:
		if !apiErr.IsServiceNotFound() {
			addAdvisedError(diags, "Could not upgrade the cluster", unchanged, checked)
			return
		}
		addAdvisedError(diags, fmt.Sprintf("The platform does not find version %d under this cluster's ClusterType", to),
			"The version may have been withdrawn since the plan, so plan again. "+unchanged, checked)
	case http.StatusConflict:
		addAdvisedError(diags, "The cluster cannot be upgraded in its current state",
			"The platform admits an upgrade only from `active`. A cluster that is `creating`, "+
				"`updating` or `deleting` is busy with another change, so apply again once it settles. "+
				"A `failed` cluster can't be upgraded, and the platform has no call to retry or resume "+
				"an upgrade. "+unchanged+" Nothing was deleted.", checked)
	case http.StatusUnprocessableEntity:
		if pool, count, allows, ok := r.outsideBounds(ctx, h, typeID, to, next); ok {
			addAdvisedError(diags, fmt.Sprintf("Upgrading to version %d would put a node pool outside its bounds", to),
				fmt.Sprintf("Node pool %q has %d nodes and %s. The platform refuses an upgrade the "+
					"cluster's current node counts do not fit. Set `node_pool[%q].node_count` to a count "+
					"every version on the way allows and apply again. %s", pool, count, allows, pool, unchanged), checked)
			return
		}
		addAdvisedError(diags, fmt.Sprintf("The platform refused the upgrade to version %d", to),
			"An upgrade must name the cluster's next available version of the same ClusterType. The "+
				"version list may have changed since the plan, so plan again. "+unchanged, checked)
	case http.StatusGatewayTimeout:
		addAdvisedError(diags, fmt.Sprintf("The upgrade to version %d was staged but did not start", to),
			fmt.Sprintf("The platform recorded the target and could not start the upgrade workflow. The "+
				"cluster stays `updating` until the platform's reconciler settles it, so this provider "+
				"stopped rather than wait on a workflow that may not exist. Nothing was deleted, and state "+
				"records version %d, the version the cluster is bound to. Apply again once the cluster "+
				"reads `active`.", from), checked)
	default:
		addAPIError(diags, opUpgradeCluster, resp, raw, nil)
	}
}

func (r *clusterResource) outsideBounds(ctx context.Context, h heldCluster, typeID string, to int32, next k0rdent.ClusterTypeVersion) (pool string, count int, allows string, ok bool) {
	var ignored diag.Diagnostics
	version, found := readHistoryVersion(ctx, r.meta, h.target.region, typeID, next, &ignored)
	if !found {
		return "", 0, "", false
	}
	have, found := r.settledCounts(ctx, h, &ignored)
	if !found {
		return "", 0, "", false
	}
	vb := upgradeBounds(to, version.NodePools)
	for _, pool := range sortedKeys(have) {
		if !vb.fits(pool, have[pool]) {
			return pool, have[pool], vb.allows(pool), true
		}
	}
	return "", 0, "", false
}
