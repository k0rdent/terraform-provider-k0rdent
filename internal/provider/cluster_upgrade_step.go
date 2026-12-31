package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type upgradeStepPlan struct {
	bound               string
	route               upgradeRoute
	at, have, wantPools map[string]int
}

// from is the version the cluster is bound to before the step.
func (s upgradeStepPlan) from() int32 { return s.route.bounds[0].number }

// next is the version the step upgrades to.
func (s upgradeStepPlan) next() k0rdent.ClusterTypeVersion { return s.route.steps[0] }

// clusterRecording is where a cluster write records what it reads back: the
// held cluster, the plan its readback projects over, and the state and
// private data it records into.
type clusterRecording struct {
	h       heldCluster
	plan    clusterModel
	state   *tfsdk.State
	private privateWriter
	// unadded is the pools an upgrade plan adds to `node_pool` that prior
	// state did not manage. Record them only when the platform reports them.
	unadded map[string]bool
}

// over keeps the recorded binding and gives omitted pools their last
// confirmed values. A planned count doesn't show that a scale ran.
func (rec clusterRecording) over(ctx context.Context, c *cluster.Observation) clusterModel {
	plan := recordedOver(ctx, rec.plan, rec.state)
	if c == nil || !hasKnownValue(plan.NodePool) {
		return plan
	}
	reported, pools := livePools(*c), plan.NodePool.Elements()
	var recorded types.Map
	rec.state.GetAttribute(ctx, path.Root(nameNodePool), &recorded)
	held := recorded.Elements()
	for id, planned := range pools {
		if _, has := reported[id]; has {
			continue
		}
		switch {
		case held[id] != nil:
			pools[id] = held[id]
		case rec.unadded[id]:
			delete(pools, id)
		default:
			if pool, ok := planned.(types.Object); ok && hasKnownValue(pool) {
				fields := pool.Attributes()
				fields[nameNodeCount] = types.Int64Null()
				pools[id] = types.ObjectValueMust(pool.AttributeTypes(ctx), fields)
			}
		}
	}
	plan.NodePool = types.MapValueMust(plan.NodePool.ElementType(ctx), pools)
	return plan
}

func (r *clusterResource) takeStep(ctx context.Context, recording clusterRecording, step upgradeStepPlan, busy *upgradeBusy, diags *diag.Diagnostics) (reached string, again bool) {
	h := recording.h
	now := map[string]int{}
	for pool, k := range step.at {
		if k == 0 {
			now[pool] = step.wantPools[pool]
		}
	}
	up, down := poolChanges(now, step.have)
	observed, _, scaleDiags := r.applyScale(ctx, recording, up, down)
	if diags.Append(scaleDiags...); diags.HasError() {
		if !observed {
			r.recordReached(ctx, recording)
		}
		return "", false
	}

	from, to := step.from(), *step.next().Version
	reached, again, waitErr := r.upgradeStep(ctx, h, step, busy, diags)
	if again {
		return "", true
	}
	if reached == "" {
		failed := r.recordReached(ctx, recording)
		if waitErr != nil {
			upgradeWaitError(diags, waitErr, from, to, failed)
		}
	}
	return reached, false
}

// Keep the observation that identified our failed operation. A fresh
// read could already describe a later scale.
func (r *clusterResource) applyScale(ctx context.Context, recording clusterRecording, up, down k0rdent.ClusterScaleRequest) (observed, partial bool, diags diag.Diagnostics) {
	h, st := recording.h, recording.state
	failed, partial, diags := r.scaleEach(ctx, h, up, down)
	if failed == nil {
		return false, partial, diags
	}
	reached, d := r.model(ctx, clusterObservationAt{h.target, failed}, recording.over(ctx, failed), false, recording.private)
	diags.Append(d...)
	if !d.HasError() {
		diags.Append(st.Set(ctx, &reached)...)
	}
	return !d.HasError(), partial, diags
}

// The wait may have spent ctx's deadline, so this read gets a minute of its own.
func (r *clusterResource) recordReached(ctx context.Context, recording clusterRecording) bool {
	h := recording.h
	readCtx, cancel := outliveOperation(ctx, time.Minute)
	defer cancel()
	answer := h.get(readCtx)
	reached, found, d := r.projectAnswer(readCtx, answer, recording.over(ctx, answer.cluster), clusterAnswerProjection{phase: "upgrade readback", action: opReadCluster}, recording.private)
	if !found || d.HasError() || recording.state.Set(ctx, &reached).HasError() {
		return false
	}
	return reached.State.ValueString() == string(k0rdent.ClusterStateFailed)
}

