package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// projectRow is one object a project holds: its id, its state and its uid.
// An owned row is one the platform made for an owner, named by the owner's
// uid or id and its kind, and it goes when the owner does.
type projectRow struct {
	id, state, uid   string
	owned            bool
	owner, ownerKind string
}

// projectCollection lists one kind a project holds.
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

// uidString is a uid as text, or "" for none.
func uidString(u *openapi_types.UUID) string {
	if u == nil {
		return ""
	}
	return u.String()
}

// projectCollections are the per-project lists. Subnets are listed per
// network and peerings per VPC, so the network or VPC named stands for them.
// A cluster's own network, every VPC and a VPC's default security group are
// the platform's, go with their owner, and the tenant API won't delete them,
// so they're marked owned and the owner is named instead. The contract's VPC
// schema says the cluster-create or instance-group-create workflow makes
// every VPC and that "there is no tenant create/PATCH/DELETE for a VPC", so a
// VPC is owned whether or not ownerKind is set.
var projectCollections = []projectCollection{
	collection(nameCluster, listClusters, func(c k0rdent.Cluster) projectRow {
		return projectRow{id: c.Id, state: stateString(c.State), uid: uidString(c.Uid)}
	}),
	collection("instance group", listInstanceGroups, func(g k0rdent.InstanceGroup) projectRow {
		return projectRow{id: g.Id, state: stateString(g.State), uid: uidString(g.Uid)}
	}),
	collection("VPC", func(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.VPC, bool) {
		return listVPCs(ctx, meta, target, k0rdent.ListVPCsParams{}, diags)
	}, func(v k0rdent.VPC) projectRow {
		return projectRow{id: v.Id, state: stateString(v.State), uid: uidString(v.Uid), owned: true,
			owner: uidString(v.OwnerId), ownerKind: strings.ReplaceAll(stateString(v.OwnerKind), "_", " ")}
	}),
	collection(nameNetwork, listNetworks, func(n k0rdent.Network) projectRow {
		v, err := networkViewOf(n)
		if err != nil {
			return projectRow{id: "(unreadable)"}
		}
		owner := deref(v.clusterID)
		return projectRow{id: v.id, state: v.state, uid: v.uid, owned: owner != "", owner: owner, ownerKind: nameCluster}
	}),
	collection("security group", func(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.SecurityGroup, bool) {
		return listSecurityGroups(ctx, meta, target, k0rdent.ListSecurityGroupsParams{}, diags)
	}, func(g k0rdent.SecurityGroup) projectRow {
		kind := stateString(g.OwnerKind)
		return projectRow{id: g.Id, state: stateString(g.State), owned: kind != "",
			owner: uidString(g.OwnerId), ownerKind: strings.ToUpper(kind)}
	}),
	collection("file store", listFileStores, func(f k0rdent.FileStore) projectRow {
		return projectRow{id: f.Id, state: stateString(f.State)}
	}),
}

// projectHoldings is what a project holds, as "kind `id`" lines, leaving out
// rows already being deleted. held are the tenant's own objects. leftover are
// the platform's own objects whose owner isn't listed, which the tenant API
// can't delete. The platform's objects whose owner is still listed, in any
// state, go with it and aren't named, nor are those whose owner's list
// failed. unread says which lists failed and why.
type projectHoldings struct {
	held, unread []string
	leftover     []projectLeftover
}

// projectLeftover is one of the platform's objects whose owner isn't listed:
// the kind its list goes by, its id, and the line that names it.
type projectLeftover struct {
	kind, id, line string
}

