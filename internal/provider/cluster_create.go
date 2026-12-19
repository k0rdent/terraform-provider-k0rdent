package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func clusterCreateKey(ctx context.Context, config tfsdk.Config, plan clusterModel, diags *diag.Diagnostics) createKey {
	key, ok := checkedCreateKey(plan.ID, true, nameCluster, diags)
	if !ok {
		return key
	}
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return key
	}
	if !configuredToken.IsNull() {
		key.token = configuredToken.ValueString()
		key.durableToken = true
	}
	if plan.AdoptOnly.ValueBool() && !key.durableToken {
		diags.AddAttributeError(path.Root("create_token"), "Adopt-only requires a create token",
			"Set a non-empty `create_token` to prove which interrupted create this configuration owns. No lookup or create was sent.")
	}
	return key
}

func clusterCreateBody(ctx context.Context, config tfsdk.Config, plan clusterModel, key *createKey, diags *diag.Diagnostics) k0rdent.ClusterCreateRequest {
	body := k0rdent.ClusterCreateRequest{
		Id:          &key.id,
		ClusterType: clusterTypeCreateRef(plan.ClusterType.ValueString()),
	}
	md, fieldsDiags := plan.metadata().create(ctx)
	diags.Append(fieldsDiags...)
	body.DisplayName, body.Description, body.Tags = md.DisplayName, md.Description, md.Tags

	pools, fieldsDiags := clusterPoolsFromModel(ctx, plan.NodePool)
	diags.Append(fieldsDiags...)
	if diags.HasError() {
		return body
	}
	overrides := make([]k0rdent.ClusterNodePoolCreateRequest, 0, len(pools))
	for _, id := range sortedKeys(pools) {
		count := pools[id]
		overrides = append(overrides, k0rdent.ClusterNodePoolCreateRequest{Id: id, NodeCount: &count})
	}
	metadata, fieldsDiags := configuredPoolMetadata(ctx, config)
	diags.Append(fieldsDiags...)
	createPoolMetadata(overrides, metadata)
	if len(overrides) > 0 {
		body.NodePools = &overrides
	}
	groups, fieldsDiags := optionalStringList(ctx, plan.SecurityGroups)
	diags.Append(fieldsDiags...)
	if diags.HasError() {
		return body
	}
	if groups != nil && len(*groups) > 0 {
		body.SecurityGroups = groups
	}
	body.Storage = storageRequest(plan.StorageCeilingGiB)
	writeOnly, _, fieldsDiags := configuredWriteOnlyKeys(ctx, config)
	diags.Append(fieldsDiags...)
	body.SshAccess, fieldsDiags = sshAccessRequest(ctx, plan.SSHAccess, writeOnly)
	diags.Append(fieldsDiags...)
	if diags.HasError() {
		return body
	}
	body.Tags = key.tagged(body.Tags)
	return body
}

func (r *clusterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	scopedOps[clusterModel, k0rdent.Cluster]{meta: r.meta, states: clusterStates}.runCreate(ctx, req, resp, r.createScoped)
}

func (r *clusterResource) createScoped(ctx context.Context, target clusterTarget, plan clusterModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	key := clusterCreateKey(ctx, req.Config, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body := clusterCreateBody(ctx, req.Config, plan, &key, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	settle, ok := reserveExplicitCreate(ctx, scopedCreateTarget{meta: r.meta, target: target, resourceType: clusterResourceSuffix}, key, resp)
	if !ok {
		return
	}
	defer settle()

	observed := clusterCreateObservation{sshAccess: body.SshAccess, token: key.token, poolMetadata: createdPoolMetadata(body)}
	if key.durableToken {
		observed.durableToken = key.durableToken
		if !plan.AdoptOnly.ValueBool() {
			receipt, err := randomHex(16)
			if err != nil {
				resp.Diagnostics.AddError("Could not generate a create receipt", err.Error())
				return
			}
			observed.receipt = receipt
			body.Tags = withOwnershipReceipt(body.Tags, receipt)
		}
	}
	timeoutID := timeoutMetadataID("clusterId")
	create := clusterStates.newCreate(operationCreateCluster, key, scopedImportID(target))
	create.send = func(ctx context.Context) createAnswer {
		result, err := managedWrite(ctx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
			return r.meta.clusterScope().Client.CreateCluster(ctx, target.region, target.project, body)
		})
		return observed.recordCreateAnswer(key.id, result, err)
	}
	create.lookup = clusterCreateLookup(heldCluster{client: r.meta.Client, target: target}, &observed)
	create.timeoutID = timeoutID
	create.retryOn = []string{conflictVersion}
	create.retryWait = r.meta.Wait
	clusterCreate{r: r, model: plan, observed: &observed, resp: resp}.finish(ctx, create, target, req.Plan)
	keepDestroySettings(ctx, plan, &resp.State, &resp.Diagnostics)
	rememberClusterVersionIntent(ctx, req.Plan, resp.Private, (*resource.UpdateResponse)(resp))
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
		sent := map[string][]string{}
		if observed.createdHere {
			sent = fingerprintsOf(sentKeys(body.SshAccess))
		}
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, sent)...)
	}
}