// Readbacks use the recorded binding and Kubernetes version.
func recordedOver(ctx context.Context, plan clusterModel, st *tfsdk.State) clusterModel {
	var recorded clusterModel
	if st.Get(ctx, &recorded).HasError() {
		return plan
	}
	plan.ClusterTypeResolved, plan.KubernetesVersion = recorded.ClusterTypeResolved, recorded.KubernetesVersion
	return plan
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

func (r *clusterResource) upgradeStep(ctx context.Context, h heldCluster, step upgradeStepPlan, busy *upgradeBusy, diags *diag.Diagnostics) (reached string, again bool, waitErr error) {
	from, next := step.from(), step.next()
	ctx = context.WithValue(busy.forStep(ctx, uidOf(next.VersionId)), clusterUpgradeRequestKey{}, true)
	result, sendErr := managedWrite(ctx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
		return r.meta.clusterScope().Client.UpgradeCluster(ctx, h.target.region, h.target.project, h.id,
			k0rdent.UpgradeClusterRequest{ClusterTypeVersionId: next.VersionId})
	})
	answer := sdkAnswer(result.Answer, sendErr)
	resp, raw, err := answer.result()
	if errors.Is(err, errClusterUpgradeSatisfied) {
		return "", true, nil
	}
	if err != nil {
		addAPIError(diags, opUpgradeCluster, nil, nil, err)
		return "", false, nil
	}
	if !result.Decoded() {
		again, state, busyErr := r.afterRefusedUpgrade(ctx, h, result.Answer, busy)
		switch {
		case again:
			return "", true, nil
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
					redactDiagnosticText(busyErr.Error()+errorRequestIDs(busyErr)))
			}
			return "", false, nil
		}
		r.upgradeRefused(ctx, h, step, answer, diags)
		return "", false, nil
	}
	noteSent(ctx, "upgrade request")
	reached, err = r.waitForUpgradeStep(ctx, h, step, executionOf(&result.Value), diags)
	return reached, false, err
}

func (r *clusterResource) waitForUpgradeStep(ctx context.Context, h heldCluster, step upgradeStepPlan, execution string, diags *diag.Diagnostics) (string, error) {
	bound, next := step.bound, step.next()
	read := afterAcceptedWrite(r.meta.Wait, h.reader("upgrade poll"))
	var lastInFlight string
	settled, err := r.observeClusterSettlement(ctx, h, fmt.Sprintf("the cluster to finish upgrading to version %d", *next.Version),
		func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
			body, resp, raw, err := read(ctx)
			if body != nil && cluster.LifecycleState(*body) == k0rdent.ClusterStateUpdating {
				lastInFlight = executionOf(body)
			}
			return body, resp, raw, err
		}, clusterReadStates)
	if err != nil {
		return "", err
	}
	return verifiedUpgradeBinding(settled, bound, next, execution, lastInFlight, diags), nil
}

// A later read can already show another writer's binding.
func verifiedUpgradeBinding(settled *cluster.Observation, bound string, next k0rdent.ClusterTypeVersion, execution, lastInFlight string, diags *diag.Diagnostics) string {
	observed := executionOf(settled)
	if settled.Operation == nil {
		observed = lastInFlight
	}
	if execution == "" || observed != execution {
		diags.AddError(fmt.Sprintf("The platform did not identify the upgrade to version %d as this apply's own operation", *next.Version),
			"Nothing further was sent. Planning again continues from the cluster's current version.")
		return ""
	}
	head, _, _ := strings.Cut(bound, versionsSegment)
	expected := head + versionsSegment + uidOf(next.VersionId)
	live := deref(settled.ClusterType)
	if clusterTypeRefEquivalent(expected, live) == refMismatch {
		diags.AddError(fmt.Sprintf("The upgrade step to version %d did not take effect", *next.Version), redactDiagnosticText(fmt.Sprintf(
			"The upgrade wait ended with the cluster bound to %q. Nothing further was sent.", live)))
		return ""
	}
	return live
}

func (r *clusterResource) finishUpgradeScale(ctx context.Context, recording clusterRecording, want, have map[string]int) diag.Diagnostics {
	for _, id := range sortedKeys(want) {
		if _, found := have[id]; found {
			continue
		}
		if want[id] > 0 {
			var diags diag.Diagnostics
			diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(id), "Could not confirm the node pool count after the upgrade",
				fmt.Sprintf("The platform doesn't list pool %q. Plan again when the platform reports the pool.", id))
			return diags
		}
		delete(want, id)
	}
	up, down := poolChanges(want, have)
	recorded, partial, diags := r.applyScale(ctx, recording, up, down)
	if partial && !recorded {
		r.recordReached(ctx, recording)
	}
	return diags
}

func (r *clusterResource) upgradeRefused(ctx context.Context, h heldCluster, step upgradeStepPlan, answer sdkHTTPAnswer, diags *diag.Diagnostics) {
	typeID, _ := refTypeAndVersion(step.bound)
	from, next := step.from(), step.next()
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
	vb := newVersionBounds(to, version.NodePools)
	for _, pool := range sortedKeys(have) {
		if !vb.fits(pool, have[pool]) {
			return pool, have[pool], vb.allows(pool), true
		}
	}
	return "", 0, "", false
}
