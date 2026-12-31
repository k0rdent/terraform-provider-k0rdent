package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// letGo handles the delete phase of an `adopt_only` replacement without
// deleting the cluster. If the same cluster still exists, it passes the row to
// the next create. planned is the import ID that create looks up.
func (r *clusterResource) letGo(ctx context.Context, h heldCluster, planned string, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	diags := &resp.Diagnostics
	// If deletion fails, Terraform retains the row and its private data.
	// Preserve the UID so the next delete can target the cluster.
	diags.Append(adoptOnlyPlanKey.clear(ctx, resp.Private)...)
	diags.Append(recordUID(ctx, resp.Private, h.uid)...)
	importID := scopedImportID(h.target)(h.id)
	if planned != importID {
		diags.AddError(adoptOnlyCannotReplace, redactDiagnosticText(fmt.Sprintf(
			"This state holds cluster %q, and the plan replaces it by another one. With `adopt_only = true` nothing is created or deleted, so the row stays as it is. "+
				"Put `id`, `region` and `project` back to the values of that cluster. To replace it on purpose, set `adopt_only = false`.", importID)))
		return
	}
	a := h.get(ctx)
	switch a.kind {
	case clusterGone, clusterAnother:
	case clusterSame:
		r.meta.adoptions.release(importID, releasedRow{uid: h.uid, raw: req.State.Raw})
		diags.AddWarning(fmt.Sprintf("Cluster %q was not deleted", h.id), redactDiagnosticText(fmt.Sprintf(
			"Its row is tainted, and with `adopt_only` this apply only clears the taint. If the apply stops before it saves the new row, "+
				"take the cluster over with this line in the resource, and apply again:\n\n%s", adoptLine(h.uid))))
	case clusterUnbound:
		diags.AddError(fmt.Sprintf("The row of cluster %q has no UID", h.id),
			"Nothing shows that the platform's cluster is the one this row was for, so the row stays and nothing was sent. "+
				"Run "+shellCommands("terraform untaint '<address>'")+", and then `terraform apply -refresh-only`.")
	case clusterNoUID:
		addClusterIdentityError(ctx, diags)
	default:
		addAPIError(diags, opReadCluster, a.response, a.raw, a.transport)
	}
}

// refuseAdoptOnlyReplacement rejects updates that require a different cluster.
// See planAdoptOnlyReplacement.
func refuseAdoptOnlyReplacement(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) bool {
	if !isAdoptOnly(ctx, req.Config) {
		return false
	}
	planned := resource.ModifyPlanResponse{Plan: req.Plan}
	replacing, known := adoptOnlyReplacements(ctx, resource.ModifyPlanRequest{
		Config: req.Config, Plan: req.Plan, State: req.State, Private: req.Private,
	}, &planned)
	resp.Diagnostics.Append(planned.Diagnostics...)
	// The plan compares these two itself, so no plan modifier knows them.
	for _, name := range []string{nameRegion, nameProject} {
		var was, now types.String
		at := path.Root(name)
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &was)...)
		resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, at, &now)...)
		if !was.IsNull() && !was.Equal(now) {
			replacing = append(replacing, plannedReplacement{path: at, from: was, to: now})
		}
	}
	if !known {
		resp.Diagnostics.AddError(adoptOnlyCannotReplace, "The provider could not tell whether this change needs another cluster. Nothing was sent, and the row stays.")
	}
	for _, change := range replacing {
		resp.Diagnostics.AddAttributeError(change.path, adoptOnlyCannotReplace, change.underAdoptOnly(ctx, req.State, "Nothing was sent, and the row stays."))
	}
	return resp.Diagnostics.HasError()
}

