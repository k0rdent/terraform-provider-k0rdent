package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const (
	createTimeoutTaints = "taint"
	createTimeoutKeeps  = "keep"
)

// onCreateTimeoutSchemaAttributeFor is `on_create_timeout` on a resource
// other than the cluster, whose create has no failed-create recovery.
func onCreateTimeoutSchemaAttributeFor(kind string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(createTimeoutTaints, createTimeoutKeeps)},
		MarkdownDescription: "What a create does when its wait reaches `timeouts.create`. `taint`, the default when unset, " +
			"returns an error, so Terraform taints the " + kind + " and plans its replacement. To keep it instead, run " +
			"`terraform untaint <address>` before the next apply. With `keep`, an accepted create with a verified UID returns " +
			"a warning instead. State records the " + kind + " untainted with its last observed `state`, normally `creating`. " +
			"Nothing is cancelled or deleted. While the create is unfinished, the next plan proposes an in-place update whose apply waits for this same " +
			kind + ". Once it settles, that plan can be empty. A create the platform refuses or reports `failed`, or one without a verified UID, still returns an error.\n\n" +
			"A verified UID comes from the create's answer or from a read back proving this create made the " + kind + ". " +
			"A `create_token` claim proves it too, where the resource takes one. These are the proofs a finished create already needs.\n\n" +
			"With `keep`, a timed-out apply exits 0. Use a `self.state == \"active\"` postcondition when a pipeline requires readiness. " +
			"An interrupted wait is kept the same way whatever this is set to, for an accepted create with a verified UID. " +
			"Terraform still exits nonzero with `execution halted`. This setting stays local and is never sent to the platform.",
	}
}

// keptCreateWarning is the warning a create returns instead of an error when
// it stops waiting and keeps its row untainted, and the state it last read.
func keptCreateWarning(kind, resourceName, refresh string, err error) (string, diag.Diagnostic) {
	last := creatingState
	var stopped stoppedWaiting
	if errors.As(err, &stopped) && stopped.last != "" {
		last = stopped.last
	}
	summary := fmt.Sprintf("The %s is still being created", kind)
	next := "State records it untainted, and nothing was cancelled or deleted. " + refresh +
		"While its create remains unsettled, the next plan proposes an in-place update whose apply waits for this same " + kind + "."
	if waitInterrupted(err) {
		return last, diag.NewWarningDiagnostic(summary, fmt.Sprintf("The run was interrupted while the %s was `%s`. %s", kind, last, next))
	}
	expired := fmt.Sprintf("The create timeout expired with the %s `%s`.", kind, last)
	if stopped.reserved {
		expired = fmt.Sprintf("The wait ended shortly before `timeouts.create` with the %s `%s`. Under `keep` it stops early, "+
			"keeping %s, to read what a refresh records.", kind, last, keptReserveRule)
	}
	return last, diag.NewWarningDiagnostic(summary, fmt.Sprintf("%s %s If this run must produce a ready %s, "+
		"fail it with a `state == \"active\"` postcondition on `%s`.", expired, next, kind, resourceName))
}

func keepsOnTimeout(onCreateTimeout types.String) bool {
	return onCreateTimeout.ValueString() == createTimeoutKeeps
}

// keepsStoppedCreate reports a create wait that stopped while the create
// still ran, and whose row stays untainted. The create returned a verified
// UID, and either the run was interrupted or `on_create_timeout` is `keep`.
func keepsStoppedCreate(err error, uid string, keep bool) bool {
	return uid != "" && stillRunning(err) && !failedWhenStopped(err) && (keep || waitInterrupted(err))
}

// interruptedRun reports a run that was interrupted, not one out of time.
func interruptedRun(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// keptReadbackWarning is the warning a create returns when the run is
// interrupted during its final read, after the platform reported the object
// `active` and with its UID verified. Nothing reported a failure or another
// identity, so the row stays untainted, as for a stopped wait. Its `state`
// stays unset, since only a refresh confirms readiness.
func keptReadbackWarning(kind, refresh string) diag.Diagnostic {
	return diag.NewWarningDiagnostic(fmt.Sprintf("The %s's final read was interrupted", kind),
		fmt.Sprintf("The platform reported the %s `active`, and the run was interrupted while the provider read it back. "+
			"State records it untainted with its UID and no `state`, and nothing was cancelled or deleted. %s"+
			"Until a refresh confirms readiness, the next plan proposes an in-place update whose apply waits for this same %s.", kind, refresh, kind))
}
