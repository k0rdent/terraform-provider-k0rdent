package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type clusterCreateObservation struct {
	uid, state     string
	firstExecution string
	latest         clusterNow
	sawActive      bool
	createdHere    bool
	// keep saves the create's provenance with its UID, since a poll can
	// learn the execution a 201 left out.
	keep bool
	// token is a durable create token. A read must carry it to name the UID
	// the create's answer left out.
	token string
}

func (o *clusterCreateObservation) proves(c k0rdent.Cluster) bool {
	return o.token == "" || createTokenOf(presentMap(c.Tags)) == o.token
}

func (o *clusterCreateObservation) see(c k0rdent.Cluster) {
	if uid := uidOf(c.Uid); o.uid == "" && o.proves(c) {
		o.uid = uid
	}
	o.latest = snapshotOfCluster(c)
	if o.firstExecution == "" && o.latest.uid == o.uid && o.latest.state == k0rdent.ClusterStateCreating &&
		o.latest.status == k0rdent.OperationStatusRunning {
		o.firstExecution = o.latest.execution
	}
	if state := stateString(c.State); state != "" {
		o.state = state
		o.sawActive = o.sawActive || state == string(k0rdent.ClusterStateActive)
	}
}

func (o *clusterCreateObservation) seeCreate(c k0rdent.Cluster) {
	if o.uid == "" {
		o.uid = uidOf(c.Uid)
	}
	o.see(c)
	if o.firstExecution == "" && o.latest.uid == o.uid {
		o.firstExecution = o.latest.execution
	}
}

func (o *clusterCreateObservation) record(ctx context.Context, resp *resource.CreateResponse) {
	if o.uid == "" {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(o.uid))...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, o.uid)...)
	if o.token != "" {
		resp.Diagnostics.Append(recordTokenCreate(ctx, resp.Private)...)
	}
	if o.keep && o.createdHere {
		resp.Diagnostics.Append(recordPendingCreate(ctx, resp.Private, pendingCreate{UID: o.uid, Execution: o.firstExecution})...)
	}
}

func (r *clusterResource) finishClusterCreate(ctx context.Context, create convergingCreate, target clusterTarget, plan tfsdk.Plan, model clusterModel, observed *clusterCreateObservation, resp *resource.CreateResponse) {
	ctx = trackSent(ctx)
	outcome, made, ds := create.run(ctx)
	resp.Diagnostics.Append(ds...)
	if observed.createdHere {
		noteSent(ctx, "create request")
	}
	if outcome == createAdoptAbsent {
		addAdoptAbsent(&resp.Diagnostics, create)
		return
	}
	if outcome == createFailed {
		return
	}
	keep := model.OnCreateTimeout.ValueString() == createTimeoutKeeps
	if !create.adoptOnly && !observed.createdHere && create.key.durableToken && !keep && observed.state == failedState {
		resp.Diagnostics.AddError("The cluster matching the create token is already failed",
			"Nothing was recorded or deleted. Set `adopt_only = true` with `on_create_timeout = \"keep\"` to record it before a destroy, or set `on_create_timeout = \"keep\"` to retain it on a normal apply.")
		return
	}
	resp.Diagnostics.Append(recordUnconfirmed(ctx, plan, &resp.State, made.id)...)
	setCreatedScope(ctx, target, &resp.State, &resp.Diagnostics)
	observed.keep = keep
	observed.record(ctx, resp)
	if resp.Diagnostics.HasError() || outcome == createUnconfirmed {
		return
	}
	if !create.adoptOnly {
		err := r.waitForCluster(ctx, target, made.id, "the cluster to finish creating", observed.read(r.reader(target, made.id)))
		observed.record(ctx, resp)
		if err != nil {
			observed.reportWait(ctx, resp, create.key, keep, err)
			return
		}
	}
	r.finishClusterReadback(ctx, target, made.id, model, observed, resp)
}

func (o *clusterCreateObservation) read(read stateRead[k0rdent.Cluster]) stateRead[k0rdent.Cluster] {
	return func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		got, httpResp, raw, err := read(ctx)
		if got != nil {
			// Under a create token, no read is readiness until one carrying it names the UID.
			if answered := uidOf(got.Uid); o.uid == "" && o.token != "" && (answered == "" || !o.proves(*got)) {
				return nil, httpResp, raw, &clusterIdentityError{phase: "poll", answered: answered, written: writtenSoFar(ctx)}
			}
			if o.uid != "" {
				if identityErr := heldClusterReadError(ctx, uidOf(got.Uid), o.uid, "poll"); identityErr != nil {
					return nil, httpResp, raw, identityErr
				}
			}
			o.see(*got)
		}
		return got, httpResp, raw, err
	}
}

