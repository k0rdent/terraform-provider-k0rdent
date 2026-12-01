package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const failedCreateKey = "failed_create"

type failedCreateMark struct {
	UID         string    `json:"uid"`
	Execution   string    `json:"execution"`
	CompletedAt time.Time `json:"completedAt"`
}

func (m failedCreateMark) missing() bool {
	return m.UID == "" || m.Execution == "" || m.CompletedAt.IsZero()
}

// matches requires a complete mark, so nothing promises a replacement that
// recordFailedCreate would then refuse to record.
func (m failedCreateMark) matches(now clusterNow) bool {
	return !m.missing() && now.found && now.uid == m.UID && now.state == k0rdent.ClusterStateFailed &&
		now.execution == m.Execution && now.completed.Equal(m.CompletedAt) &&
		now.status == k0rdent.OperationStatusFailed && now.reason != string(k0rdent.StateReasonCANCELLED)
}

func recordFailedCreate(ctx context.Context, private privateWriter, mark failedCreateMark) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	var raw []byte
	if !mark.missing() {
		var err error
		raw, err = json.Marshal(mark)
		if err != nil {
			return diag.Diagnostics{diag.NewErrorDiagnostic("Could not record the failed create", err.Error())}
		}
	}
	return private.SetKey(ctx, failedCreateKey, raw)
}

func failedCreate(ctx context.Context, private privateState) failedCreateMark {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return failedCreateMark{}
	}
	raw, diags := private.GetKey(ctx, failedCreateKey)
	var mark failedCreateMark
	if diags.HasError() || json.Unmarshal(raw, &mark) != nil || mark.missing() {
		return failedCreateMark{}
	}
	return mark
}

func heldFailedCreate(ctx context.Context, private privateState) failedCreateMark {
	if mark := failedCreate(ctx, private); mark.UID == heldUID(ctx, private) {
		return mark
	}
	return failedCreateMark{}
}

// failedClusterWait carries the UID from the read that found the failure.
// The cluster may already be gone by the time the wait is reported.
type failedClusterWait struct {
	error
	uid, reason string
}

func (e failedClusterWait) Unwrap() error { return e.error }

func reportClusterCreateWait(ctx context.Context, resp *resource.CreateResponse, keep, createdHere bool, mark failedCreateMark, summary string, err error) {
	var failed failedClusterWait
	if !errors.As(err, &failed) {
		addWaitError(&resp.Diagnostics, summary, err)
		return
	}
	uid := heldUID(ctx, resp.Private)
	if uid != "" && failed.uid != "" && uid != failed.uid {
		if keep {
			resp.Diagnostics.AddWarning(summary, fmt.Sprintf("The cluster UID changed while the create waited. "+
				"State keeps UID %s untainted and records nothing as failed. Nothing was deleted. Plan again.", uid))
			return
		}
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
	case createdHere && !mark.missing() && !failedWhenStopped(err):
		resp.Diagnostics.Append(recordFailedCreate(ctx, resp.Private, mark)...)
		next = "The next plan replaces it if the same create operation still reads `failed`, unless `on_failed` is `keep` or the plan is adopt-only."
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
	mark := heldFailedCreate(ctx, req.Private)
	if mark.missing() || r.meta == nil || r.meta.Client == nil {
		return false
	}
	target, id, ok := plannedTarget(ctx, r.meta, tfsdk.Plan(req.State))
	if !ok {
		return false
	}
	// Terraform can skip refresh. Require a current read before planning a delete.
	got, _, _, err := r.reader(target, id)(ctx)
	if err != nil || got == nil || !mark.matches(snapshotOfCluster(*got)) {
		return false
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
	resp.RequiresReplace = append(resp.RequiresReplace, failedCreateReplacementPath)
	resp.Diagnostics.AddWarning(fmt.Sprintf("The plan replaces cluster %q after its create failed", id),
		redactDiagnosticText(fmt.Sprintf("The platform still reports the cluster `failed`%s. Applying this plan deletes UID %s and creates the cluster again.", clusterStates.detail(*got), mark.UID)))
	return true
}
