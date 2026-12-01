package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

const pendingCreateKey = "pending_create"

type pendingCreate struct {
	UID       string `json:"uid"`
	Execution string `json:"execution"`
}

func (p pendingCreate) missing() bool { return p.UID == "" || p.Execution == "" }

func recordPendingCreate(ctx context.Context, private privateWriter, pending pendingCreate) diag.Diagnostics {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil
	}
	var raw []byte
	if !pending.missing() {
		var err error
		raw, err = json.Marshal(pending)
		if err != nil {
			return diag.Diagnostics{diag.NewErrorDiagnostic("Could not record the pending create", err.Error())}
		}
	}
	return private.SetKey(ctx, pendingCreateKey, raw)
}

func reportPendingCreateFailure(ctx context.Context, pending pendingCreate, observed *clusterCreateObservation, private privateWriter, err error, window time.Duration, diags *diag.Diagnostics) bool {
	var failed failedClusterWait
	if pending.missing() || observed.sawActive || !errors.As(err, &failed) {
		return false
	}
	mark := failedCreateMark{UID: pending.UID, Execution: pending.Execution, CompletedAt: observed.latest.completed}
	if !mark.matches(observed.latest) {
		return false
	}
	if failedWhenStopped(err) {
		stopped := "this run's create timeout ended first"
		if waitInterrupted(err) {
			stopped = "this run was interrupted first"
		}
		diags.AddError("The platform failed the cluster create", redactDiagnosticText(failed.Error())+"\n\n"+
			fmt.Sprintf("The provider records a failed create once it has stayed `failed` for %s after its operation "+
				"completed, and %s. Nothing was deleted. Plan again with the same "+
				"configuration: once that time has passed, the apply records the failed create without waiting, and "+
				"the plan after it replaces the cluster.", shortDuration(window), stopped))
		return true
	}
	// Platform source settles failed only under the running execution. A new
	// operation gets a new ID, so this failure can't follow active under the create.
	if ds := recordFailedCreate(ctx, private, mark); ds.HasError() {
		diags.Append(ds...)
		return true
	}
	if ds := recordPendingCreate(ctx, private, pendingCreate{}); ds.HasError() {
		diags.Append(ds...)
		return true
	}
	diags.AddWarning("The platform failed the cluster create",
		redactDiagnosticText(failed.Error())+"\n\nState records the cluster untainted with its UID and failed create operation. "+
			"Nothing was deleted. The next same-configuration plan replaces it. Use a `self.state == \"active\"` postcondition to fail this run when the cluster isn't ready.")
	return true
}

func pendingCreateOf(ctx context.Context, private privateState) pendingCreate {
	if v := reflect.ValueOf(private); !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return pendingCreate{}
	}
	raw, diags := private.GetKey(ctx, pendingCreateKey)
	var pending pendingCreate
	if diags.HasError() || json.Unmarshal(raw, &pending) != nil || pending.missing() {
		return pendingCreate{}
	}
	return pending
}
