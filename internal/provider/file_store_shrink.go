package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A replacement that deletes first carries the create plan's decrease into
// Delete. The create replan can then keep the value after the old store is gone.
var fileStoreDecreaseKey = privateKey[string]{nameCapacityDecrease, "the planned file store decrease"}

// Like a cluster's takeover_shrink, this must be a planned value. Terraform
// replans during apply and replaces the plan private data with that new result.
// It compares known planned values before letting the provider send a write.
func fileStoreDecreaseSchema() schema.StringAttribute {
	return schema.StringAttribute{
		Computed: true,
		MarkdownDescription: "The old and new capacities when the plan lowers the store's size. For a takeover, it also names the store's UID. " +
			"If apply finds a decrease the plan didn't show, Terraform or OpenTofu can report `Provider produced inconsistent final plan`. " +
			"The error may call this a provider bug. This can happen if the new size was unknown in the plan. " +
			"The CLI stops the decrease before it reaches the file store. " +
			"Plan again when the new size is known and check both sizes before you apply. " +
			"This value is null when no decrease is planned and after the next refresh.",
		PlanModifiers: []planmodifier.String{nullUnlessPlanned{}},
	}
}

const unmeasuredStoreWarning = "The platform may accept any smaller size if it hasn't measured how much the store holds."

func planFileStoreDecrease(ctx context.Context, from, to types.Int64, id, takeoverUID string, resp *resource.ModifyPlanResponse) string {
	if hasKnownValue(from) && to.IsUnknown() {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameCapacityGiB), "The file store size is unknown",
			"The plan can't see the new `capacity_gib`. If it turns out to be smaller, Terraform or OpenTofu can report "+
				"`Provider produced inconsistent final plan` and call it a provider bug. The decrease is stopped before it reaches the file store. "+
				"Plan again when the new size is known and check both sizes before you apply.")
		return ""
	}
	if !lowered(from, to) {
		return ""
	}
	have, want := from.ValueInt64(), to.ValueInt64()
	decrease := fileStoreDecrease(have, want, takeoverUID)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameCapacityDecrease), decrease)...)
	// A warning leaves destroy available. It also gives recovery advice if an
	// apply that replans the change finds a different decrease.
	resp.Diagnostics.AddAttributeWarning(path.Root(nameCapacityGiB), "The file store's size goes down", redactDiagnosticText(fmt.Sprintf(
		"Apply lowers the size: `capacity_gib` goes from %d to %d on %q. "+
			unmeasuredStoreWarning+" Check that the store holds less than %d GiB before you apply. "+
			"Plan again if apply reports an inconsistent final plan. Make sure the plan shows the store ID and both sizes.", have, want, id, want)))
	return decrease
}

func fileStoreDecrease(from, to int64, takeoverUID string) string {
	sizes := fmt.Sprintf("%d GiB to %d GiB", from, to)
	if takeoverUID != "" {
		return sizes + " on the store with UID " + takeoverUID
	}
	return sizes
}

type fileStoreResize struct {
	to          int64
	planned     string
	takeoverUID string
}

func (r fileStoreResize) refuses(have int64, id string, ds *diag.Diagnostics) bool {
	if have <= r.to || r.planned == fileStoreDecrease(have, r.to, r.takeoverUID) {
		return false
	}
	ds.AddAttributeError(path.Root(nameCapacityGiB), "The plan didn't show this file store decrease", redactDiagnosticText(fmt.Sprintf(
		"The file store %q has %d GiB of capacity and the plan asks for %d GiB. Nothing was changed. "+
			"Plan again with a refresh and check the decrease before you apply. "+
			"If the ID or `capacity_gib` is still unknown, set it to a value the plan can show.", id, have, r.to)))
	return true
}
