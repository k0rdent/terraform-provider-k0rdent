package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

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
	allowed := allowsReplace(ctx, req.Plan, &resp.Diagnostics)
	if !allowed {
		r.meta.doubtful.creates()
	}
	var configuredDigest string
	defer func() {
		if !resp.Diagnostics.HasError() {
			r.meta.doubtful.recordCreate(target, configuredDigest, allowed)
		}
	}()
	if plan.AdoptOnly.ValueBool() {
		r.adopt(ctx, target, plan, req, resp)
		return
	}
	resp.Diagnostics.Append(doubtfulPlanKey.clear(ctx, resp.Private)...) // It arrives with the plan.
	key := clusterCreateKey(ctx, req.Config, plan, &resp.Diagnostics)
	if token := key.configuredToken(); token != "" {
		configuredDigest = tokenDigest(token)
	}
	// The plan of a tainted cluster only warns about these.
	resp.Diagnostics.Append(explained(r.createSetRefusals(ctx, req.Plan, req.Config), "Nothing was sent.")...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := clusterCreateBody(ctx, req.Config, plan, &key, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	unsent := clusterCreateObservation{sshAccess: body.SshAccess, token: key.token, durableToken: key.durableToken,
		tokenConfigured: key.durableToken, poolMetadata: createdPoolMetadata(body)}
	observed := unsent
	reset := func() { observed = unsent }
	timeoutID := timeoutMetadataID("clusterId")
	create := clusterStates.newCreate(operationCreateCluster, key, scopedImportID(target))
	create.send = func(ctx context.Context) createAnswer {
		sendCtx, sends := countSends(ctx)
		result, err := managedWrite(sendCtx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
			return r.meta.clusterScope().Client.CreateCluster(ctx, target.region, target.project, body)
		})
		observed.mayHaveLanded = observed.mayHaveLanded || !neverLanded(*sends, result.Answer.HTTP, withoutAnswer(err))
		return observed.recordCreateAnswer(key.id, result, err)
	}
	create.lookup = clusterCreateLookup(heldCluster{client: r.meta.Client, target: target}, key, &observed)
	create.waitDeleting = func(ctx context.Context, id string) error {
		err := clusterReadStates.awaitNameFree(ctx, r.meta.Wait,
			heldCluster{client: r.meta.Client, target: target, id: id}.reader("wait before create"))
		reset() // Discard observations about the previous cluster.
		return err
	}
	create.timeoutID = timeoutID
	create.freed = newFreedRetry(r.meta, target, true)
	create.retryOn = []string{conflictVersion}
	create.retryWait = r.meta.Wait
	clusterCreate{r: r, model: plan, observed: &observed, resp: resp}.finish(ctx, create, target, req.Plan, reset)
	keepDestroySettings(ctx, plan, &resp.State, &resp.Diagnostics)
	rememberClusterVersionIntent(ctx, req.Plan, resp.Private, (*resource.UpdateResponse)(resp))
	markDoubtfulCreate(ctx, &observed, resp)
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics.Append(recordSSHAccess(ctx, resp.Private)...)
		sent := map[string][]string{}
		if observed.createdHere || observed.mayHaveLanded {
			sent = fingerprintsOf(sentKeys(body.SshAccess))
		}
		resp.Diagnostics.Append(saveFingerprints(ctx, resp.Private, sent)...)
	}
}
