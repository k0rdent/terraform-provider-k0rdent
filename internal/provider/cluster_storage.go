package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

const maxStorageRaises = 3

func storageCeilingAttribute() schema.Int64Attribute {
	return schema.Int64Attribute{
		Optional: true,
		Computed: true,
		MarkdownDescription: fmt.Sprintf("Storage the cluster declares, in GiB. It's charged against the organization's and the "+
			"project's `storage_gib` quota, and isn't enforced on the storage array. From %d to %d.\n\nIt can "+
			"be raised in place and never lowered: a lower value is refused at plan time, since the "+
			"platform refuses it too. Left out, the cluster keeps whatever ceiling it has, and removing it "+
			"from configuration doesn't clear it. The provider sends an increase once the cluster is "+
			"`active`. If the API refuses it while the cluster or its quota accounting settles, the "+
			"provider retries after the cluster settles. A raise past a quota is refused with the amount "+
			"that would be admitted.",
			k0rdent.ClusterStorageCeilingGiBMinimum, k0rdent.ClusterStorageCeilingGiBMaximum),
		Validators: []validator.Int64{int64validator.Between(
			k0rdent.ClusterStorageCeilingGiBMinimum, k0rdent.ClusterStorageCeilingGiBMaximum)},
		PlanModifiers: []planmodifier.Int64{
			int64planmodifier.UseStateForUnknown(),
			neverLowered{"The storage ceiling can be raised and never lowered."},
		},
	}
}

type neverLowered struct{ described }

func (neverLowered) PlanModifyInt64(ctx context.Context, req planmodifier.Int64Request, resp *planmodifier.Int64Response) {
	if isAdoptOnly(ctx, req.Config) {
		return
	}
	if from, to := req.StateValue, resp.PlanValue; lowered(from, to) {
		addLoweredCeilingError(&resp.Diagnostics, from.ValueInt64(), to.ValueInt64())
	}
}

func addLoweredCeilingError(diags *diag.Diagnostics, from, to int64) {
	diags.AddAttributeError(path.Root("storage_ceiling_gib"), "The storage ceiling can't be lowered",
		fmt.Sprintf("The cluster's storage ceiling is %d GiB and the configuration asks for %d. The platform "+
			"raises a ceiling and never lowers one, and refuses a lower value. Keep %d or more, or replace "+
			"the cluster, with `terraform apply -replace=<address>`, to start it at %d.", from, to, from, to))
}

func storageLowered(plan, state clusterModel) (from, to int64, down bool) {
	s, p := state.StorageCeilingGiB, plan.StorageCeilingGiB
	return s.ValueInt64(), p.ValueInt64(), lowered(s, p)
}

func storageRequest(v types.Int64) *k0rdent.ClusterStorage {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return &k0rdent.ClusterStorage{CeilingGiB: v.ValueInt64()}
}

func storageRaised(plan, state clusterModel) bool {
	to := plan.StorageCeilingGiB
	if to.IsNull() || to.IsUnknown() {
		return false
	}
	from := state.StorageCeilingGiB
	return from.IsNull() || from.IsUnknown() || to.ValueInt64() > from.ValueInt64()
}

func (r *clusterResource) raiseStorage(ctx context.Context, h heldCluster, ceiling types.Int64, wait func(context.Context) error) diag.Diagnostics {
	var diags diag.Diagnostics
	ctx = k0rdent.WithRequestOperation(ctx, "updateCluster")
	body := k0rdent.ClusterUpdateRequest{Storage: storageRequest(ceiling)}
	for attempt := 1; ; attempt++ {
		got, resp, raw, err := sdkResult(managedWrite(ctx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
			return r.meta.clusterScope().Client.UpdateCluster(ctx, h.target.region, h.target.project, h.id, body)
		}))
		if err != nil {
			addAPIError(&diags, "raise the cluster's storage ceiling", nil, nil, err)
			return diags
		}
		taken, unsettled, refusal := judgeClusterWrite(got != nil, resp, raw,
			func(*k0rdent.APIError) bool { return unsettledRaise(resp, raw) })
		switch {
		case taken:
			noteSent(ctx, "storage raise")
			return diags
		case unsettled == nil:
			addAdvisedError(&diags, "Could not raise the cluster's storage ceiling", "", refusal)
			return diags
		case attempt >= maxStorageRaises:
			addAdvisedError(&diags, "Could not raise the cluster's storage ceiling", fmt.Sprintf("The platform "+
				"refused the storage ceiling raise %d times while the cluster or its quota accounting was settling, "+
				"waiting for the cluster to settle before each one. Nothing was changed. Run the apply again once "+
				"the cluster reads `active`.", attempt), unsettled)
			return diags
		}
		tflog.Info(ctx, "the platform refused the storage ceiling raise while the cluster was settling, so "+
			"it's sent again once the cluster settles", withRequestID(map[string]any{
			nameCluster: h.id, nameAttempt: attempt,
		}, resp, raw))
		if err := wait(ctx); err != nil {
			addClusterWaitError(&diags, "The cluster did not settle for its storage ceiling raise", changeKeepsRunning, err)
			return diags
		}
	}
}

func unsettledRaise(resp *http.Response, body []byte) bool {
	if resp == nil || resp.StatusCode != http.StatusConflict {
		return false
	}
	var refusal *k0rdent.APIError
	return errors.As(k0rdent.CheckResponse(resp, body), &refusal) && onlyReasons(refusal, conflictState, conflictVersion)
}

func storageCeilingFrom(storage *k0rdent.ClusterStorage) types.Int64 {
	if storage == nil {
		return types.Int64Null()
	}
	return types.Int64Value(storage.CeilingGiB)
}
