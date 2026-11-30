package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A cluster the platform reports `failed`.
//
// The contract says `failed` "indicates the last lifecycle transition failed"
// and "is not a stop condition for a poller — a watchdog-force-failed cluster
// may still return to `active` with no user action". So a plan on a cluster
// the refresh read `failed` warns with the platform's reason and message, and
// is an update that waits for the cluster, the way a resumed create does
// (resume.go). Without the update, `terraform apply` would exit 0 with "No
// changes" on a cluster that doesn't work. The apply waits through the
// provisional window. A cluster back to `active` passes, and one still
// `failed` is an error that says how to replace it. Nothing is deleted or
// replaced on its own, since the platform can still bring the cluster back.
//
// The plan only warns, never errors: `terraform destroy` runs a normal plan
// first, and an error there would stop the destroy of a cluster that can't
// be used.
//
// Two kinds of `failed` warn and plan nothing. Reason `CANCELLED` is what the
// cluster_cancel_operation action leaves, a stop the tenant asked for that
// keeps the cluster on purpose. And `on_failed = "keep"` is a tenant who has
// decided to keep a cluster the platform won't scale or upgrade any more, such
// as one whose upgrade failed, without every apply failing until it's rebuilt.
//
// A cluster whose delete failed isn't told apart: the platform doesn't say
// which operation failed, and at v1.3.0-rc.4 it keeps a cluster's node pools
// until the delete settles `deleted`, so a failed teardown reads like any
// other failure. It plans the wait like one, and `terraform destroy` deletes
// it as before.

// onFailedAttribute is the attribute's name.
const onFailedAttribute = "on_failed"

// The two values `on_failed` takes.
const (
	failedWaits = "wait"
	failedKept  = "keep"
)

// onFailedSchemaAttribute declares `on_failed`. Optional, not Computed, and
// null reads as `wait`, as `on_destroy_busy` does, so a configuration that
// never mentions it plans no change after an upgrade to a provider that has
// it.
func onFailedSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(failedWaits, failedKept)},
		MarkdownDescription: "What a plan does with a cluster the platform reports `failed`. `wait`, the " +
			"default when unset, plans replacement if a create used `on_create_timeout = \"keep\"`, waited " +
			"through the provisional failure window, and the same UID and create execution still report `failed` with an unchanged operation completion time. " +
			"Otherwise `wait` plans an update and warns with the platform's reason: the apply waits " +
			"up to " + shortDuration(DefaultProvisionalFailureWindow) + " for the platform to bring the " +
			"cluster back to `active`, and fails, deleting nothing, if it doesn't. That time counts from when the " +
			"operation that failed the cluster completed, by the platform's clock, so a cluster that failed " +
			"longer ago fails the apply at its first read. A create kept after a " +
			"timeout or an unconfirmed read that the platform then failed under its own operation is the " +
			"exception: that apply waits until the cluster has stayed `failed` for the window, counted from " +
			"its operation's completion time, and then records the failed create and deletes nothing, and the " +
			"next plan calls for replacement. An apply whose `timeouts.create` ends first deletes nothing, and " +
			"a same-configuration plan tries again. `keep` warns and plans " +
			"nothing, for a cluster you keep as it is, such as one whose upgrade failed: the platform " +
			"doesn't scale or upgrade a `failed` cluster, though its `tags`, `display_name` and " +
			"`description` can still change. With either value, an apply that pins another version of " +
			"its ClusterType fails, changing nothing on the cluster, until `cluster_type` is set back to " +
			"the version in `cluster_type_resolved`, as `cluster_type` says. The plan only warns, so " +
			"`terraform destroy` still works. A different execution or completion time, or a missing execution ID or completion time, prevents replacement. An adopt-only " +
			"plan doesn't replace a failed create. A cluster left `failed` by the `" +
			ResourceName(clusterCancelOperationActionSuffix) + "` action plans nothing either way.\n\n" +
			"Never sent to the platform.",
	}
}

// failedState is the state a cluster reports when its last lifecycle
// transition failed.
const failedState = string(k0rdent.ClusterStateFailed)

// failedReadKey is the private state key a read sets to what the platform
// said about a `failed` cluster, and clears otherwise. A plan reads it, since
// neither the reason nor the message is an attribute: both move without a
// write.
const failedReadKey = "failed_read"

// failedRead is what the platform said about a cluster read `failed`.
type failedRead struct {
	// Reason is `stateReason`, and Detail it with `stateMessage` as
	// stateDetail words them.
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// waits reports whether a cluster `failed` this way is waited on. Every reason
// is, the empty one included, except the one a cancel leaves.
func (f failedRead) waits() bool {
	return f.Reason != string(k0rdent.StateReasonCANCELLED)
}

// recordFailed keeps what the platform said about a cluster read `failed`, and
// clears it for any other state.
func recordFailed(ctx context.Context, private privateWriter, state string, f failedRead) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	var raw []byte
	if state == failedState {
		var err error
		if raw, err = json.Marshal(f); err != nil {
			var diags diag.Diagnostics
			// Local: the provider could not encode its own record.
			diags.AddError("Could not record the failed cluster's reason", err.Error())
			return diags
		}
	}
	return private.SetKey(ctx, failedReadKey, raw)
}