// projectHolds lists what a project holds in region. A failed list never
// fails the caller. Each list goes through the client's own retries. An owner
// is found by its uid or its id: the contract has a network's clusterId carry
// the cluster's uid, and the fake has it carry the cluster's id.
func projectHolds(ctx context.Context, meta *Meta, region, project string) projectHoldings {
	var h projectHoldings
	if region == "" {
		h.unread = []string{"the project has no region to list in"}
		return h
	}
	target := clusterTarget{region: region, project: project}
	type listed struct {
		kind string
		projectRow
	}
	var all []listed
	owners, unread := map[string]bool{}, map[string]bool{}
	for _, c := range projectCollections {
		var d diag.Diagnostics
		rows, ok := c.list(ctx, meta, target, &d)
		if !ok {
			why := "listing them failed"
			if errs := d.Errors(); len(errs) > 0 {
				why = errs[0].Summary()
			}
			h.unread = append(h.unread, fmt.Sprintf("%ss: %s", c.kind, why))
			unread[c.kind] = true
			continue
		}
		for _, r := range rows {
			owners[r.id], owners[r.uid] = true, true
			all = append(all, listed{c.kind, r})
		}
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

// projectKeeps says what deleting the project would do with what it holds.
func projectKeeps(id string) string {
	return fmt.Sprintf("Deleting a project doesn't delete what it holds. The platform keeps it under "+
		"the id %q, a project created again with that id gets those objects back, and they still "+
		"count against the organization's quota until they're deleted themselves.", id)
}

// A project delete removes nothing the project holds in the regional
// services. The contract's deleteProjectInOrg says its networks, subnets,
// VPCs "and the like" key the project id and "remain addressable under the
// new project", and that "deleting a project does not free quota". On a kind
// stack at v1.3.1-rc.2 a security group left in a deleted project listed again
// under one created with its id. Only clusters hold the delete up.
//
// So a destroy refuses a project that still holds objects, the way azurerm's
// prevent_deletion_if_contains_resources refuses a resource group, and the
// provider block's delete_nonempty_projects lets it go ahead. A provider
// setting rather than a resource attribute, because the provider block is read
// when the destroy runs, while a resource attribute only counts once an apply
// has written it to state.
//
// checkProjectDelete runs before a project's DELETE, and a nil answer means
// send it. A project that still holds objects, or whose lists couldn't all be
// read, isn't deleted unless the provider block's delete_nonempty_projects
// says to, and then what it leaves is named in a warning. Objects the
// platform owns aren't the tenant's to delete, so they never refuse it. When
// the delete would be sent, those whose owner is gone are waited on first
// (awaitLeftovers), and only the ones still there are warned about.
//
// A refusal answers errDeleteRefused, having said why. Lists that failed
// because the destroy's timeout ran out answer the context's error instead,
// so the destroy says what a timeout before the DELETE always says.
func checkProjectDelete(ctx context.Context, meta *Meta, region, id string, diags *diag.Diagnostics) error {
	h := projectHolds(ctx, meta, region, id)
	if meta.DeleteNonemptyProjects || len(h.held)+len(h.unread) == 0 {
		h.leftover = awaitLeftovers(ctx, meta, clusterTarget{region: region, project: id}, h.leftover)
	}
	warnPlatformLeftovers(id, h.leftover, diags)
	if meta.DeleteNonemptyProjects {
		warnProjectLeaves(id, h.held, h.unread, diags)
		return nil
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
		// Local: the ids are the platform's words, so they're escaped.
		diags.AddError(fmt.Sprintf("Project %q still holds objects, so it wasn't deleted", id),
			redactDiagnosticText(fmt.Sprintf("Project %q still holds these:\n\n  %s\n\n"+
				"Terraform deletes what a configuration manages before the project, so most likely they "+
				"were made outside this configuration: in another workspace, the console or the CLI.\n\n%s\n\n"+
				"To go on, do one of these:\n\n"+
				"  - Delete each of them, in the console or the CLI, or import it into a configuration and "+
				"destroy it there. Then run the destroy again.\n"+
				"  - To delete the project anyway and leave them under its id, %s.",
				id, strings.Join(h.held, "\n  "), projectKeeps(id), skip)))
	}
	if len(h.unread) > 0 {
		// Local: the reasons quote the platform, so they're escaped.
		diags.AddError(fmt.Sprintf("Couldn't check what project %q still holds, so it wasn't deleted", id),
			redactDiagnosticText(fmt.Sprintf("These lists couldn't be read:\n\n  %s\n\n"+
				"A project is only deleted once the check shows it holds nothing. %s\n\n"+
				"Run the destroy again once the lists can be read. To skip the check and delete the "+
				"project anyway, %s.", strings.Join(h.unread, "\n  "), projectKeeps(id), skip)))
	}
	return errDeleteRefused
}

// warnProjectLeaves names what a project still holds as it's deleted, which
// the delete keeps under its id, and the lists it couldn't read.
func warnProjectLeaves(id string, held, unread []string, diags *diag.Diagnostics) {
	keeps := projectKeeps(id)
	removal := fmt.Sprintf("To remove them, create a project with the id %q again and delete each one "+
		"in it: import it into a configuration and destroy it, or delete it in the console or the CLI.", id)
	if len(held) > 0 {
		// Local: the ids are the platform's words, so they're escaped.
		diags.AddWarning(fmt.Sprintf("Project %q still holds objects this destroy doesn't remove", id),
			redactDiagnosticText(fmt.Sprintf("Project %q still holds these, and nothing in this destroy removes "+
				"them, so most likely they were made outside this configuration: in another workspace, "+
				"the console or the CLI.\n\n  %s\n\n%s\n\n%s",
				id, strings.Join(held, "\n  "), keeps, removal)))
	}
	if len(unread) > 0 {
		// Local: the reasons quote the platform, so they're escaped.
		diags.AddWarning(fmt.Sprintf("Couldn't check what project %q still holds", id),
			redactDiagnosticText(fmt.Sprintf("The destroy carries on, but these lists couldn't be read:\n\n  %s\n\n%s "+
				"Check the project's networks, VPCs, security groups and file stores before you create "+
				"a project with this id again.", strings.Join(unread, "\n  "), keeps)))
	}
}

// warnPlatformLeftovers names the platform's own objects a project keeps
// after their owner went. Nothing a tenant can do removes them, so they never
// refuse a delete, and the warning says who can. On hardware at v1.3.1-rc.2 a
// cluster's VPC stayed listed for about a minute after the cluster's delete
// finished, so the warning allows that the platform may still remove them.
// The ids are the platform's words, so they're escaped.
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

// awaitLeftovers gives the platform time to remove its own objects whose
// owner is gone, before a destroy warns about them, and answers the ones
// still there. On hardware at v1.3.1-rc.2 a cluster's VPC stayed listed for
// about a minute after the cluster's delete finished, then went by itself,
// so warning on sight would tell a normal create and destroy that the
// platform left something behind.
//
// It lists again only the kinds the leftovers are, every poll interval, until
// none is listed outside `deleting` or LeftoverWindow passes. With none there
// it lists nothing. The wait takes at most half of what's left of the
// destroy's own deadline, so the project's DELETE and its wait keep the rest,
// and an interrupt ends it at once with the warning naming what's still there.
//
// The same shape as terraform-provider-aws's resourceSecurityGroupDelete
// (internal/service/ec2/vpc_security_group.go at fd71a52): it waits out the
// network interfaces other services leave on a group (deleteLingeringENIs),
// then retries the delete on DependencyViolation or InvalidGroupInUse, a
// minute first and then the rest of the delete timeout, while AWS removes
// the dependents itself. resourceSubnetDelete (vpc_subnet.go) waits out the
// same interfaces before its delete.
func awaitLeftovers(ctx context.Context, meta *Meta, target clusterTarget, left []projectLeftover) []projectLeftover {
	window := meta.Wait.LeftoverWindow
	if deadline, ok := ctx.Deadline(); ok {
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

// stillLeft lists again each kind in left and keeps the rows still listed
// outside `deleting`. A kind whose list fails keeps its rows, so the warning
// still names them.
func stillLeft(ctx context.Context, meta *Meta, target clusterTarget, left []projectLeftover) []projectLeftover {
	live := map[string]map[string]bool{}
	for _, c := range projectCollections {
		if !slices.ContainsFunc(left, func(l projectLeftover) bool { return l.kind == c.kind }) {
			continue
		}
		var d diag.Diagnostics
		rows, ok := c.list(ctx, meta, target, &d)
		if !ok {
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

// warnProjectInherits runs after a project's create and names what it
// already holds, which an earlier project with the same id left. The
// platform's own leftovers get their own warning.
func warnProjectInherits(ctx context.Context, meta *Meta, region, id, org string, diags *diag.Diagnostics) {
	h := projectHolds(ctx, meta, region, id)
	warnPlatformLeftovers(id, h.leftover, diags)
	held := h.held
	if len(held) == 0 {
		return
	}
	// Local: the provider's reading of the lists. The ids are the platform's
	// words, so they're escaped.
	diags.AddWarning(fmt.Sprintf("The new project %q already holds objects", id),
		redactDiagnosticText(fmt.Sprintf("Project %q in organization %q holds these as soon as it's made:\n\n  %s\n\n"+
			"They belong to an earlier project with the same id. Deleting a project keeps what it holds "+
			"under its id, and a project created again with that id gets it back. They still count "+
			"against the organization's quota. Import the ones you want to manage, or delete them, and "+
			"a create here with one of their ids fails until you do.", id, org, strings.Join(held, "\n  "))))
}
