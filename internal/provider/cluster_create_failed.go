package provider

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const failedCreateKey = "failed_create"

// Only a create that ended in failure can set this mark. A failed update or
// delete must never make a cluster eligible for automatic replacement.
func recordFailedCreate(ctx context.Context, private privateWriter, failed bool) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	var raw []byte
	if failed {
		raw = []byte("true")
	}
	return private.SetKey(ctx, failedCreateKey, raw)
}

func hasFailedCreate(ctx context.Context, private privateState) bool {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return false
	}
	raw, diags := private.GetKey(ctx, failedCreateKey)
	return !diags.HasError() && string(raw) == "true"
}

// failedClusterWait carries the UID from the read that found the failure.
// The cluster may already be gone by the time the wait is reported.
type failedClusterWait struct {
	error
	uid string
}

func (e failedClusterWait) Unwrap() error { return e.error }

func reportClusterCreateWait(ctx context.Context, resp *resource.CreateResponse, keep, createdHere bool, summary string, err error) {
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
	if createdHere && !failedWhenStopped(err) {
		resp.Diagnostics.Append(recordFailedCreate(ctx, resp.Private, true)...)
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

func planFailedCreateReplacement(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, id string, f failedRead) bool {
	if !hasFailedCreate(ctx, req.Private) {
		return false
	}
	uid := heldUID(ctx, req.Private)
	if uid == "" {
		return false
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
	resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	resp.Diagnostics.AddWarning(fmt.Sprintf("The plan replaces cluster %q after its create failed", id),
		redactDiagnosticText(fmt.Sprintf("The platform still reports the cluster `failed`%s. Applying this plan deletes UID %s and creates the cluster again.", f.Detail, uid)))
	return true
}