// refuseStrandedDelete protects the original cluster during
// create_before_destroy. The create can't inspect the tainted row, and the
// delete can't inspect the create. If the create may have looked for a
// different cluster, the provider refuses the delete.
func (r *clusterResource) refuseStrandedDelete(ctx context.Context, h heldCluster, req resource.DeleteRequest, resp *resource.DeleteResponse) bool {
	planned, _ := deletePlannedKey.get(ctx, req.Private)
	if !r.meta.adoptions.strands(planned, scopedImportID(h.target)(h.id)) {
		return false
	}
	resp.Diagnostics.Append(strandedKey.set(ctx, resp.Private, h.uid)...)
	resp.Diagnostics.AddError(fmt.Sprintf("Cluster %q was not deleted", h.id), redactDiagnosticText(fmt.Sprintf(
		"Nothing was sent, and the row stays in state. This apply also looked for another cluster, which may replace this one, and with `adopt_only = true` nothing is created or deleted.\n\n"+
			"The next apply deletes cluster %q with the UID %s, unless it looks for another cluster again. If you want that, apply again. "+
			"If it ends in this error too, it found no other cluster to record. Set `adopt_only = false` to create that one and delete this one.\n\n"+
			"To keep the cluster, don't apply again yet. %s\n\n"+strandedGuide, h.id, h.uid, strandedSteps(h.uid))))
	return true
}

// strandedKey holds the UID of a cluster that refuseStrandedDelete kept. Its row
// is only planned for deletion after that.
var strandedKey = privateKey[string]{"stranded", "the refused delete"}

const strandedGuide = "See the section \"Limits of adopt_only\" of the guide \"Known limitations\"."

// strandedSteps removes both rows, because `adopt_only` refuses to go back from
// the row it just recorded, and a plan still deletes the old one.
func strandedSteps(uid string) string {
	return "Run " + shellCommands("terraform state rm '<address>'") + ", " + addressHint(ResourceName(clusterResourceSuffix)) + ". That changes no cluster. " +
		"Then restore this cluster's `id`, `region`, and `project`, add this line, and apply:\n\n" + adoptLine(uid)
}

// warnOnStranded only warns, because a refusal would also stop
// `terraform destroy`.
func warnOnStranded(ctx context.Context, req resource.ModifyPlanRequest, diags *diag.Diagnostics) {
	uid, stranded := strandedKey.get(ctx, req.Private)
	if !stranded || !req.Plan.Raw.IsNull() {
		return
	}
	var id types.String
	diags.Append(req.State.GetAttribute(ctx, path.Root("id"), &id)...)
	diags.AddWarning(fmt.Sprintf("This plan deletes cluster %q, which an earlier apply kept", id.ValueString()), redactDiagnosticText(fmt.Sprintf(
		"Its UID is %s. Applying this plan deletes it, also with `adopt_only = true`, unless the apply looks for another cluster again.\n\n"+
			"To keep the cluster, don't apply this plan. %s\n\n"+strandedGuide, uid, strandedSteps(uid))))
}

// refuseUnprovenDelete protects the cluster in a tainted row during
// create_before_destroy. The preceding create found the cluster but couldn't
// verify ownership, so the new row can't establish that both rows refer
// to the same cluster.
func (r *clusterResource) refuseUnprovenDelete(h heldCluster, resp *resource.DeleteResponse) bool {
	if !r.meta.adoptions.leftUnproven(h.uid) {
		return false
	}
	resp.Diagnostics.AddError(fmt.Sprintf("Cluster %q was not deleted", h.id), redactDiagnosticText(fmt.Sprintf(
		"The resource has `create_before_destroy` and `adopt_only`, and its row is tainted. The new row was made first, and nothing showed it that the cluster is this configuration's. "+
			"This state still has the old row too. Take the cluster over with this line in the resource, and apply again:\n\n%s", adoptLine(h.uid))))
	return true
}

// adoption is a create with `adopt_only`.
type adoption struct {
	r    *clusterResource
	h    heldCluster
	req  resource.CreateRequest
	resp *resource.CreateResponse
}

// adopt reads the cluster and records it if ownership matches. If there's no
// match, it records an empty row. It sends no writes.
func (r *clusterResource) adopt(ctx context.Context, target clusterTarget, plan clusterModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	c := adoption{r: r, h: heldCluster{client: r.meta.Client, target: target, id: plan.ID.ValueString()}, req: req, resp: resp}
	row, replaces := r.meta.adoptions.takeBack(scopedImportID(target)(c.h.id))
	if !replaces {
		r.meta.adoptions.lookFor(scopedImportID(target)(c.h.id))
	}
	key := clusterCreateKey(ctx, req.Config, plan, &resp.Diagnostics)
	key.adoptOnly = true
	if !resp.Diagnostics.HasError() {
		c.record(ctx, key, row.uid)
	}
	if !resp.Diagnostics.HasError() {
		return
	}
	// Terraform taints any row returned with a create error. Return the
	// previously tainted row if one exists. Otherwise return no row.
	resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
	r.meta.endTakeover(ctx, resp)
	if replaces {
		resp.State.Raw = row.raw
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, row.uid)...)
	}
}

