package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

type projectRow struct {
	id, state, uid   string
	owned            bool
	owner, ownerKind string
}

type projectCollection struct {
	kind string
	list func(context.Context, *Meta, clusterTarget, *diag.Diagnostics) ([]projectRow, bool)
}

func collection[T any](kind string, list func(context.Context, *Meta, clusterTarget, *diag.Diagnostics) ([]T, bool), row func(T) projectRow) projectCollection {
	return projectCollection{kind: kind, list: func(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]projectRow, bool) {
		rows, ok := list(ctx, meta, target, diags)
		out := make([]projectRow, 0, len(rows))
		for _, r := range rows {
			out = append(out, row(r))
		}
		return out, ok
	}}
}

var projectCollections = []projectCollection{
	collection(nameCluster, listClusters, func(c cluster.Observation) projectRow {
		return projectRow{id: c.Id, state: stateString(c.State), uid: uidOf(c.Uid)}
	}),
	collection("instance group", listInstanceGroups, func(g instancegroup.Group) projectRow {
		return projectRow{id: g.Id, state: stateString(g.State), uid: uidOf(g.Uid)}
	}),
	collection("VPC", listVPCs, func(v k0rdent.VPC) projectRow {
		// The contract: "there is no tenant create/PATCH/DELETE for a VPC".
		return projectRow{id: v.Id, state: stateString(v.State), uid: uidOf(v.Uid), owned: true,
			owner: uidOf(v.OwnerId), ownerKind: strings.ReplaceAll(stateString(v.OwnerKind), "_", " ")}
	}),
	collection(nameNetwork, listNetworks, func(v catalogNetwork) projectRow {
		if v.Err != nil {
			return projectRow{id: "(unreadable)"}
		}
		owner := deref(v.ClusterID)
		return projectRow{id: v.ID, state: v.State, uid: uidOf(v.UID), owned: owner != "", owner: owner, ownerKind: nameCluster}
	}),
	collection("security group", func(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]securitygroup.Group, bool) {
		return listSecurityGroups(ctx, meta, target, k0rdent.ListSecurityGroupsParams{}, diags)
	}, func(g securitygroup.Group) projectRow {
		kind := stateString(g.OwnerKind)
		return projectRow{id: g.Id, state: stateString(g.State), owned: kind != "",
			owner: uidOf(g.OwnerId), ownerKind: strings.ToUpper(kind)}
	}),
	collection("file store", listFileStores, func(f filestore.FileStore) projectRow {
		return projectRow{id: f.Id, state: stateString(f.State)}
	}),
}

type projectHoldings struct {
	held, unread     []string
	leftover         []projectLeftover
	regionMismatches []string
}

func regionMismatchDetail(diags diag.Diagnostics) string {
	for _, d := range diags.Errors() {
		for _, line := range strings.Split(d.Detail(), "\n") {
			if line == "Reason: "+regionMismatch {
				return d.Detail()
			}
			reasons, ok := strings.CutPrefix(line, "Detail reasons: ")
			if ok && slices.Contains(strings.Split(reasons, ", "), regionMismatch) {
				return d.Detail()
			}
		}
	}
	return ""
}

type projectListed struct {
	kind string
	projectRow
}

type projectCollectionInventory struct {
	rows           []projectListed
	owners         map[string]bool
	unread         []string
	readable       bool
	regionMismatch string
}

type projectLeftover struct {
	kind, id, line string
}

func projectListWhy(diags diag.Diagnostics) string {
	if errs := diags.Errors(); len(errs) > 0 {
		if strings.Contains(errs[0].Summary(), "could not be verified") {
			return "the list changed while it was read"
		}
		return errs[0].Summary()
	}
	if diags.WarningsCount() > 0 {
		return "the list changed while it was read"
	}
	return "listing them failed"
}

