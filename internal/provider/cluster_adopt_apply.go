package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// letGo ends the delete half of a replacement with `adopt_only`. It sends no
// delete, and leaves the row to the create that follows. planned is the import
// ID of the cluster which that create looks for.
func (r *clusterResource) letGo(ctx context.Context, h heldCluster, planned string, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	diags := &resp.Diagnostics
	// A failed delete keeps the row with this private data. The next one of the
	// row has to be a real one again, and needs the UID.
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
				"Run `terraform untaint <address>`, and then `terraform apply -refresh-only`.")
	case clusterNoUID:
		addClusterIdentityError(ctx, diags)
	default:
		addAPIError(diags, opReadCluster, a.response, a.raw, a.transport)
	}
}

// refuseAdoptOnlyReplacement fails an update to what only another cluster can
// have. See planAdoptOnlyReplacement.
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

// refuseStrandedDelete keeps the cluster of a tainted row that Terraform
// replaces by create_before_destroy, if the create before it looked for another
// one. The create doesn't know the row, and the delete doesn't know the create.
// So this refuses every delete that could be the second half of one.
func (r *clusterResource) refuseStrandedDelete(ctx context.Context, h heldCluster, req resource.DeleteRequest, resp *resource.DeleteResponse) bool {
	planned, _ := deletePlannedKey.get(ctx, req.Private)
	stranded, recorded := r.meta.adoptions.strands(planned, scopedImportID(h.target)(h.id))
	if !stranded {
		return false
	}
	steps := "Put `id`, `region` and `project` back to the values of this cluster, add this line to the resource"
	if recorded {
		// Otherwise `adopt_only` refuses to go back from the row it just recorded.
		steps += ", and run `terraform state rm <address>`. That only removes the resource's rows, and changes no cluster. Then apply"
	} else {
		steps += ", and apply"
	}
	resp.Diagnostics.AddError(fmt.Sprintf("Cluster %q was not deleted", h.id), redactDiagnosticText(fmt.Sprintf(
		"This apply also looked for another cluster with `adopt_only`. This row may be the one that it replaces, and with `adopt_only = true` nothing is created or deleted. "+
			"Nothing was sent, and this state still has the row.\n\n"+
			"The next apply deletes cluster %q with the UID %s, also with `adopt_only = true`, because it can't tell any more why the row is left over. "+
			"To keep the cluster, don't apply again yet. %s:\n\n%s\n\n"+
			"If you want this delete, or it belongs to another resource, apply again.", h.id, h.uid, steps, adoptLine(h.uid))))
	return true
}

// refuseUnprovenDelete keeps the cluster of a tainted row that Terraform
// replaces by create_before_destroy. The create ran first and found the cluster
// without a proof, so nothing tells the new row that it's the same one.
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

// adopt records the configuration's cluster, or an empty row if there is none.
// It sends nothing.
func (r *clusterResource) adopt(ctx context.Context, target clusterTarget, plan clusterModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	c := adoption{r: r, h: heldCluster{client: r.meta.Client, target: target, id: plan.ID.ValueString()}, req: req, resp: resp}
	row, replaces := r.meta.adoptions.takeBack(scopedImportID(target)(c.h.id))
	if !replaces {
		r.meta.adoptions.lookFor(scopedImportID(target)(c.h.id), false)
	}
	key := clusterCreateKey(ctx, req.Config, plan, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		c.record(ctx, key, row.uid)
	}
	if !resp.Diagnostics.HasError() {
		if recorded := heldUID(ctx, resp.Private) != ""; recorded && !replaces {
			r.meta.adoptions.lookFor(scopedImportID(target)(c.h.id), true)
		}
		return
	}
	// Terraform taints what a failed create returns. So it gets the row back
	// that it had tainted before, or none.
	resp.State.Raw = tftypes.NewValue(resp.State.Raw.Type(), nil)
	r.meta.endTakeover(ctx, resp)
	if replaces {
		resp.State.Raw = row.raw
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, row.uid)...)
	}
}

// record reads the cluster and records what it proves. released is the UID of
// the row that this create replaces, if its delete let a cluster go.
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
		c.recordCluster(ctx, a)
		return
	default:
		c.r.meta.adoptions.leaveUnproven(a.uid)
		_, cannot := key.provenance(nameCluster, c.h.id, a.lookup())
		diags.AddWarning(fmt.Sprintf("Nothing shows that cluster %q is this configuration's", c.h.id), redactDiagnosticText(fmt.Sprintf(
			"It exists, and %s. Nothing was sent to it, and this state holds an empty row, which the next refresh drops.\n\n%s", cannot, notOursAdvice(nameCluster, key, a.lookup()))))
	}
	c.recordPlanned(ctx)
}

// recordPlanned records the plan, with null for what only a cluster has.
func (c adoption) recordPlanned(ctx context.Context) {
	diags := &c.resp.Diagnostics
	diags.Append(recordPlan(c.req.Plan, &c.resp.State)...)
	if !diags.HasError() {
		setCreatedScope(ctx, c.h.target, &c.resp.State, diags)
	}
}

// recordCluster records the cluster as a refresh does. The settings that the
// configuration has stay as planned, so the next plan shows what differs.
func (c adoption) recordCluster(ctx context.Context, a clusterAnswer) {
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
	req := resource.ReadRequest{State: resp.State, Private: resp.Private, ProviderMeta: c.req.ProviderMeta}
	read := resource.ReadResponse{State: resp.State, Private: resp.Private}
	clusterRefresh{r: c.r, h: h, prior: prior, req: req, resp: &read}.record(ctx, a)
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