// record reads the cluster and records the identity it can verify. If the
// preceding delete released a cluster, released holds the UID from the row
// being replaced.
func (c adoption) record(ctx context.Context, key createKey, released string) {
	diags := &c.resp.Diagnostics
	a := c.h.get(ctx)
	switch {
	case a.kind == clusterUnreadable:
		addAPIError(diags, opReadCluster, a.response, a.raw, a.transport)
		return
	case a.kind == clusterGone:
		diags.AddWarning(fmt.Sprintf("There is no cluster %q", c.h.id), "With `adopt_only`, nothing was created. This state holds an empty row, which the next refresh drops.")
	case a.uid == "":
		addClusterIdentityError(ctx, diags)
		return
	case a.uid == released, key.proves(c.h.id, a.lookup()) != "":
		c.recordCluster(ctx, a, key.adoptUID == a.uid && !key.durableToken)
		return
	default:
		c.r.meta.adoptions.leaveUnproven(a.uid)
		_, cannot := key.provenance(nameCluster, c.h.id, a.lookup())
		diags.AddWarning(fmt.Sprintf("Nothing shows that cluster %q is this configuration's", c.h.id), redactDiagnosticText(fmt.Sprintf(
			"It exists, and %s. Nothing was sent to it, and this state holds an empty row, which the next refresh drops.\n\n%s", cannot, notOursAdvice(nameCluster, key, a.lookup()))))
	}
	c.recordPlanned(ctx)
}

// recordPlanned copies the plan into state, replaces unknown values with null,
// and sets the cluster's scope.
func (c adoption) recordPlanned(ctx context.Context) {
	diags := &c.resp.Diagnostics
	diags.Append(recordPlan(c.req.Plan, &c.resp.State)...)
	if !diags.HasError() {
		setCreatedScope(ctx, c.h.target, &c.resp.State, diags)
	}
}

// recordCluster records the cluster as a refresh does. The settings that the
// configuration has stay as planned, so the next plan shows what differs.
func (c adoption) recordCluster(ctx context.Context, a clusterAnswer, uidTakeoverWithoutToken bool) {
	resp, h := c.resp, c.h
	h.uid = a.uid
	if !c.r.meta.takeovers.take(ctx, a.uid, resp.Private, &resp.Diagnostics) {
		addDeletedElsewhere(nameCluster, h.id, &resp.Diagnostics)
		return
	}
	c.recordPlanned(ctx)
	prior := decodeModel[clusterModel](ctx, resp.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	prior.OwnedCreateTokenDigest = ownershipDigestValue{types.StringValue(tokenDigest(createTokenOf(&a.cluster.Tags)))}
	req := resource.ReadRequest{State: resp.State, Private: resp.Private, ProviderMeta: c.req.ProviderMeta}
	read := resource.ReadResponse{State: resp.State, Private: resp.Private}
	clusterRefresh{r: c.r, h: h, prior: prior, req: req, resp: &read, uidTakeoverWithoutToken: uidTakeoverWithoutToken}.record(ctx, a)
	resp.State = read.State
	resp.Diagnostics.Append(read.Diagnostics...)
	state := stateString(a.cluster.State)
	if state == creatingState {
		// The next plain apply waits for it.
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
	}
	resp.Diagnostics.AddWarning(fmt.Sprintf("Recorded cluster %q", h.id), redactDiagnosticText(fmt.Sprintf(
		"With `adopt_only`, nothing was sent. The platform reports the cluster as `%s`, with the UID %s.", state, a.uid)))
	if state == failedState {
		resp.Diagnostics.AddWarning("The adopted cluster is failed", "No create request was sent. Check the failed operation before using this cluster.")
	}
}
