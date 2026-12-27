package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type listedProjectRow struct {
	kind string
	projectRow
}

type projectOwner struct{ kind, id string }

type projectInventory struct {
	rows         []listedProjectRow
	owners       map[projectOwner]bool
	clusterNames map[string]bool
	unread       map[string]bool
}

func projectKindKey(kind string) string {
	return strings.ToLower(strings.ReplaceAll(kind, "_", " "))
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

func projectListUnsettled(d diag.Diagnostics) bool {
	if d.WarningsCount() > 0 {
		return true
	}
	return slices.ContainsFunc(d.Errors(), func(err diag.Diagnostic) bool {
		return strings.Contains(err.Summary(), "could not be verified")
	})
}

func listProjectCollection(ctx context.Context, meta *Meta, target clusterTarget, c projectCollection) ([]projectRow, bool, bool, diag.Diagnostics) {
	var d diag.Diagnostics
	rows, ok := c.list(ctx, meta, target, &d)
	if !projectListUnsettled(d) {
		return rows, ok, ok && !d.HasError() && d.WarningsCount() == 0, d
	}
	d = diag.Diagnostics{}
	rows, ok = c.list(ctx, meta, target, &d)
	return rows, ok, ok && !d.HasError() && d.WarningsCount() == 0, d
}

func (inventory *projectInventory) addProjectRow(c projectCollection, r projectRow) {
	// The contract's clusterId carries the cluster's uid, and the fake's carries its id.
	if r.uid != "" {
		inventory.owners[projectOwner{projectKindKey(c.kind), r.uid}] = true
	}
	if c.kind == nameCluster && r.id != "" {
		inventory.clusterNames[r.id] = true
	}
	inventory.rows = append(inventory.rows, listedProjectRow{c.kind, r})
}

func (inventory *projectInventory) addVPCPeerings(ctx context.Context, meta *Meta, target clusterTarget, r projectRow, h *projectHoldings) {
	var d diag.Diagnostics
	peerings, ok := listProjectPeerings(ctx, meta, target, r.id, &d)
	if !ok {
		h.unread = append(h.unread, fmt.Sprintf("VPC peerings for %s: %s", r.id, projectListWhy(d)))
		return
	}
	for _, p := range peerings {
		row := projectRow{id: deref(p.Id), state: stateString(p.State), uid: uidOf(p.Uid)}
		inventory.rows = append(inventory.rows, listedProjectRow{"VPC peering", row})
	}
}

func listProjectInventory(ctx context.Context, meta *Meta, target clusterTarget, h *projectHoldings) projectInventory {
	inventory := projectInventory{
		owners:       map[projectOwner]bool{},
		clusterNames: map[string]bool{},
		unread:       map[string]bool{},
	}
	for _, c := range projectCollections {
		rows, ok, settled, d := listProjectCollection(ctx, meta, target, c)
		if !settled {
			h.unread = append(h.unread, fmt.Sprintf("%ss: %s", c.kind, projectListWhy(d)))
			if mismatch := regionMismatchDetail(d); mismatch != "" {
				h.regionMismatches = append(h.regionMismatches, fmt.Sprintf("%ss in region %s:\n%s", c.kind, target.region, mismatch))
			}
			inventory.unread[projectKindKey(c.kind)] = true
		}
		if !ok {
			continue
		}
		for _, row := range rows {
			inventory.addProjectRow(c, row)
			if c.kind == "VPC" {
				inventory.addVPCPeerings(ctx, meta, target, row, h)
			}
		}
	}
	return inventory
}

func classifyProjectInventory(h *projectHoldings, inventory projectInventory) {
	for _, r := range inventory.rows {
		line := fmt.Sprintf("%s `%s`", r.kind, r.id)
		ownerKind := projectKindKey(r.ownerKind)
		ownerPresent := inventory.owners[projectOwner{ownerKind, r.owner}] || inventory.unread[ownerKind]
		if r.kind == nameNetwork && ownerKind == nameCluster {
			ownerPresent = ownerPresent || inventory.clusterNames[r.owner]
		}
		switch {
		case r.owned && (r.state == stateDeleting || ownerPresent):
		case r.owned && r.ownerKind != "":
			h.leftover = append(h.leftover, projectLeftover{r.kind, r.id, line + ", made for a " + r.ownerKind})
		case r.owned:
			h.leftover = append(h.leftover, projectLeftover{r.kind, r.id, line})
		default:
			h.held = append(h.held, line)
			if r.kind == nameCluster || r.kind == fileStoreKind {
				h.undeletable = append(h.undeletable, line)
			}
		}
	}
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