func listProjectCollection(ctx context.Context, meta *Meta, target clusterTarget, c projectCollection) projectCollectionInventory {
	out := projectCollectionInventory{owners: map[string]bool{}, readable: true}
	var d diag.Diagnostics
	rows, ok := c.list(ctx, meta, target, &d)
	if !ok || d.HasError() || d.WarningsCount() > 0 {
		out.readable = false
		out.unread = []string{fmt.Sprintf("%ss: %s", c.kind, projectListWhy(d))}
		out.regionMismatch = regionMismatchDetail(d)
		return out
	}
	for _, r := range rows {
		// The contract's clusterId carries the cluster's uid, and the fake's carries its id.
		contractClusterID, fakeClusterID := r.uid, r.id
		out.owners[fakeClusterID], out.owners[contractClusterID] = true, true
		out.rows = append(out.rows, projectListed{c.kind, r})
		if c.kind != "VPC" {
			continue
		}
		var pd diag.Diagnostics
		peerings, ok := listProjectPeerings(ctx, meta, target, r.id, &pd)
		if !ok {
			out.unread = append(out.unread, fmt.Sprintf("VPC peerings for %s: %s", r.id, projectListWhy(pd)))
			continue
		}
		for _, p := range peerings {
			row := projectRow{id: deref(p.Id), state: stateString(p.State), uid: uidOf(p.Uid)}
			out.rows = append(out.rows, projectListed{"VPC peering", row})
		}
	}
	return out
}

func listProjectPeerings(ctx context.Context, meta *Meta, target clusterTarget, vpc string, diags *diag.Diagnostics) ([]k0rdent.VPCPeering, bool) {
	rows, err := readVPCPeerings(ctx, meta, target, vpc)
	if err == nil {
		return rows, true
	}
	if peeringParentMissing(err) {
		_, response, body, readErr := vpcReader(meta, target, vpc)(ctx)
		if readErr == nil && isNotFound(response, body) {
			return nil, true
		}
	}
	addPeeringListError(diags, target, vpc, err)
	return nil, false
}

func projectHolds(ctx context.Context, meta *Meta, region, project string) projectHoldings {
	var h projectHoldings
	if region == "" {
		h.unread = []string{"the project has no region to list in"}
		return h
	}
	target := clusterTarget{region: region, project: project}
	var all []projectListed
	owners, unread := map[string]bool{}, map[string]bool{}
	for _, c := range projectCollections {
		inventory := listProjectCollection(ctx, meta, target, c)
		h.unread = append(h.unread, inventory.unread...)
		if inventory.regionMismatch != "" {
			h.regionMismatches = append(h.regionMismatches, fmt.Sprintf("%ss in region %s:\n%s", c.kind, region, inventory.regionMismatch))
		}
		if !inventory.readable {
			unread[c.kind] = true
			continue
		}
		maps.Copy(owners, inventory.owners)
		all = append(all, inventory.rows...)
	}
	delete(owners, "")
	for _, r := range all {
		line := fmt.Sprintf("%s `%s`", r.kind, r.id)
		switch {
		case r.state == stateDeleting, r.owned && (owners[r.owner] || unread[r.ownerKind]):
		case r.owned && r.ownerKind != "":
			h.leftover = append(h.leftover, projectLeftover{r.kind, r.id, line + ", made for a " + r.ownerKind})
		case r.owned:
			h.leftover = append(h.leftover, projectLeftover{r.kind, r.id, line})
		default:
			h.held = append(h.held, line)
		}
	}
	return h
}

func projectKeeps(id string) string {
	return fmt.Sprintf("Deleting a project doesn't delete what it holds. The platform keeps it under "+
		"the id %q, a project created again with that id gets those objects back, and they still "+
		"count against the organization's quota until they're deleted themselves.", id)
}

func projectDeleteRegions(ctx context.Context, meta *Meta, region string) ([]string, []string) {
	if region != "" {
		return []string{region}, nil
	}
	rows, err := meta.regions(ctx)
	if err != nil {
		return nil, []string{fmt.Sprintf("regions: %v", err)}
	}
	regions := rows.ProjectRegionIDs()
	if len(regions) == 0 {
		return regions, []string{"regions: none of the listed regions can hold projects"}
	}
	return regions, nil
}

