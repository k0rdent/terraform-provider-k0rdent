package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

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

// A cluster the platform reports `failed`. Its contract says `failed` "is not a
// stop condition for a poller": a watchdog-force-failed cluster may still return
// to `active` with no user action, so a plan warns with the platform's reason and
// plans the update that waits for it. Without that update, `terraform apply`
// would exit 0 with "No changes" on a cluster that doesn't work. The plan only
// warns, never errors, since `terraform destroy` runs a normal plan first.
// Reason `CANCELLED` and `on_failed = "keep"` plan nothing. A failed delete reads
// like any other failure: at v1.3.0-rc.4 the platform keeps a cluster's node
// pools until the delete settles `deleted`.

const onFailedAttribute = "on_failed"

// The two values `on_failed` takes.
const (
	failedWaits = "wait"
	failedKept  = "keep"
)

// Optional, not Computed, and null reads as `wait`, as `on_destroy_busy` does,
// so a configuration that never mentions it plans no change after an upgrade.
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

const failedState = string(k0rdent.ClusterStateFailed)

// failedReadKey is the private state key a read sets for a `failed` cluster. A
// plan reads it because neither the reason nor the message is an attribute: both
// move without a write.
const failedReadKey = "failed_read"

// failedRead is what the platform said about a cluster read `failed`.
type failedRead struct {
	// Reason is `stateReason`, and Detail it with `stateMessage` as
	// stateDetail words them.
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// Every reason is waited on, the empty one included, except the one a cancel
// leaves.
func (f failedRead) waits() bool {
	return f.Reason != string(k0rdent.StateReasonCANCELLED)
}

// Any state but `failed` clears what a read recorded.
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

// A read that recorded nothing reads as a `failed` with no reason, which is
// waited on.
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

// An update waits for a cluster prior state holds `failed` unless on_failed is
// `keep` or a cancel left it so.
func waitsOnFailed(onFailed types.String, f failedRead) bool {
	return onFailed.ValueString() != failedKept && f.waits()
}

func (r *clusterResource) planClusterRecovery(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, uid string, record createRecord) {
	switch priorState(ctx, req.State) {
	case creatingState:
		planWaitOn(ctx, req, resp, creatingState, clusterResumeMetadata...)
		return
	case "":
		var state clusterModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if !resp.Diagnostics.HasError() && unconfirmedClusterCreate(state, uid) {
			planWaitOn(ctx, req, resp, "", clusterResumeMetadata...)
		}
		return
	case failedState:
	default:
		return
	}
	window := DefaultProvisionalFailureWindow
	if r.meta != nil {
		window = r.meta.Wait.ProvisionalFailureWindow
	}
	var id, onFailed types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onFailedAttribute), &onFailed)...)
	if resp.Diagnostics.HasError() {
		return
	}
	f := createFacts{stage: createPlan, id: id.ValueString(), record: record,
		onFailed: onFailed, failure: lastFailed(ctx, req.Private), window: window}
	if r.meta != nil && r.meta.Client != nil && onFailed.ValueString() != failedKept &&
		(record.failed() && !onFailed.IsUnknown() || record.pending() && f.failure.waits()) {
		if target, id, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State)); ok {
			h := heldCluster{r.meta.Client, target, id, record.UID}
			if a := readPlannedCluster(ctx, h); a.kind == clusterSame {
				f.latest = a.snapshot()
				f.remoteDetail = clusterStates.detail(*a.cluster)
			}
		}
	}
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &f.onCreateTimeout)...)
	v := decideCreate(f)
	resp.Diagnostics.Append(v.diagnostics...)
	if v.replace {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
		resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	} else if v.resume {
		planWaitOn(ctx, req, resp, failedState, clusterResumeMetadata...)
	}
}

func planCreateVerdict(f createFacts) (v createVerdict) {
	kept := f.onFailed.ValueString() == failedKept
	if !kept && !f.onFailed.IsUnknown() && f.record.matches(f.latest) {
		v.replace = true
		v.diagnostics.AddWarning(fmt.Sprintf("The plan replaces cluster %q after its create failed", f.id),
			redactDiagnosticText(fmt.Sprintf("The platform still reports the cluster `failed`%s. Applying this plan deletes UID %s and creates the cluster again.", f.remoteDetail, f.record.UID)))
		return v
	}
	v.resume = !kept && f.failure.waits()
	createFailed := v.resume && f.ownFailure()
	summary := fmt.Sprintf("Cluster %q is failed", f.id)
	limits := "The platform doesn't scale or upgrade a `failed` cluster, though its `tags`, " +
		"`display_name` and `description` can still change."
	var what string
	switch {
	case !f.failure.waits():
		summary += " after a cancel"
		what = "That's what cancelling its operation leaves, so the plan doesn't change it. " + limits
	case kept:
		what = "`on_failed` is `keep`, so the plan doesn't change it. " + limits
	case createFailed:
		what = fmt.Sprintf("Its create didn't finish. The platform can still bring it back to `active`. The plan updates it. `terraform apply` waits until it recovers or stays `failed` for %s after its operation completed. "+
			"If it stays `failed` that long, the apply records that its create failed without deleting it, and the next plan replaces the cluster. If the create timeout ends first, nothing is deleted and the next plan tries again.", shortDuration(f.window))
	default:
		what = fmt.Sprintf("Its last change didn't finish. The platform can still bring it back to `active`. The plan updates it. `terraform apply` waits up to %s for it to recover. If it doesn't, the apply fails and nothing is deleted.", shortDuration(f.window))
	}
	detail := fmt.Sprintf("The platform reports the cluster `failed`%s. %s", f.failure.Detail, what)
	if !createFailed {
		detail += " " + failedAdvice(f.record.recoversUnattended(f.onCreateTimeout))
	}
	if v.resume {
		detail += " To keep the cluster as it is, and plan no change for it, set `on_failed = \"keep\"`."
	}
	v.diagnostics.AddWarning(summary, redactDiagnosticText(detail))
	return v
}

// failedAdvice is the way to create a failed cluster again. A configuration that
// keeps creates, such as an unattended pipeline, is never told to run
// `-replace`: replacement there needs proof its own create failed.
func failedAdvice(keepsCreates bool) string {
	if keepsCreates {
		return "The provider plans no replacement without proof that this cluster's own create failed. Plan and apply the same configuration to wait again, or run `terraform destroy`."
	}
	return replaceAdvice("cluster", ResourceName(clusterResourceSuffix))
}

// replaceAdvice is the way out of a failed object: create it again, or delete it.
// `allow_replace` is there because replacing a cluster without this provider's
// create token, such as an imported one, is refused without it
// (create_guard.go). Only a cluster reaches it: it's the only kind with
// `waitsOutFailed` and a provisional create failure without a `reportWait`.
func replaceAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, set `allow_replace = true` on this resource, run "+
		"`terraform apply -replace=<address>` with this resource's address, such as %s.example, then "+
		"remove `allow_replace`. To delete it, run `terraform destroy`.", kind, resourceName)
}
