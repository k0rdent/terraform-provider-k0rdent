package provider

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type scopedOps[M scopedModel, B any] struct {
	meta                *Meta
	states              stateKind[B]
	parent, example     string
	reader              func(t clusterTarget, at M) stateRead[B]
	read                func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	resumeRead          func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	ownedBy, ownedValue string
	refused             func(ctx context.Context, t clusterTarget, at M, diags *diag.Diagnostics)
}

type scopedModel interface {
	scoped() scopedFields
}

type scopedFields struct {
	region, project types.String
	id              string
	uid             string
	state           types.String
	timeouts        timeouts.Value
}

func beginScoped[M scopedModel, B any](ctx context.Context, get func(context.Context, any) diag.Diagnostics,
	limit func(timeouts.Value, context.Context, time.Duration) (time.Duration, diag.Diagnostics), diags *diag.Diagnostics,
	meta *Meta, states stateKind[B], model *M) (context.Context, context.CancelFunc, clusterTarget, bool) {
	diags.Append(get(ctx, model)...)
	if diags.HasError() {
		return ctx, nil, clusterTarget{}, false
	}
	at := (*model).scoped()
	target, ok := resolveScope(meta, at.region, at.project, diags)
	if !ok {
		return ctx, nil, target, false
	}
	ctx, cancel := withTimeout(ctx, func(ctx context.Context, fallback time.Duration) (time.Duration, diag.Diagnostics) {
		return limit(at.timeouts, ctx, fallback)
	}, states.timeout(meta.Wait), diags)
	if diags.HasError() {
		cancel()
		return ctx, nil, target, false
	}
	return ctx, cancel, target, true
}

func (o scopedOps[M, B]) prepareUpdate(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse,
	provisioning string) (plan, state M, target clusterTarget, ok bool) {
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return plan, state, target, false
	}
	prior := state.scoped()
	target, ok = resolveScope(o.meta, prior.region, prior.project, &resp.Diagnostics)
	return plan, state, target, ok && !o.resume(ctx, target, plan, state, provisioning, req, resp)
}

func (o scopedOps[M, B]) confirmUpdate(ctx context.Context, target clusterTarget, state M,
	private privateState, diags *diag.Diagnostics) (M, bool) {
	var current M
	prior := state.scoped()
	ok := confirmUpdateIdentity(ctx, private, o.states.name, prior.id, diags, func(ctx context.Context) (string, bool, diag.Diagnostics) {
		read, found, readDiags := o.read(ctx, target, state, state)
		current = read
		return current.scoped().uid, found, readDiags
	})
	return current, ok
}

func confirmUpdateIdentity(ctx context.Context, private privateState, kind, id string, diags *diag.Diagnostics,
	read func(context.Context) (string, bool, diag.Diagnostics)) bool {
	held := heldUID(ctx, private)
	if held == "" {
		return true
	}
	observed, found, readDiags := read(ctx)
	diags.Append(readDiags...)
	if diags.HasError() {
		return false
	}
	if !found {
		diags.AddError(fmt.Sprintf("The %s disappeared before the update", kind), fmt.Sprintf(
			"Reading %q before updating it answered 404. No update was sent. Run a fresh plan to reconcile state.", id))
		return false
	}
	if observed == "" {
		diags.AddError(fmt.Sprintf("The platform returned no uid for the %s", kind), fmt.Sprintf(
			"Reading %q before updating it returned no uid, so the provider can't confirm it's the same object. "+
				"No update was sent. Run `terraform apply -refresh-only`, then retry the update.", id))
		return false
	}
	identity := deleteIdentity{id: id, uid: held}
	if moved := identity.check(kind, observed); moved != nil {
		diags.AddError(fmt.Sprintf("The %s changed identity before the update", kind), fmt.Sprintf(
			"Reading %q before updating it found another object under that ID. No update was sent. "+
				"Run a fresh plan to reconcile state. The error: %s", id, moved))
		return false
	}
	return true
}

func (o scopedOps[M, B]) updateWithoutWrite(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse,
	what, provisioning, settling string) {
	plan, state, target, ok := o.prepareUpdate(ctx, req, resp, what)
	if !ok {
		return
	}
	if state.scoped().state.ValueString() == creatingState {
		if err := o.wait(ctx, target, state, what); err != nil {
			addWaitError(&resp.Diagnostics, provisioning, err)
			return
		}
	}
	o.readBack(ctx, target, plan, state, what, settling, resp)
}

func readObject[B any](ctx context.Context, kind string, get stateRead[B]) (*B, diag.Diagnostics) {
	var diags diag.Diagnostics
	body, resp, raw, err := get(ctx)
	switch {
	case err != nil:
		addAPIError(&diags, apiCall("read the "+kind), nil, nil, err)
	case isNotFound(resp, raw):
	case body == nil:
		addAPIError(&diags, apiCall("read the "+kind), resp, raw, nil)
	}
	if diags.HasError() {
		return nil, diags
	}
	return body, diags
}

