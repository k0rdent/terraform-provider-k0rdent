package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type clusterReceiptRotation struct {
	Receipt   string `json:"receipt"`
	TagDigest string `json:"tagDigest"`
}

var clusterReceiptRotationKey = privateKey[clusterReceiptRotation]{"cluster_receipt_rotation", "the pending cluster receipt rotation"}

func recordClusterOwnership(ctx context.Context, state *tfsdk.State, private privateWriter, receipt string, ds *diag.Diagnostics) {
	recordOwnershipReceipt(ctx, private, receipt, ds)
	digest := types.StringNull()
	if receipt != "" {
		digest = types.StringValue(receiptDigest(receipt))
	}
	ds.Append(state.SetAttribute(ctx, path.Root("create_receipt_digest"), digest)...)
}

func (h heldCluster) rotateClusterReceipt(ctx context.Context, heldReceipt string,
	rotation clusterReceiptRotation, verify func(context.Context, cluster.Observation) bool, ds *diag.Diagnostics) {
	read := func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		a := h.get(ctx)
		got, resp, body, err := a.pollResult(ctx, "read before rotating the create receipt")
		if err != nil || got == nil {
			return got, resp, body, err
		}
		if a.kind != clusterSame || got.Id != h.id || tokenDigest(createTokenOf(presentMap(got.Tags))) != rotation.TagDigest {
			return nil, resp, body, errors.New("the cluster no longer matches the recorded ID, UID and create token")
		}
		if err := checkRotation(ctx, *got, heldReceipt, verify); err != nil {
			return nil, resp, body, err
		}
		return got, resp, body, nil
	}
	ctx = withPermit(ctx, requireClaimedRead(read))
	tag := ownershipReceiptTag[cluster.Observation, string]{tags: func(c *cluster.Observation) *map[string]string { return &c.Tags }, value: rotation.Receipt}
	tag.rotate(ctx, nameCluster, read,
		func(ctx context.Context, tags *map[string]string) (*cluster.Observation, *http.Response, []byte, error) {
			updated, resp, raw, err := sdkResult(managedWrite(ctx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
				noteTransfer(ctx)
				client := cluster.Client{Wire: h.client.ClientInterface}
				return client.UpdateCluster(ctx, h.target.region, h.target.project, h.id,
					k0rdent.ClusterUpdateRequest{Tags: tags})
			}))
			if err != nil || updated == nil {
				return updated, resp, raw, err
			}
			// A PATCH echo does not establish what the old row will read.
			heldReceipt = rotation.Receipt
			if p := watchedPin(ctx); p != nil {
				p.proof.Receipt = receiptDigest(heldReceipt)
			}
			return read(ctx)
		}, ds)
}

func checkRotation(ctx context.Context, got cluster.Observation, heldReceipt string, verify func(context.Context, cluster.Observation) bool) error {
	if receipt := ownershipReceipt(&got.Tags); receipt != heldReceipt {
		return errors.New("the cluster now carries another create receipt")
	}
	if verify != nil && !verify(ctx, got) {
		return errors.New("the cluster no longer matches the failed claim")
	}
	if !clusterReceiptCanRotate(stateString(got.State)) {
		return errors.New("the cluster has not yet settled")
	}
	return nil
}

func planNewClusterReceipt(ctx context.Context, config tfsdk.Config, resp *resource.ModifyPlanResponse, pending bool) {
	token := configuredCreateToken(ctx, config, &resp.Diagnostics)
	if token.IsNull() && !pending && !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("create_receipt_digest"), types.StringNull())...)
	}
}

func planClusterReceipt(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, pending bool) {
	at := path.Root("create_receipt_digest")
	if replacing, _ := plannedReplacements(ctx, req, resp); len(replacing) != 0 {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, types.StringUnknown())...)
		return
	}
	if pending {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tokenDigestAttribute), types.StringUnknown())...)
		if clusterReceiptCanRotate(priorState(ctx, req.State)) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
		}
		return
	}
	var digest types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &digest)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, digest)...)
	}
}

func clusterReceiptCanRotate(state string) bool {
	return state == string(k0rdent.ClusterStateActive) || state == failedState
}

func (u *clusterUpdate) finishReceiptRotation(ctx context.Context, model *clusterModel, ds *diag.Diagnostics) {
	rotation, pending := clusterReceiptRotationKey.get(ctx, u.resp.Private)
	if !pending || !clusterReceiptCanRotate(model.State.ValueString()) {
		return
	}
	ctx, cancel := withTimeout(ctx, u.plan.Timeouts.Update, u.r.meta.Wait.Timeout, ds)
	defer cancel()
	if ds.HasError() {
		return
	}
	held, _ := ownershipReceiptKey.get(ctx, u.resp.Private)
	ctx = withHandoff(ctx, u.r.meta, derivedIDScope{u.h.target, clusterResourceSuffix}, u.h.id)
	u.h.rotateClusterReceipt(ctx, held, rotation, nil, ds)
	if ds.HasError() {
		return
	}
	recordOwnershipReceipt(ctx, u.resp.Private, rotation.Receipt, ds)
	ds.Append(tagsKey.set(ctx, u.resp.Private, tagProof{rotation.TagDigest, receiptDigest(rotation.Receipt)})...)
	if !ds.HasError() {
		ds.Append(clusterReceiptRotationKey.clear(ctx, u.resp.Private)...)
		// A legacy adoption can project reserved tags as an empty user
		// map. Removing zero user tags needs no second metadata PATCH.
		if u.plan.Tags.IsNull() && len(model.metadata().sent().Elements()) == 0 {
			model.Tags = u.plan.Tags
		}
		model.ownershipReceipt = rotation.Receipt
		model.CreateReceiptDigest = types.StringValue(receiptDigest(rotation.Receipt))
		ds.Append(u.resp.State.SetAttribute(ctx, path.Root("create_receipt_digest"), model.CreateReceiptDigest)...)
	}
}

func noteTransfer(ctx context.Context) {
	if sent, ok := ctx.Value(transferKey{}).(*bool); ok && sent != nil {
		*sent = true
	}
}
