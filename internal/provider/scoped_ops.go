package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// scopedOps is the part of a region-and-project resource's CRUD that every such
// resource does the same way: the refresh, the destroy, an update's read-back,
// and the resume of a create an earlier apply stopped waiting for. A resource
// declares one, and keeps its Create and its Update's own requests.
type scopedOps[M scopedModel, B any] struct {
	meta   *Meta
	states stateKind[B]
	// reader reads the object a model names, for a wait.
	reader func(t clusterTarget, at M) stateRead[B]
	// read reads the object at names into state, reconciled against prior.
	read func(ctx context.Context, t clusterTarget, at, prior M) (M, bool, diag.Diagnostics)
	// ownedBy is the attribute, and its value, that mark an object the platform
	// owns, which a destroy forgets rather than deletes. Empty for a kind
	// without one.
	ownedBy, ownedValue string
	// refused explains a delete the platform refused, when the kind can.
	refused func(ctx context.Context, t clusterTarget, at M, diags *diag.Diagnostics)
}

// scopedModel is a model the shared steps can address.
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

// readObject is one GET of an object for state. Gone is a nil body with no
// error.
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

// refresh is Read for a kind with more to record once state is set. It reports
// the prior and new state, and whether the row is still there.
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

// Delete destroys the object state names with the request send makes. send
// comes from the resource's own Delete, which is the only code that may
// reach a DELETE (destroy_rule_internal_test.go).
func (o scopedOps[M, B]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse,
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
	if o.states.destroy(ctx, o.meta.Wait, send(target, state), o.reader(target, state), &resp.Diagnostics) == deleteRefused &&
		o.refused != nil {
		o.refused(ctx, target, state, &resp.Diagnostics)
	}
}

// resume finishes a create an earlier apply stopped waiting for, as
// resumable.resume describes, waiting for what.
func (o scopedOps[M, B]) resume(ctx context.Context, t clusterTarget, plan, state M, what string,
	req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	return resumable[M]{
		kind: o.states.name, resourceName: ResourceName(o.states.resource),
		timeout: plan.scoped().timeouts.Create, fallback: o.states.timeout(o.meta.Wait),
		wait: func(ctx context.Context) error { return o.wait(ctx, t, state, what) },
		read: func(ctx context.Context) (M, bool, diag.Diagnostics) { return o.read(ctx, t, state, plan) },
	}.resume(ctx, req, resp)
}

// readBack ends an update: it reads the object until it reports the state the
// plan expects, waiting for what between reads, and records it. It reports the
// object recorded, or false after an error under summary.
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
		// Local: the provider's conclusion from two calls, as in createFinish.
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
