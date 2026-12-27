package provider

import (
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// The two values `on_create_timeout` takes.
const (
	createTimeoutTaints = "taint"
	createTimeoutKeeps  = "keep"
)

// Optional and not Computed, with no default, so leaving it out keeps the
// taint behavior.
func onCreateTimeoutSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(createTimeoutTaints, createTimeoutKeeps)},
		MarkdownDescription: "What a create does when its wait reaches `timeouts.create`. `taint`, the " +
			"default when unset, returns an error. Terraform keeps the cluster in state and taints it, so " +
			"the next apply plans a replacement. `keep` records the last lifecycle state the wait read, " +
			"normally `creating`, " +
			"without an error or taint. The next plan is an in-place update with `state` unknown, and its " +
			"apply waits for the same cluster. If it settled between runs, the refresh reads `active` and " +
			"the plan is empty.\n\n" +
			"When the platform fails a create, the provider records its UID and `state = \"failed\"`. Without " +
			"`keep`, the create returns an error and Terraform taints the cluster. With `keep`, the provider " +
			"warns and Terraform leaves it untainted. After the failure window, the next normal plan calls for " +
			"replacement only if the same UID and create execution still report `failed`, the operation completion time is unchanged, and `on_failed` isn't `keep`. " +
			"An adopt-only plan keeps it for a later destroy. A create kept after a timeout or an unconfirmed read, " +
			"which the platform fails later, takes one more run once the failure window has passed: the next plan is an in-place update whose apply " +
			"waits until the cluster has stayed `failed` for the window, counted from its operation's completion time, and records the failed create, " +
			"and the plan after it calls for replacement. An apply whose `timeouts.create` ends first deletes nothing, and a same-configuration plan tries again. " +
			"A `create_token` alone doesn't change a failed create's error to a warning. " +
			"If the create finds a token-matched cluster that's already `failed`, it needs `keep` to record it.\n\n" +
			"When a create has a UID but the wait or readback can't confirm the outcome, `keep` records that UID " +
			"and warns. That includes a read that answers another UID or none, which is never recorded as a " +
			"failure. It records the last known state unless that state was `active`. In that case it leaves `state` " +
			"unset so a stale observation can't satisfy an active postcondition. A create rejected before acceptance still errors.\n\n" +
			"With `keep`, use a postcondition such as `condition = self.state == \"active\"` when a pipeline " +
			"requires a ready cluster. The postcondition fails the run when creation timed out or failed. " +
			"On a retry while the cluster is still creating or its lifecycle state is unavailable, `state` is unknown at plan, " +
			"so the saved plan reaches its apply and waits. The apply requires the recorded UID and a confirmed lifecycle state.\n\n" +
			"`keep` also covers a run that's interrupted while the create waits, such as by a CI cancel or a " +
			"job timeout: Create records the cluster the same way. Terraform still ends that run with " +
			"`execution halted` and a non-zero exit code. A `create_token` does the same for an interrupt, " +
			"but not for a timeout. " +
			"Never sent to the platform.",
	}
}

func stoppedCreateWarning(err error) (string, diag.Diagnostic) {
	last := creatingState
	var stopped stoppedWaiting
	if errors.As(err, &stopped) && stopped.last != "" {
		last = stopped.last
	}
	const summary = "The cluster is still being created"
	next := "State records it untainted, and nothing was cancelled or deleted. The next " +
		"`terraform plan` proposes an in-place update whose apply waits for this same cluster, or a refresh reads it settled and plans nothing."
	if waitInterrupted(err) {
		return last, diag.NewWarningDiagnostic(summary, fmt.Sprintf("The run was interrupted while the cluster was `%s`. %s", last, next))
	}
	return last, diag.NewWarningDiagnostic(summary, fmt.Sprintf("The create timeout expired with the cluster `%s`. %s If this run must produce a ready cluster, "+
		"fail it with a `state == \"active\"` postcondition on `%s`.", last, next, ResourceName(clusterResourceSuffix)))
}

func unconfirmedClusterCreate(state clusterModel, uid string) bool {
	return state.OnCreateTimeout.ValueString() == createTimeoutKeeps && uid != "" &&
		(state.State.IsNull() || state.State.ValueString() == creatingState)
}
