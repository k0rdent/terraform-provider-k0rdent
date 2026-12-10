package provider

import (
	"context"
	"fmt"
	"reflect"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The platform deletes a cluster only from `active` or `failed`, and its 409
// names cancelCluster as the way through. `on_destroy_busy` picks between
// cancelling the running operation, which always ends, and waiting for it, which
// lets it land but can outlast the delete timeout. The default cancels, since a
// destroy that waits would never end on a cluster wedged mid-operation. Unset is
// `cancel`, which is what every destroy did before the attribute, so an older
// state reads the same. The value is never sent, and a destroy reads it from
// state like `timeouts`, so it takes effect once an apply records it.

const onDestroyBusyAttribute = "on_destroy_busy"

// The two values `on_destroy_busy` takes.
const (
	destroyCancels = "cancel"
	destroyWaits   = "wait"
)

// Optional and not Computed, with no default, so a configuration that never
// mentions it plans no change after an upgrade. Null reads as `cancel`.
func onDestroyBusySchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.OneOf(destroyCancels, destroyWaits)},
		MarkdownDescription: "What a destroy does when the cluster is `creating` or `updating`, which the " +
			"platform refuses to delete. `cancel`, the default when unset, cancels the running operation " +
			"and then deletes the cluster. Whatever that operation was doing doesn't finish, and a cancelled " +
			"upgrade leaves the cluster `failed`. `wait` waits for the operation to finish and then deletes " +
			"the cluster, within the delete timeout. If another operation starts in the meantime, it waits " +
			"for that one too. An operation that outlasts the timeout fails the destroy with nothing " +
			"deleted, so a cluster wedged mid-operation needs `cancel`.\n\n" +
			"Never sent to the platform. A destroy reads it from state, like `timeouts`, so change it in " +
			"an apply before the destroy that should use it. That apply sends nothing and doesn't wait, " +
			"even while the cluster is mid-operation. A create that stops waiting or fails records it, so " +
			"the destroy of that cluster follows it too. To change it on a tainted cluster, run " +
			"`terraform untaint` on the cluster first: otherwise the apply plans a new cluster in its " +
			"place, and the destroy of this one reads the value already in state.",
	}
}

// Anything but `wait` cancels.
func destroyBusyOf(v types.String) string {
	if v.ValueString() == destroyWaits {
		return destroyWaits
	}
	return destroyCancels
}

// A create that got as far as an id and no further still needs the attributes a
// destroy reads from state, or they'd be null, which means `cancel` and the
// provider's default timeout.
func keepDestroySettings(ctx context.Context, plan clusterModel, st *tfsdk.State, diags *diag.Diagnostics) {
	if st.Raw.IsNull() {
		return
	}
	diags.Append(st.SetAttribute(ctx, path.Root(onDestroyBusyAttribute), plan.OnDestroyBusy)...)
	diags.Append(st.SetAttribute(ctx, path.Root(onFailedAttribute), plan.OnFailed)...)
	diags.Append(st.SetAttribute(ctx, path.Root("timeouts"), plan.Timeouts)...)
}

// onlyProviderSettingsChanged says an update changes nothing the platform holds.
// The metadata fields are the caller's to compare, since it already has.
func onlyProviderSettingsChanged(plan, state clusterModel) bool {
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), boundRef(state),
		k0rdent.ClusterState(state.State.ValueString()))
	return change == refUnchanged && plan.NodePool.Equal(state.NodePool) &&
		!securityGroupsChanged(plan, state) && !storageRaised(plan, state)
}

// planOverPrior is the state an update that sends nothing writes: the plan,
// with prior state for each attribute the plan left unknown. Terraform requires
// the result to match every value the plan knew, so prior state can't stand in
// for those, even where the platform reads the two as the same.
func planOverPrior(plan, prior clusterModel) clusterModel {
	out := plan
	o, p := reflect.ValueOf(&out).Elem(), reflect.ValueOf(prior)
	for i := range o.NumField() {
		// An unexported field is bookkeeping, not an attribute.
		if !o.Type().Field(i).IsExported() {
			continue
		}
		if v, ok := o.Field(i).Interface().(interface{ IsUnknown() bool }); ok && v.IsUnknown() {
			o.Field(i).Set(p.Field(i))
		}
	}
	return out
}

func awaitTimedOutAdvice(state string, keep bool) string {
	return fmt.Sprintf("The cluster is `%s`, and `on_destroy_busy` is `wait`, so the destroy waited for "+
		"that operation to finish rather than cancel it, and the delete timeout ran out first. Nothing "+
		"was deleted and the cluster stays in state. Run the destroy again to keep waiting, raise "+
		"`timeouts.delete`, or set `on_destroy_busy = \"cancel\"` and apply before destroying to cancel "+
		"the operation instead. That apply sends nothing and doesn't wait.%s To "+
		"cancel the operation and keep the cluster, invoke the `%s` action.", state,
		busyUntaintAdvice(keep), ResourceName(clusterCancelOperationActionSuffix))
}

func busyUntaintAdvice(keep bool) string {
	if keep {
		return ""
	}
	return " If the cluster is tainted, run `terraform untaint` on it first, or the apply replaces it rather than recording the change."
}
