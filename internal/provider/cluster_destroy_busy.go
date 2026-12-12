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
)

const onDestroyBusyAttribute = "on_destroy_busy"

const (
	destroyCancels = "cancel"
	destroyWaits   = "wait"
)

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

func destroyBusyOf(v types.String) string {
	if v.ValueString() == destroyWaits {
		return destroyWaits
	}
	return destroyCancels
}

func keepDestroySettings(ctx context.Context, plan clusterModel, st *tfsdk.State, diags *diag.Diagnostics) {
	if !diags.HasError() || st.Raw.IsNull() {
		return
	}
	diags.Append(st.SetAttribute(ctx, path.Root(onDestroyBusyAttribute), plan.OnDestroyBusy)...)
	diags.Append(st.SetAttribute(ctx, path.Root(onFailedAttribute), plan.OnFailed)...)
	diags.Append(st.SetAttribute(ctx, path.Root(nameTimeouts), plan.Timeouts)...)
}

func planOverPrior(plan, prior clusterModel) clusterModel {
	out := plan
	o, p := reflect.ValueOf(&out).Elem(), reflect.ValueOf(prior)
	for i := range o.NumField() {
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