// lastFailed is what the last read recorded. A read that recorded nothing
// reads as a `failed` with no reason, which is waited on.
func lastFailed(ctx context.Context, private privateState) failedRead {
	var f failedRead
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return f
	}
	raw, diags := private.GetKey(ctx, failedReadKey)
	if diags.HasError() || len(raw) == 0 || json.Unmarshal(raw, &f) != nil {
		return failedRead{}
	}
	return f
}

// waitsOnFailed reports whether an update waits for a cluster prior state
// holds `failed`: on_failed isn't `keep`, and no cancel left it so.
func waitsOnFailed(onFailed types.String, f failedRead) bool {
	return onFailed.ValueString() != failedKept && f.waits()
}

// planFailed warns about a cluster the refresh read `failed`, and plans the
// update that waits for it unless it's kept or cancelled. It runs from
// ModifyPlan next to planResume, before the check for a plan with no change.
func (r *clusterResource) planFailed(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, window time.Duration) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || priorState(ctx, req.State) != failedState {
		return
	}
	var id, onFailed types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onFailedAttribute), &onFailed)...)
	if resp.Diagnostics.HasError() {
		return
	}
	f := lastFailed(ctx, req.Private)
	kept := onFailed.ValueString() == failedKept
	if !kept && !onFailed.IsUnknown() && r.planFailedCreateReplacement(ctx, req, resp) {
		return
	}
	var onCreateTimeout types.String
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreateTimeout)...)
	waits := waitsOnFailed(onFailed, f)
	warnFailed(&resp.Diagnostics, id.ValueString(), f, kept, waits && r.pendingCreateFailed(ctx, req), window,
		recoversUnattended(ctx, req.Private, onCreateTimeout))
	if waits {
		planWaitOn(ctx, req, resp, failedState)
	}
}

// pendingCreateFailed reports whether a fresh read finds the kept create's
// own operation `failed`, which the apply records so the next plan replaces.
func (r *clusterResource) pendingCreateFailed(ctx context.Context, req resource.ModifyPlanRequest) bool {
	pending := pendingCreateOf(ctx, req.Private)
	if pending.missing() || pending.UID != heldUID(ctx, req.Private) || r.meta == nil || r.meta.Client == nil {
		return false
	}
	target, id, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State))
	if !ok {
		return false
	}
	got, _, _, err := r.reader(target, id)(ctx)
	if err != nil || got == nil {
		return false
	}
	now := snapshotOfCluster(*got)
	return failedCreateMark{UID: pending.UID, Execution: pending.Execution, CompletedAt: now.completed}.matches(now)
}

// warnFailed is the plan's warning for a cluster read `failed`. createFailed
// says the kept create's own operation failed, which replaces on its own.
func warnFailed(diags *diag.Diagnostics, id string, f failedRead, kept, createFailed bool, window time.Duration, keepsCreates bool) {
	summary := fmt.Sprintf("Cluster %q is failed", id)
	limits := "The platform doesn't scale or upgrade a `failed` cluster, though its `tags`, " +
		"`display_name` and `description` can still change."
	var what string
	switch {
	case !f.waits():
		summary += " after a cancel"
		what = "That's what cancelling its operation leaves, so the plan doesn't change it. " + limits
	case kept:
		what = "`on_failed` is `keep`, so the plan doesn't change it. " + limits
	case createFailed:
		what = fmt.Sprintf("Its create didn't finish, and the platform can still bring it back to "+
			"`active` on its own, so the plan updates it: `terraform apply` waits until it has stayed "+
			"`failed` for %s after its operation completed, and passes if it comes back. If it stays "+
			"`failed` that long, the apply records that its create failed and deletes nothing, and the next "+
			"plan replaces the cluster. If the create timeout ends first, nothing is deleted and the next "+
			"plan tries again.", shortDuration(window))
	default:
		what = fmt.Sprintf("Its last change didn't finish, and the platform can still bring it back to "+
			"`active` on its own, so the plan updates it: `terraform apply` waits up to %s and passes if "+
			"it comes back. If it doesn't, the apply fails and nothing is deleted.", shortDuration(window))
	}
	detail := fmt.Sprintf("The platform reports the cluster `failed`%s. %s", f.Detail, what)
	if !createFailed {
		detail += " " + failedAdvice(keepsCreates)
	}
	if f.waits() && !kept {
		detail += " To keep the cluster as it is, and plan no change for it, set `on_failed = \"keep\"`."
	}
	diags.AddWarning(summary, redactDiagnosticText(detail))
}

// failedAdvice is the way to create a failed cluster again. A configuration
// that keeps creates, such as an unattended pipeline, is never told to run
// `-replace`, and replacement there needs proof its own create failed.
func failedAdvice(keepsCreates bool) string {
	if keepsCreates {
		return "The provider plans no replacement without proof that this cluster's own create failed, so " +
			"the next plan with the same configuration waits on it again. A destroy removes the cluster."
	}
	return replaceAdvice("cluster", ResourceName(clusterResourceSuffix))
}

// replaceAdvice is the way out of a failed object: create it again, or
// delete it. `allow_replace` is there because the plan to replace a cluster
// without this provider's create token, such as an imported one, is refused
// without it (create_guard.go). Only a cluster reaches it: it's the only kind
// with `waitsOutFailed` and a provisional create failure without a
// `reportWait`.
func replaceAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, set `allow_replace = true` on this resource, run "+
		"`terraform apply -replace=<address>` with this resource's address, such as %s.example, then "+
		"remove `allow_replace`. To delete it, run `terraform destroy`.", kind, resourceName)
}
