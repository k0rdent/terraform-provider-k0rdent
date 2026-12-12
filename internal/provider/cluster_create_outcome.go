package provider

import (
	"cmp"
	"context"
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
	// A poll must prove the token before supplying a UID the create left out.
	token string
}

func (o *clusterCreateObservation) proves(c k0rdent.Cluster) bool {
	return o.token == "" || matchesCreateToken(o.token, createTokenOf(presentMap(c.Tags)))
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
	o.uid = cmp.Or(o.uid, uidOf(c.Uid))
	o.see(c)
	if o.latest.uid == o.uid {
		o.firstExecution = cmp.Or(o.firstExecution, o.latest.execution)
	}
}

func (r *clusterResource) finishClusterCreate(ctx context.Context, create convergingCreate, target clusterTarget, plan tfsdk.Plan, model clusterModel, observed *clusterCreateObservation, resp *resource.CreateResponse) {
	ctx = trackSent(ctx)
	run := create.run
	adoptOnly := model.AdoptOnly.ValueBool()
	if adoptOnly {
		run = create.adoptCluster
	}
	outcome, made, ds := run(ctx)
	resp.Diagnostics.Append(ds...)
	if observed.createdHere {
		noteSent(ctx, "create request")
	}
	if outcome == createFailed {
		return
	}
	f := createFacts{stage: createClaim, adopt: adoptOnly, created: observed.createdHere,
		token: create.key.durableToken, keep: model.OnCreateTimeout.ValueString() == createTimeoutKeeps, state: observed.state}
	claim := decideCreate(f)
	resp.Diagnostics.Append(claim.diagnostics...)
	if claim.diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(recordUnconfirmed(ctx, plan, &resp.State, made.id)...)
	setCreatedScope(ctx, target, &resp.State, &resp.Diagnostics)
	var record createRecord
	defer func() {
		if observed.uid == "" || resp.State.Raw.IsNull() {
			return
		}
		record.UID, record.TokenSent = observed.uid, observed.token != ""
		if !record.CompletedAt.IsZero() || f.keep && observed.createdHere {
			record.Execution = observed.firstExecution
		}
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(observed.uid))...)
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, observed.uid)...)
		resp.Diagnostics.Append(record.save(ctx, resp.Private)...)
	}()
	if resp.Diagnostics.HasError() || outcome == createUnconfirmed {
		return
	}
	h := heldCluster{r.meta.Client, target, made.id, observed.uid}
	if !adoptOnly {
		f.err = r.waitForCluster(ctx, h, "the cluster to finish creating", observed.read(h))
	}
	f.uid, f.state = observed.uid, observed.state
	var v createVerdict
	if f.err == nil {
		h.uid = f.uid
		var m clusterModel
		m, v = r.clusterCreateReadback(ctx, h, model, f)
		observed.uid = cmp.Or(observed.uid, m.uid)
		if v.project {
			resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
			record.UID = observed.uid
			record.observeTag(m.uid, m.createToken)
		}
	} else {
		f.stage = createWait
		f.created, f.sawActive, f.latest = f.created || !f.token, observed.sawActive, observed.latest
		f.record = createRecord{UID: observed.uid, Execution: observed.firstExecution}
		v = decideCreate(f)
	}
	if v.clear {
		resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
	}
	if v.state != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("state"), types.StringValue(v.state))...)
	}
	record.CompletedAt = v.failedAt
	resp.Diagnostics.Append(v.diagnostics...)
}

func (o *clusterCreateObservation) read(h heldCluster) stateRead[k0rdent.Cluster] {
	return func(ctx context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
		poll := h
		poll.uid = o.uid
		a := poll.get(ctx)
		// A token must name the UID before a poll can confirm readiness.
		if a.kind == clusterUnbound && o.token != "" && (a.uid == "" || !o.proves(*a.cluster)) {
			return nil, a.response, a.raw, a.identityError(ctx, "poll")
		}
		if a.accepted() {
			o.see(*a.cluster)
		}
		return a.pollResult(ctx, "poll")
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

func unconfirmedClusterCreate(state clusterModel, uid string) bool {
	return state.OnCreateTimeout.ValueString() == createTimeoutKeeps && uid != "" &&
		(state.State.IsNull() || state.State.ValueString() == creatingState)
}

func (r *clusterResource) clusterCreateReadback(ctx context.Context, h heldCluster, plan clusterModel, f createFacts) (clusterModel, createVerdict) {
	m, found, ds := r.projectAnswer(ctx, h.target, h.get(ctx), plan, "readback", "read the cluster")
	if found && !ds.HasError() {
		users, reported, d := r.readSSHAccess(ctx, h.target, h.id, m.SSHAccess)
		ds.Append(d...)
		if reported && (!noSSHUsers(users) || noSSHUsers(m.SSHAccess)) {
			m.SSHAccess = users
		}
		m.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, m.SSHAccess, &ds)
	}
	f.stage, f.id, f.uid = createReadback, h.id, cmp.Or(h.uid, m.uid)
	f.found, f.readbackState, f.failure, f.diagnostics = found, m.State.ValueString(), m.failed, ds
	f.state = cmp.Or(f.readbackState, f.state)
	return m, decideCreate(f)
}