func checkProjectDelete(ctx context.Context, meta *Meta, region, id string, diags *diag.Diagnostics) error {
	regions, unread := projectDeleteRegions(ctx, meta, region)
	h := projectHoldings{unread: unread}
	for _, region := range regions {
		found := projectHolds(ctx, meta, region, id)
		if meta.DeleteNonemptyProjects || len(found.held)+len(found.unread) == 0 {
			found.leftover = awaitLeftovers(ctx, meta, clusterTarget{region: region, project: id}, found.leftover)
		}
		h.held = append(h.held, found.held...)
		h.unread = append(h.unread, found.unread...)
		h.leftover = append(h.leftover, found.leftover...)
		h.regionMismatches = append(h.regionMismatches, found.regionMismatches...)
	}
	warnPlatformLeftovers(id, h.leftover, diags)
	if meta.DeleteNonemptyProjects {
		warnProjectLeaves(id, h.held, h.unread, diags)
		return nil
	}
	if region == "" && len(h.regionMismatches) > 0 {
		diags.AddError(fmt.Sprintf("Project %q has a region missing from state, so it wasn't deleted", id),
			redactDiagnosticText(fmt.Sprintf("The platform refused a holdings list because the project is in another region:\n\n%s\n\n"+
				"Run `terraform apply -refresh-only` to record the project's region in state, then run the destroy again.",
				strings.Join(h.regionMismatches, "\n\n"))))
		return errDeleteRefused
	}
	if len(h.held) == 0 && len(h.unread) == 0 {
		return nil
	}
	if len(h.held) == 0 && ctx.Err() != nil {
		return ctx.Err()
	}
	skip := fmt.Sprintf("set `%s = true` in the provider block, or %s=true in the environment, and "+
		"run the destroy again", deleteNonemptyAttribute, EnvVar(envDeleteNonempty))
	if len(h.held) > 0 {
		diags.AddError(fmt.Sprintf("Project %q still holds objects, so it wasn't deleted", id),
			redactDiagnosticText(fmt.Sprintf("Project %q still holds these:\n\n  %s\n\n"+
				"Terraform deletes what a configuration manages before the project only when resource references or `depends_on` create that graph edge. "+
				"Missing graph dependencies can also leave objects for "+
				"this refusal to name. Otherwise, they were most likely made outside this configuration: in "+
				"another workspace, the console or the CLI.\n\n%s\n\n"+
				"To go on, do one of these:\n\n"+
				"  - Delete each of them, in the console or the CLI, or import it into a configuration and "+
				"destroy it there. Then run the destroy again.\n"+
				"  - To delete the project anyway and leave them under its id, %s.",
				id, strings.Join(h.held, "\n  "), projectKeeps(id), skip)))
	}
	if len(h.unread) > 0 {
		diags.AddError(fmt.Sprintf("Couldn't check what project %q still holds, so it wasn't deleted", id),
			redactDiagnosticText(fmt.Sprintf("These lists couldn't be read:\n\n  %s\n\n"+
				"A project is only deleted once the check shows it holds nothing. %s\n\n"+
				"Run the destroy again once the lists can be read. To delete the project anyway when this "+
				"check fails, %s.", strings.Join(h.unread, "\n  "), projectKeeps(id), skip)))
	}
	return errDeleteRefused
}

func warnProjectLeaves(id string, held, unread []string, diags *diag.Diagnostics) {
	keeps := projectKeeps(id)
	removal := fmt.Sprintf("To remove them, create a project with the id %q again and delete each one "+
		"in it: import it into a configuration and destroy it, or delete it in the console or the CLI.", id)
	if len(held) > 0 {
		diags.AddWarning(fmt.Sprintf("Project %q still holds objects this destroy doesn't remove", id),
			redactDiagnosticText(fmt.Sprintf("Project %q still holds these, and nothing in this destroy removes "+
				"them, so most likely they were made outside this configuration: in another workspace, "+
				"the console or the CLI.\n\n  %s\n\n%s\n\n%s",
				id, strings.Join(held, "\n  "), keeps, removal)))
	}
	if len(unread) > 0 {
		diags.AddWarning(fmt.Sprintf("Couldn't check what project %q still holds", id),
			redactDiagnosticText(fmt.Sprintf("The destroy carries on, but these lists couldn't be read:\n\n  %s\n\n%s "+
				"Check the project's networks, VPCs, security groups and file stores before you create "+
				"a project with this id again.", strings.Join(unread, "\n  "), keeps)))
	}
}