type clusterIdentityError struct {
	phase, answered, held string
	// written is what the apply had sent when the read refused, as writtenSoFar says it.
	written string
}

func (e *clusterIdentityError) Error() string {
	if e.held == "" && e.answered == "" {
		return fmt.Sprintf("the cluster %s returned no UID, and the create's answer named none. %s Plan again", e.phase, e.written)
	}
	if e.held == "" {
		return fmt.Sprintf("the cluster %s returned UID %q without this configuration's create token, and the create's answer named no UID. %s Plan again", e.phase, e.answered, e.written)
	}
	if e.answered == "" {
		return fmt.Sprintf("the cluster %s returned no UID, but state holds %q. %s Plan again", e.phase, e.held, e.written)
	}
	return fmt.Sprintf("the cluster %s returned UID %q, but state holds %q. %s Plan again", e.phase, e.answered, e.held, e.written)
}

func addClusterIdentityError(ctx context.Context, diags *diag.Diagnostics) {
	diags.AddError("Could not confirm the cluster's identity", writtenSoFar(ctx)+" Plan again.")
}

// A resumed create may trust readiness only from the UID its state holds.
func readHeldCluster(read stateRead[k0rdent.Cluster], uid, phase string) stateRead[k0rdent.Cluster] {
	return func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		got, httpResp, raw, err := read(ctx)
		if got == nil {
			return got, httpResp, raw, err
		}
		if identityErr := heldClusterReadError(ctx, uidOf(got.Uid), uid, phase); identityErr != nil {
			return nil, httpResp, raw, identityErr
		}
		return got, httpResp, raw, err
	}
}

func heldClusterReadError(ctx context.Context, answered, held, phase string) error {
	if answered == "" || answered != held {
		return &clusterIdentityError{phase: phase, answered: answered, held: held, written: writtenSoFar(ctx)}
	}
	return nil
}

func unconfirmedClusterCreate(ctx context.Context, state clusterModel, private privateState) bool {
	lifecycle := state.State
	return state.OnCreateTimeout.ValueString() == createTimeoutKeeps && heldUID(ctx, private) != "" &&
		(lifecycle.IsNull() || lifecycle.ValueString() == creatingState)
}

// A kept row with no lifecycle state still needs a saved plan that can wait.
func planUnconfirmedResume(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || priorState(ctx, req.State) != "" {
		return
	}
	var state clusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !unconfirmedClusterCreate(ctx, state, req.Private) {
		return
	}
	planWaitOn(ctx, req, resp, "")
}

func (o *clusterCreateObservation) reportWait(ctx context.Context, resp *resource.CreateResponse, key createKey, keep bool, err error) {
	var failed failedClusterWait
	var identity *clusterIdentityError
	switch {
	case errors.As(err, &identity) && o.uid == "":
		// No read proved which cluster is this create's, so nothing is
		// recorded, and the token finds it at the next plan.
		resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
		addAdvisedError(&resp.Diagnostics, "Could not confirm the cluster's identity",
			"State records no cluster. The next plan with the same configuration finds this create's cluster by its create token.", err)
	case errors.As(err, &failed):
		mark := failedCreateMark{UID: o.uid, Execution: o.firstExecution, CompletedAt: o.latest.completed}
		if o.sawActive || !mark.matches(o.latest) {
			mark = failedCreateMark{}
		}
		reportClusterCreateWait(ctx, resp, keep, o.createdHere || !key.durableToken, mark, clusterCreateWaitSummary, err)
	case stillRunning(err) && !failedWhenStopped(err) && (keep || waitInterrupted(err) && key.durableToken):
		keepStoppedCreate(ctx, "cluster", ResourceName(clusterResourceSuffix), o.uid, &resp.State, err, &resp.Diagnostics)
	case keep && o.uid != "":
		var ds diag.Diagnostics
		addWaitError(&ds, clusterCreateWaitSummary, err)
		o.warnUnconfirmed(ctx, resp, ds)
	case stillRunning(err) && !failedWhenStopped(err) && o.token != "":
		// The next apply recovers by replacing it, so no untaint is advised.
		resp.Diagnostics.AddError("The cluster is still being created", redactDiagnosticText(err.Error()+requestIDLine(requestIDIn(err)))+
			"\n\nNothing was cancelled or deleted. Terraform marks the cluster tainted because its create returned this "+
			"error, so the next apply replaces it, and that destroy cancels or waits out what the platform is still "+
			"building, as `on_destroy_busy` says. With `on_create_timeout = \"keep\"`, a create that stops waiting is "+
			"recorded untainted and the next apply waits for the same cluster. If a create routinely takes this long, "+
			"raise `create` in the resource's `timeouts` block before applying.")
	case stillRunning(err) && !failedWhenStopped(err):
		addCreateStillRunning(&resp.Diagnostics, "cluster", ResourceName(clusterResourceSuffix), err, true)
	default:
		addWaitError(&resp.Diagnostics, clusterCreateWaitSummary, err)
	}
}