func (o scopedOps[M, B]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer syncIdentity(ctx, o.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	o.refresh(ctx, req, resp)
}

func (o scopedOps[M, B]) refresh(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) (prior, state M, kept bool) {
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return prior, state, false
	}
	p := prior.scoped()
	target, ok := resolveScope(o.meta, p.region, p.project, &resp.Diagnostics)
	if !ok {
		return prior, state, false
	}
	state, found, diags := o.read(ctx, target, prior, prior)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return prior, state, false
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return prior, state, false
	}
	if !refreshedOwnObject(ctx, req.Private, resp, o.states.name, p.id, state.scoped().uid) {
		return prior, state, false
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	return prior, state, true
}

func (o scopedOps[M, B]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse,
	deletePath func(t clusterTarget, at M) (string, error),
	send func(t clusterTarget, at M) func(context.Context) (*http.Response, []byte, error)) {
	defer syncIdentity(ctx, o.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state M
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if o.ownedBy != "" && forgetPlatformOwned(ctx, o.ownedBy, o.ownedValue, req.State, &resp.Diagnostics) {
		return
	}
	s := state.scoped()
	target, ok := resolveScope(o.meta, s.region, s.project, &resp.Diagnostics)
	if !ok {
		return
	}
	ctx, cancel := withTimeout(ctx, s.timeouts.Delete, o.states.timeout(o.meta.Wait), &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	if claimedByReplacement(o.meta.claims, &resp.Diagnostics, o.states.name, s.id, func() (string, bool) {
		return o.replacementDeleteUID(ctx, target, state, cmp.Or(heldUID(ctx, req.Private), s.uid), &resp.Diagnostics)
	}) {
		return
	}
	path, err := deletePath(target, state)
	if err != nil {
		addAPIError(&resp.Diagnostics, apiCall("delete the "+o.states.name), nil, nil, err)
		return
	}
	identity := deleteIdentity{id: s.id, uid: cmp.Or(heldUID(ctx, req.Private), s.uid)}
	if o.states.destroy(ctx, o.meta.Wait, path, send(target, state), o.reader(target, state), identity, &resp.Diagnostics) == deleteRefused &&
		o.refused != nil {
		o.refused(ctx, target, state, &resp.Diagnostics)
	}
}

func (o scopedOps[M, B]) replacementDeleteUID(ctx context.Context, target clusterTarget, state M, uid string, diags *diag.Diagnostics) (string, bool) {
	if uid != "" {
		return uid, true
	}
	current, found, readDiags := o.read(ctx, target, state, state)
	if readDiags.HasError() {
		diags.Append(readDiags...)
		return "", false
	}
	if !found {
		return "", true
	}
	return current.scoped().uid, true
}

func (o scopedOps[M, B]) resume(ctx context.Context, t clusterTarget, plan, state M, what string,
	req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	read := o.read
	if o.resumeRead != nil {
		read = o.resumeRead
	}
	return resumable[M]{
		kind: o.states.name, resourceName: ResourceName(o.states.resource),
		timeout: plan.scoped().timeouts.Create, fallback: o.states.timeout(o.meta.Wait),
		wait: func(ctx context.Context) error { return o.wait(ctx, t, state, what) },
		read: func(ctx context.Context) (M, bool, diag.Diagnostics) { return read(ctx, t, state, plan) },
	}.resume(ctx, req, resp)
}

func (o scopedOps[M, B]) readBack(ctx context.Context, t clusterTarget, plan, state M, what, summary string,
	resp *resource.UpdateResponse) (M, bool) {
	next, found, diags, err := settledRead(ctx, plan.scoped().state, o.states.settle,
		func(ctx context.Context) (M, bool, diag.Diagnostics) { return o.read(ctx, t, state, plan) },
		func(m M) types.String { return m.scoped().state },
		func(ctx context.Context) error { return o.wait(ctx, t, state, what) })
	resp.Diagnostics.Append(diags...)
	if err != nil {
		addWaitError(&resp.Diagnostics, summary, err)
	}
	if resp.Diagnostics.HasError() {
		return next, false
	}
	if !found {
		resp.Diagnostics.AddError(
			fmt.Sprintf("The %s disappeared during the update", o.states.name),
			fmt.Sprintf("Reading %q after the change answered 404.", state.scoped().id),
		)
		return next, false
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
	return next, true
}

func (o scopedOps[M, B]) wait(ctx context.Context, t clusterTarget, at M, what string) error {
	return o.states.awaitSettled(ctx, o.meta.Wait, what, o.reader(t, at))
}