func warnPlatformLeftovers(id string, leftover []projectLeftover, diags *diag.Diagnostics) {
	if len(leftover) == 0 {
		return
	}
	lines := make([]string, 0, len(leftover))
	for _, l := range leftover {
		lines = append(lines, l.line)
	}
	diags.AddWarning(fmt.Sprintf("Project %q still holds objects the platform made", id),
		redactDiagnosticText(fmt.Sprintf("The platform made these for a cluster, instance group or VPC that "+
			"it no longer lists:\n\n  %s\n\nThe tenant API can't delete or import them, and deleting the "+
			"project doesn't remove them. If the platform doesn't remove them itself, they stay under the "+
			"project id %q, a project created again with that id lists them, and only the platform's "+
			"operator can remove them.", strings.Join(lines, "\n  "), id)))
}

func awaitLeftovers(ctx context.Context, meta *Meta, target clusterTarget, left []projectLeftover) []projectLeftover {
	window := meta.Wait.LeftoverWindow
	if deadline, ok := ctx.Deadline(); ok {
		// Half at most, so the project's DELETE and its wait keep the rest.
		window = min(window, time.Until(deadline)/2)
	}
	if len(left) == 0 || window <= 0 {
		return left
	}
	interval := meta.Wait.Interval
	if interval <= 0 {
		interval = DefaultPollInterval
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	tflog.Info(ctx, "waiting for the platform to remove its own objects before the project's delete",
		map[string]any{"objects": len(left), "up_to": window.String()})
	next := time.NewTimer(interval)
	defer next.Stop()
	for len(left) > 0 {
		select {
		case <-ctx.Done():
			return left
		case <-next.C:
		}
		left = stillLeft(ctx, meta, target, left)
		next.Reset(interval)
	}
	return left
}

func stillLeft(ctx context.Context, meta *Meta, target clusterTarget, left []projectLeftover) []projectLeftover {
	live := map[string]map[string]bool{}
	for _, c := range projectCollections {
		if !slices.ContainsFunc(left, func(l projectLeftover) bool { return l.kind == c.kind }) {
			continue
		}
		var d diag.Diagnostics
		rows, ok := c.list(ctx, meta, target, &d)
		if !ok || d.HasError() || d.WarningsCount() > 0 {
			continue
		}
		live[c.kind] = map[string]bool{}
		for _, r := range rows {
			live[c.kind][r.id] = r.state != stateDeleting
		}
	}
	return slices.DeleteFunc(left, func(l projectLeftover) bool {
		ids, listed := live[l.kind]
		return listed && !ids[l.id]
	})
}

func warnProjectInherits(ctx context.Context, meta *Meta, region, id, org string, diags *diag.Diagnostics) {
	h := projectHolds(ctx, meta, region, id)
	warnPlatformLeftovers(id, h.leftover, diags)
	held := h.held
	if len(held) == 0 {
		return
	}
	diags.AddWarning(fmt.Sprintf("The new project %q already holds objects", id),
		redactDiagnosticText(fmt.Sprintf("Project %q in organization %q holds these as soon as it's made:\n\n  %s\n\n"+
			"They belong to an earlier project with the same id. Deleting a project keeps what it holds "+
			"under its id, and a project created again with that id gets it back. They still count "+
			"against the organization's quota. Import the ones you want to manage, or delete them, and "+
			"a create here with one of their ids fails until you do.", id, org, strings.Join(held, "\n  "))))
}