const clusterCreateWaitSummary = "The cluster did not become active"

func (r *clusterResource) finishClusterReadback(ctx context.Context, target clusterTarget, id string, plan clusterModel, observed *clusterCreateObservation, resp *resource.CreateResponse) {
	got, found, ds := r.readCreatedCluster(ctx, target, id, plan, observed)
	adopt := plan.AdoptOnly.ValueBool()
	keep := plan.OnCreateTimeout.ValueString() == createTimeoutKeeps
	// An identity error comes first: another UID's `failed` is no result.
	if !adopt && found && !ds.HasError() && got.State.ValueString() == failedState {
		observed.record(ctx, resp)
		reportClusterCreateWait(ctx, resp, keep, observed.createdHere, failedCreateMark{}, clusterCreateWaitSummary, failedClusterWait{
			error: fmt.Errorf("the cluster reads `failed`%s", got.failed.Detail), uid: got.uid, reason: got.failed.Reason,
		})
		return
	}
	if !found && !ds.HasError() {
		ds.AddError("The new cluster could not be read back", fmt.Sprintf("`createCluster` reported %q as created but reading it answered 404.", id))
	}
	if !adopt && found && !ds.HasError() && got.State.ValueString() != string(k0rdent.ClusterStateActive) {
		ds.AddError(clusterCreateWaitSummary, fmt.Sprintf("The cluster readback reports %q.", got.State.ValueString()))
	}
	// Create taints a row it errors on, so with keep, which adopt_only
	// requires, a refusal is a warning over the held UID.
	if ds.HasError() && keep && observed.uid != "" {
		observed.warnUnconfirmed(ctx, resp, ds)
		return
	}
	resp.Diagnostics.Append(ds...)
	if !ds.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &got)...)
		observed.record(ctx, resp)
		// The tag as a refresh of the held UID would record it, so the first
		// refresh leaves private state as the create did.
		resp.Diagnostics.Append(recordTokenTag(ctx, resp.Private, observed.uid, got.uid, got.createToken)...)
	}
}

func (r *clusterResource) readCreatedCluster(ctx context.Context, target clusterTarget, id string, plan clusterModel, observed *clusterCreateObservation) (clusterModel, bool, diag.Diagnostics) {
	m, found, ds := r.read(ctx, target, id, plan)
	if observed.uid != "" {
		if identityErr := heldClusterReadError(ctx, m.uid, observed.uid, "readback"); identityErr != nil {
			ds.AddError("Could not confirm the cluster's identity", identityErr.Error())
			return m, found, ds
		}
	}
	if !found {
		return m, false, ds
	}
	if observed.uid == "" {
		observed.uid = m.uid
	}
	if state := m.State.ValueString(); state != "" {
		observed.state = state
	}
	if ds.HasError() {
		return m, true, ds
	}
	users, reported, d := r.readSSHAccess(ctx, target, id, m.SSHAccess)
	ds.Append(d...)
	if reported && (!noSSHUsers(users) || noSSHUsers(m.SSHAccess)) {
		m.SSHAccess = users
	}
	m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &ds)
	return m, true, ds
}

func (o *clusterCreateObservation) warnUnconfirmed(ctx context.Context, resp *resource.CreateResponse, ds diag.Diagnostics) {
	o.record(ctx, resp)
	last := "The platform hasn't reported a lifecycle state."
	if o.state != "" {
		last = fmt.Sprintf("The last observed lifecycle state was `%s`.", o.state)
	}
	// Stale readiness must not satisfy an active postcondition.
	if o.state != "" && o.state != string(k0rdent.ClusterStateActive) {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("state"), types.StringValue(o.state))...)
	}
	for _, d := range ds.Errors() {
		resp.Diagnostics.AddWarning("Could not confirm the cluster after create", redactDiagnosticText(d.Summary()+": "+d.Detail())+
			"\n\n"+last+" State records the cluster UID untainted. Nothing was deleted. Plan again to refresh it. Use a `self.state == \"active\"` postcondition to fail the run when readiness isn't confirmed.")
	}
	resp.Diagnostics.Append(ds.Warnings()...)
}
