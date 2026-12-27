package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A failed object whose create provably failed was never ready, so the next
// normal plan replaces it. Each kind has its own proof, or none. The table in
// internal/ownership names them. A failed object without proof stays, because
// it could have been in use before.

// planFailedCreate replaces an object whose create provably failed. It comes
// before everything else that looks at what a plan replaces.
func planFailedCreate(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, meta *Meta, kind string, proven bool) {
	if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
		return // The second plan of a replacement keeps the mark of the first.
	}
	resp.Diagnostics.Append(replacesFailedKey.clear(ctx, resp.Private)...)
	if !proven || resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() || meta != nil && meta.adoptOnly {
		return
	}
	uid := rowUID(ctx, req, &resp.Diagnostics)
	if uid == "" || priorState(ctx, req.State) != failedState {
		return
	}
	id, _ := knownPlanString(ctx, tfsdk.Plan(req.State), "id")
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
	resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	resp.Diagnostics.Append(replacesFailedKey.set(ctx, resp.Private, true)...)
	resp.Diagnostics.AddWarning(fmt.Sprintf("The plan replaces %s %q after its create failed", kind, id),
		redactDiagnosticText(fmt.Sprintf("The platform reports the %s as `failed`, and its create is what failed, so it was never ready. "+
			"The apply deletes the one with the UID %s and creates it again. It sends nothing if the %s isn't `failed` any more.", kind, uid, kind)))
}

// deletable is what a live object has to pass right before its delete.
func (o scopedOps[M, B]) deletable(ctx context.Context, private privateState) func(B) error {
	if replacesFailed(ctx, private) {
		return func(body B) error { return o.stillFailedCreate(ctx, private, body) }
	}
	return allowDelete[B]
}

// stillFailedCreate allows the delete half of such a replacement only while the
// object is failed in its create. Somebody could have repaired it since the
// plan, and then it could have failed in something else, such as a delete.
func (o scopedOps[M, B]) stillFailedCreate(ctx context.Context, private privateState, body B) error {
	if state, _ := o.states.state(body); state != failedState {
		return errors.New("the " + o.states.name + " isn't `failed` any more, so it changed since the plan. Nothing was deleted. Plan again")
	}
	if o.sameFailure != nil && !o.sameFailure(ctx, private, body) {
		return errors.New("the " + o.states.name + " is `failed`, but no longer because of its create, so it changed since the plan. Nothing was deleted. Plan again")
	}
	return nil
}

// unfinishedFailureKey marks a failed object whose create this state never saw
// finish, for a kind that has no proof of what failed.
var unfinishedFailureKey = privateKey[bool]{"unfinished_failure", "a failure of an unfinished create"}

// recordUnfinishedFailure keeps the mark while the object stays failed.
func recordUnfinishedFailure(ctx context.Context, resp *resource.ReadResponse, state string, unfinished bool) {
	marked := unfinishedFailure(ctx, resp.Private)
	switch {
	case state != failedState && marked:
		resp.Diagnostics.Append(unfinishedFailureKey.clear(ctx, resp.Private)...)
	case state == failedState && !marked && unfinished:
		resp.Diagnostics.Append(unfinishedFailureKey.set(ctx, resp.Private, true)...)
	}
}

func unfinishedFailure(ctx context.Context, private privateState) bool {
	marked, _ := unfinishedFailureKey.get(ctx, private)
	return marked
}

const unprovenFailure = "An apply was stopped while it waited for the create, and the platform doesn't show whether the create or a later change failed. " +
	"So the provider doesn't change the %s and doesn't replace it. %s"

func warnUnprovenFailure(diags *diag.Diagnostics, kind, id, resourceName string) {
	diags.AddWarning(fmt.Sprintf("The %s %q has failed", kind, id), redactDiagnosticText(fmt.Sprintf(
		"Apply fails and sends nothing. "+unprovenFailure, kind, recreateAdvice(kind, resourceName))))
}

func refuseUnprovenFailure(diags *diag.Diagnostics, kind, id, detail, resourceName string) {
	diags.AddError(fmt.Sprintf("The %s %q has failed", kind, id), redactDiagnosticText(fmt.Sprintf(
		"The platform reports it as `failed`%s. Nothing was sent.\n\n"+unprovenFailure, detail, kind, recreateAdvice(kind, resourceName))))
}

// recreateAdvice is replaceAdvice for a kind without `allow_replace`.
func recreateAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, run `terraform apply -replace=<address>` with this resource's address, such as %s.example. "+
		"To delete it, run `terraform destroy`.", kind, resourceName)
}
