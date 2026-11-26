package provider

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const failedCreateKey = "failed_create"

// Only a create that ended in failure can mark its UID. The framework starts
// every Create with empty private data, including the create in a replacement.
func recordFailedCreate(ctx context.Context, private privateWriter, uid string) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	var raw []byte
	if uid != "" {
		raw = []byte(strconv.Quote(uid))
	}
	return private.SetKey(ctx, failedCreateKey, raw)
}

func failedCreateUID(ctx context.Context, private privateState) string {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return ""
	}
	raw, diags := private.GetKey(ctx, failedCreateKey)
	if diags.HasError() {
		return ""
	}
	uid, err := strconv.Unquote(string(raw))
	if err != nil {
		return ""
	}
	return uid
}

func heldFailedCreateUID(ctx context.Context, private privateState) string {
	if uid := failedCreateUID(ctx, private); uid == heldUID(ctx, private) {
		return uid
	}
	return ""
}

// failedClusterWait carries the UID from the read that found the failure.
// The cluster may already be gone by the time the wait is reported.
type failedClusterWait struct {
	error
	uid, reason string
}

func (e failedClusterWait) Unwrap() error { return e.error }

func reportClusterCreateWait(ctx context.Context, resp *resource.CreateResponse, keep, createdHere, afterReady bool, summary string, err error) {
	var failed failedClusterWait
	if !errors.As(err, &failed) {
		addWaitError(&resp.Diagnostics, summary, err)
		return
	}
	uid := heldUID(ctx, resp.Private)
	if uid != "" && failed.uid != "" && uid != failed.uid {
		resp.Diagnostics.AddError(summary, "The cluster UID changed while the create waited. Nothing was deleted.")
		return
	}
	if uid == "" {
		uid = failed.uid
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("state"), types.StringValue(failedState))...)
	if uid != "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("uid"), types.StringValue(uid))...)
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, uid)...)
	}
	if !keep || uid == "" {
		addAdvisedError(&resp.Diagnostics, summary, "Nothing was deleted. Terraform marks the cluster tainted. The next apply plans to replace it. To only remove it, run `terraform destroy`.", err)
		return
	}
	next := "The next normal apply can wait for it again if it still reads `failed`."
	switch {
	case failed.reason == string(k0rdent.StateReasonCANCELLED):
		next = "The next plan keeps it as cancelled."
	case createdHere && !afterReady && !failedWhenStopped(err):
		resp.Diagnostics.Append(recordFailedCreate(ctx, resp.Private, uid)...)
		next = "The next plan replaces it if it still reads `failed`, unless `on_failed` is `keep` or the plan is adopt-only."
	}
	warning := "The platform failed the cluster create"
	if !createdHere {
		warning = "The adopted cluster is failed"
	}
	resp.Diagnostics.AddWarning(warning,
		redactDiagnosticText(err.Error()+requestIDLine(requestIDIn(err)))+"\n\nState records the cluster untainted. Nothing was deleted. "+next+
			" Use a `self.state == \"active\"` postcondition to fail the run when the cluster isn't ready.")
}

// The replacement guard exempts only this computed path. Any other change
// that requires replacement still needs allow_replace.
var failedCreateReplacementPath = path.Root("state")

func (r *clusterResource) planFailedCreateReplacement(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	uid := heldFailedCreateUID(ctx, req.Private)
	if uid == "" || r.meta == nil || r.meta.Client == nil {
		return false
	}
	target, id, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State))
	if !ok {
		return false
	}
	// Terraform can skip refresh. Require a current read before planning a delete.
	got, _, _, err := r.reader(target, id)(ctx)
	if err != nil || got == nil || uidOf(got.Uid) != uid || stateString(got.State) != failedState {
		return false
	}
	if reasonString(got.StateReason) == string(k0rdent.StateReasonCANCELLED) {
		return false
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
	resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	resp.Diagnostics.AddWarning(fmt.Sprintf("The plan replaces cluster %q after its create failed", id),
		redactDiagnosticText(fmt.Sprintf("The platform still reports the cluster `failed`%s. Applying this plan deletes UID %s and creates the cluster again.", clusterStates.detail(*got), uid)))
	return true
}
