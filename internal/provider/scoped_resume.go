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
)

func (o scopedOps[M, B]) createResume(ctx context.Context, t clusterTarget, plan, state M, req resource.UpdateRequest) resumable[M] {
	_, check := o.resumeIdentity(state, heldUID(ctx, req.Private))
	limit := plan.scoped().timeouts.Create
	mixed := !onlyResume(req.Plan.Raw, req.State.Raw)
	if mixed {
		// A later edit may fail. Project recovery against the prior inputs
		// and save only what this read confirms.
		plan = state
	}
	return resumable[M]{
		observationOnly: mixed,
		kind:            o.states.name, resourceName: ResourceName(o.states.resource),
		timeout: limit, fallback: o.states.timeout(o.meta.Wait),
		wait: func(ctx context.Context) error {
			return o.states.awaitSettled(ctx, o.meta.Wait, o.provisioning, o.resumeWaitRead(t, state, check))
		},
		read:          o.resumeReadback(t, plan, state, check),
		classify:      classifyResumeRead[M],
		afterRead:     o.completeResumeRead(t),
		identityError: o.resumeIdentityError(),
		errorState:    o.resumeErrorState(state),
	}
}

func (recovery resumable[M]) resumeScoped(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	// Without private evidence a mixed update uses the ordinary busy retry,
	// including its etag checks. A legacy resume-only plan can still wait.
	if !createUnsettled(ctx, req.Private) {
		return recovery.resume(ctx, req, resp)
	}
	if !recovery.finish(ctx, req, resp) {
		return false
	}
	return resp.Diagnostics.HasError() || !recovery.observationOnly
}

func (o scopedOps[M, B]) resumeIdentity(state M, held string) (deleteIdentity, func(string) error) {
	identity := deleteIdentity{id: state.scoped().id, uid: held}
	return identity, func(observed string) error {
		if held == "" {
			return nil
		}
		return identity.check(o.states.name, observed)
	}
}

func (o scopedOps[M, B]) resumeWaitRead(t clusterTarget, state M, check func(string) error) stateRead[B] {
	return func(ctx context.Context) (*B, *http.Response, []byte, error) {
		body, response, raw, err := o.reader(t, state)(ctx)
		if err == nil && body != nil {
			err = check(o.states.uid(*body))
		}
		return body, response, raw, err
	}
}

func (o scopedOps[M, B]) resumeReadback(t clusterTarget, plan, state M, check func(string) error) func(context.Context) (M, bool, diag.Diagnostics) {
	read := o.read
	if o.resumeRead != nil {
		read = o.resumeRead
	}
	return func(ctx context.Context) (M, bool, diag.Diagnostics) {
		current, found, diags := read(ctx, t, state, plan)
		if found && !diags.HasError() {
			if moved := check(current.scoped().uid); moved != nil {
				diags.AddError(fmt.Sprintf("The %s changed identity during its create resume", o.states.name),
					fmt.Sprintf("Reading %q after the wait found another object or no UID. State is unchanged. Plan again. The error: %s", state.scoped().id, moved))
			}
		}
		return current, found, diags
	}
}

func classifyResumeRead[M scopedModel](_ context.Context, got M) (string, bool, error) {
	current := got.scoped().settlement
	return current.name, current.outcome == keepWaiting, current.failure
}

func (o scopedOps[M, B]) completeResumeRead(t clusterTarget) func(context.Context, *M) diag.Diagnostics {
	return func(ctx context.Context, got *M) diag.Diagnostics {
		if o.afterCreateRead == nil {
			return nil
		}
		return o.afterCreateRead(ctx, t, *got)
	}
}

func (o scopedOps[M, B]) resumeIdentityError() func(context.Context, error, *diag.Diagnostics) bool {
	return func(_ context.Context, err error, diags *diag.Diagnostics) bool {
		var moved anotherObject
		if !errors.As(err, &moved) {
			return false
		}
		diags.AddError(fmt.Sprintf("The %s changed identity during its create resume", o.states.name),
			fmt.Sprintf("%s Nothing was written. State is unchanged. Plan again.", moved))
		return true
	}
}

func (o scopedOps[M, B]) resumeErrorState(state M) func(context.Context, *tfsdk.State, string) diag.Diagnostics {
	return func(ctx context.Context, current *tfsdk.State, last string) diag.Diagnostics {
		var diags diag.Diagnostics
		diags.Append(current.Set(ctx, &state)...)
		if last != "" {
			diags.Append(current.SetAttribute(ctx, path.Root(nameState), types.StringValue(last))...)
		}
		return diags
	}
}
