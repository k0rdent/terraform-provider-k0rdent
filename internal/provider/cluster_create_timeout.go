package provider

import (
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

func onCreateTimeoutSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(createTimeoutTaints, createTimeoutKeeps)},
		MarkdownDescription: "What a create does when its wait reaches `timeouts.create`. `taint`, the default when unset, " +
			"returns an error and lets Terraform plan replacement. For an accepted create with a verified UID, `keep` records unfinished work without taint. State preserves the last confirmed lifecycle unless readiness needs confirmation. " +
			"Apply waits when the plan schedules recovery for an unfinished create. Pending execution evidence alone does not schedule a wait. An active cluster can retain that evidence while its operation is still running. If the same cluster reports the original create execution as `succeeded` while `active`, the provider retires that execution from failed-create recovery. " +
			"A refresh reporting `failed` follows `on_failed`. Automatic replacement of a failed create still requires execution proof.\n\nA refused claim leaves no new row before transfer. After a possible transfer, check the retained UID and proposed receipt before retrying. Without `keep`, a failed create returns an error and taints a retained row. With `keep`, a verified failure warns and stays untainted. " +
			"A create kept after a timeout or unconfirmed read can fail later. Consider a failed cluster without cancellation. While evidence is pending, a normal `on_failed = \"wait\"` plan schedules an in-place update. Apply waits through the failure window and can record the failure. " +
			"Once recorded, the next normal plan can immediately propose replacement only if the original non-cancelled execution, UID, operation completion time and `failed` state still match. " +
			"Missing execution ID or completion time means ordinary recovery without automatic replacement. Cancellation, `on_failed = \"keep\"` and adopt-only plans prevent automatic replacement. If `timeouts.create` ends first, nothing is deleted. A `create_token` alone doesn't change a failed create's error to a warning. A token-matched cluster already `failed` needs `keep`.\n\n" +
			"An unsettled claim fails without a new row before transfer. When an accepted create has a verified UID but its outcome is inconclusive, `keep` records that UID and the last confirmed state. " +
			"Conflicting identity after a sparse response leaves no new row. A final 404 clears the row with or without a durable token. A missing poll UID leaves a verified create pending under `keep`. A full response and matching poll can preserve the original UID on a later UID mismatch. An unreadable response can retain a previously verified UID. " +
			"If that state was `active`, `state` stays unset until a later read confirms readiness. A create rejected before acceptance still errors.\n\n" +
			"If the final readback rejects the identity after a verified create with a durable token, " + rejectedReadbackClears + " " +
			"Without a durable token, the rejected readback keeps the verified UID and Terraform marks the row tainted. " +
			"The next apply plans replacement, and a destroy-first plan can delete the cluster with that UID. " +
			"Verify the UID and run `terraform untaint <address>` before applying again to keep it.\n\n" +
			"Use a `self.state == \"active\"` postcondition when a pipeline requires readiness. On retry, `state` stays unknown while creation or readiness remains unresolved. " +
			"A saved plan schedules the wait that apply performs. Apply requires the recorded UID and a confirmed lifecycle state.\n\n" +
			"With `keep`, the wait ends early to read the Kubernetes version and VPC for the kept row. It keeps " + keptReserveRule + ". " +
			"A cluster that would become ready in that time is kept as `creating`, and the warning says the wait ended early.\n\n" +
			"A verified UID comes from the create's answer, from a read back proving this create made the cluster, or from a `create_token` claim. " +
			"These are the proofs a finished create already needs. " +
			"An interrupted wait is kept the same way whatever this is set to, for an accepted create with a verified UID. " +
			"While the create is unfinished, the next plan proposes an in-place update whose apply waits for it. Once it settles, that plan can be empty. " +
			"Terraform usually exits nonzero with `execution halted`. " +
			"Terraform 1.16 and later can instead report completion if the interrupt arrives as creation finishes. " +
			"Without a verified UID, an interrupted wait still returns an error and taints the row. This timeout policy stays local.",
	}
}

const rejectedReadbackClears = "state records no cluster. The next apply with the same configuration reads the cluster at that ID first. " +
	"It claims a visible cluster carrying the configured create token. " +
	"It refuses a visible cluster whose ownership it cannot prove. " +
	"It sends a create if the platform reports no cluster. " +
	"A `terraform destroy` before that apply finds no cluster in state. " +
	"To remove the cluster, run that apply first, then destroy. " +
	"With `adopt_only`, use an import block for this cluster."

// clusterRefreshOutcome is what the next refresh of a kept cluster decides.
const clusterRefreshOutcome = "If the next refresh reads it `active` with no ownership work remaining, the plan is empty. " +
	"If it reads `failed`, the plan follows `on_failed`. "

func stoppedCreateWarning(err error) (string, diag.Diagnostic) {
	return keptCreateWarning(nameCluster, ResourceName(clusterResourceSuffix), clusterRefreshOutcome, err)
}

func unconfirmedClusterCreate(state clusterModel, uid string) bool {
	return state.OnCreateTimeout.ValueString() == createTimeoutKeeps && uid != "" &&
		(state.State.IsNull() || state.State.ValueString() == creatingState)
}
