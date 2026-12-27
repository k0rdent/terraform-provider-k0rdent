package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func (o scopedOps[M, B]) runCreate(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse,
	create func(context.Context, clusterTarget, M, resource.CreateRequest, *resource.CreateResponse)) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, o.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan M
	ctx, cancel, target, ok := o.begin(ctx, scopedOperation{get: req.Plan.Get, limit: timeouts.Value.Create}, &plan, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()
	create(ctx, target, plan, req, resp)
}

// scopedOperation is the Terraform operation a scoped call begins: where its
// model comes from, and which of the resource's timeouts bounds it.
type scopedOperation struct {
	get   func(context.Context, any) diag.Diagnostics
	limit func(timeouts.Value, context.Context, time.Duration) (time.Duration, diag.Diagnostics)
}

func (o scopedOps[M, B]) begin(ctx context.Context, op scopedOperation, model *M, diags *diag.Diagnostics) (context.Context, context.CancelFunc, clusterTarget, bool) {
	get, limit, meta, states := op.get, op.limit, o.meta, o.states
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

func (o scopedOps[M, B]) prepareUpdate(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) (plan, state M, target clusterTarget, ok bool) {
	plan, state = decodeChange[M](ctx, req.Plan, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return plan, state, target, false
	}
	prior := state.scoped()
	target, ok = resolveScope(o.meta, prior.region, prior.project, &resp.Diagnostics)
	if !ok {
		return plan, state, target, false
	}
	resp.Diagnostics.Append(restoreUID(ctx, prior.uid, req.Private, resp.Private)...)
	// The proof goes before the resume, which binds what it reads.
	create := newUnprovenCreateID(ctx, req.Private, o.states.name, o.states.resource, prior.id)
	if !provenForUpdate[M](ctx, req, resp, create, o.namedRead(target, state)) {
		return plan, state, target, false
	}
	req.Private = resp.Private
	pin := scopedPin(ctx, req.Private, target, prior)
	if pin.uid == "" {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
		resp.Diagnostics.AddError("Cannot confirm ownership", errMissingHeldUID(o.importIDFormat(target), "id").Error())
		return plan, state, target, false
	}
	ctx = watchPin(ctx, pin)
	recovery := o.createResume(ctx, target, plan, state, req)
	return plan, state, target, !recovery.resumeScoped(ctx, req, resp)
}

func (o scopedOps[M, B]) confirmUpdate(ctx context.Context, target clusterTarget, state M,
	private privateState, diags *diag.Diagnostics) (M, bool) {
	var current M
	prior := state.scoped()
	ok := confirmUpdateIdentity(ctx, private, o.states.name, prior.id, diags, func(ctx context.Context) (string, string, bool, diag.Diagnostics) {
		read, found, readDiags := o.read(ctx, target, state, state)
		current = read
		return current.scoped().id, current.scoped().uid, found, readDiags
	})
	return current, ok
}

// namedRead reads the object the way a refresh does and gives the ID its body names.
func (o scopedOps[M, B]) namedRead(target clusterTarget, state M) namedRead {
	return func(ctx context.Context) (string, string, bool, diag.Diagnostics) {
		read, found, diags := o.read(ctx, target, state, state)
		return read.scoped().id, read.scoped().uid, found, diags
	}
}

func confirmUpdateIdentity(ctx context.Context, private privateState, kind, id string, diags *diag.Diagnostics,
	read namedRead) bool {
	held := heldUID(ctx, private)
	if held == "" {
		return true
	}
	_, observed, found, readDiags := read(ctx)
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
	provisioning, settling string) {
	plan, state, target, ok := o.prepareUpdate(ctx, req, resp)
	if !ok {
		return
	}
	prior := state.scoped()
	ctx = watchPin(ctx, scopedPin(ctx, resp.Private, target, prior))
	if prior.state.ValueString() == creatingState {
		if err := o.wait(ctx, target, state, o.provisioning); err != nil {
			addWaitError(&resp.Diagnostics, provisioning, err)
			return
		}
	}
	o.readBack(ctx, target, plan, state, o.provisioning, settling, resp)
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

func readNamed[T any](kind string, read stateRead[T], named func(T) (string, string)) namedRead {
	return func(ctx context.Context) (string, string, bool, diag.Diagnostics) {
		got, diags := readObject(ctx, kind, read)
		if got == nil {
			return "", "", false, diags
		}
		id, uid := named(*got)
		return id, uid, true, diags
	}
}

func scopedDelete[M scopedModel](send func(context.Context, clusterTarget, M) (behavior.Response, error)) func(clusterTarget, M) func(context.Context) (*http.Response, []byte, error) {
	return func(target clusterTarget, at M) func(context.Context) (*http.Response, []byte, error) {
		return func(ctx context.Context) (*http.Response, []byte, error) {
			return sdkHTTPResult(send(ctx, target, at))
		}
	}
}

func (o scopedOps[M, B]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse,
	deletePath func(t clusterTarget, at M) (string, error),
	send func(t clusterTarget, at M) func(context.Context) (*http.Response, []byte, error)) {
	defer syncIdentity(ctx, o.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	state := decodeModel[M](ctx, req.State.Get, &resp.Diagnostics)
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
	resp.Diagnostics.Append(restoreUID(ctx, s.uid, req.Private)...)
	path, err := deletePath(target, state)
	if err != nil {
		addAPIError(&resp.Diagnostics, apiCall("delete the "+o.states.name), nil, nil, err)
		return
	}
	create := newUnprovenCreateID(ctx, req.Private, o.states.name, o.states.resource, s.id)
	if !provenForDelete(ctx, req.Private, create, o.namedRead(target, state), &resp.Diagnostics) {
		return
	}
	identity := deleteIdentity{id: s.id, uid: cmp.Or(heldUID(ctx, req.Private), s.uid)}
	if o.stops(ctx, req, &resp.Diagnostics) {
		return
	}
	done, ours := o.meta.startDelete(ctx, o.states.name, identity, req, resp)
	defer done()
	if !ours {
		return
	}
	guard, ok := o.guardDelete(ctx, identity, req.Private, &resp.Diagnostics)
	if !ok {
		return
	}
	owned := o.states.deleteTarget(identity, o.reader(target, state))
	var superseded bool
	if o.objectReceipt != nil {
		held, _ := ownershipReceiptKey.get(ctx, req.Private)
		owned.same = o.receiptCheck(identity, target, cmp.Or(receiptDigest(held), s.receiptDigest), &superseded, &resp.Diagnostics)
	}
	p := scopedPin(ctx, req.Private, target, s)
	p.importID = o.importIDFormat(target)
	ctx = o.deleteContext(ctx, target, state, p, owned)
	started := o.states.destroyTarget(ctx, o.meta.Wait, deleteRequest{path: path, send: send(target, state)}, owned, &resp.Diagnostics)
	if started == deleteRefused && o.refused != nil {
		o.refused(ctx, target, state, &resp.Diagnostics)
	}
	if !superseded && (started == deleteGone || started == deleteAccepted) {
		guard.confirm(derivedIDScope{target, o.states.resource}, &resp.Diagnostics)
	}
}

// deleteContext confirms the object right before each send. One that another
// address can claim is also held until the platform answers.
func (o scopedOps[M, B]) deleteContext(ctx context.Context, target clusterTarget, state M, p *objectPin, owned deleteTarget[B]) context.Context {
	ctx = withPermit(ctx, func(ctx context.Context) error {
		err := verifyLive(ctx, p, o.reader(target, state), allowDelete[B])
		if err == nil || owned.same == nil {
			return err
		}
		// A claim that went first leaves this address nothing to delete. After
		// a lost answer the object may be going away, so the error stands.
		if _, lost := lostDeleteAnswers(ctx, false); lost {
			return err
		}
		if _, gone, readErr := owned.current(ctx); readErr == nil && gone {
			return errDeleteTargetGone
		}
		return err
	})
	if o.objectReceipt == nil || !p.claimable() {
		return ctx
	}
	return withHandoff(ctx, o.meta, derivedIDScope{target, o.states.resource}, p.id)
}

func (o scopedOps[M, B]) receiptCheck(identity deleteIdentity, target clusterTarget, held string, superseded *bool, ds *diag.Diagnostics) func(B) error {
	return func(current B) error {
		if identity.uid == "" {
			return errMissingHeldUID(o.importIDFormat(target), "id")
		}
		changed, err := receiptSuperseded(held, receiptDigest(o.objectReceipt(current)))
		if errors.Is(err, errMissingCreateReceipt) {
			return (&objectPin{target: target, id: identity.id, importID: o.importIDFormat(target)}).missingReceipt()
		}
		if !changed {
			return err
		}
		if !*superseded {
			ds.AddWarning("The replacement adopted the same object",
				fmt.Sprintf("Another address now holds %q with a different create receipt. The provider dropped this copy from state and sent no delete. Use a new `create_token` to replace the object.", identity.id))
		}
		*superseded = true
		return errDeleteTargetGone
	}
}

func (o scopedOps[M, B]) guardDelete(ctx context.Context, identity deleteIdentity,
	private privateState, ds *diag.Diagnostics) (derivedDelete, bool) {
	if !o.derivedDeletes {
		return derivedDelete{}, true
	}
	return checkDerivedDelete(ctx, o.meta, identity, private, ds)
}

func (o scopedOps[M, B]) readBack(ctx context.Context, t clusterTarget, plan, state M, what, summary string,
	resp *resource.UpdateResponse) (M, bool) {
	next, ok := o.readBackModel(ctx, t, plan, state, what, summary, &resp.Diagnostics)
	if ok {
		resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
	}
	return next, ok
}

func (o scopedOps[M, B]) readBackModel(ctx context.Context, t clusterTarget, plan, state M, what, summary string,
	diagnostics *diag.Diagnostics) (M, bool) {
	next, found, diags, err := settledRead(ctx, plan.scoped().state, o.states.settle,
		func(ctx context.Context) (M, types.String, bool, diag.Diagnostics) {
			m, found, ds := o.read(ctx, t, state, plan)
			return m, m.scoped().state, found, ds
		},
		func(ctx context.Context) error { return o.wait(ctx, t, state, what) })
	diagnostics.Append(diags...)
	if err != nil {
		addWaitError(diagnostics, summary, err)
	}
	if diagnostics.HasError() {
		return next, false
	}
	if !found {
		diagnostics.AddError(
			fmt.Sprintf("The %s disappeared during the update", o.states.name),
			fmt.Sprintf("Reading %q after the change answered 404.", state.scoped().id),
		)
		return next, false
	}
	return next, true
}

func (o scopedOps[M, B]) wait(ctx context.Context, t clusterTarget, at M, what string) error {
	return o.states.awaitSettled(ctx, o.meta.Wait, what, o.reader(t, at))
}

// Only networks and instance groups support a metadata PATCH on an
// already failed object. Require failure in state, preflight and the gate.
func rememberFailedMetadata(ctx context.Context, prior, live scopedFields) {
	if p := watchedPin(ctx); p != nil && p.updating {
		p.keptFailure = prior.state.ValueString() == failedState && live.state.ValueString() == failedState
	}
}
