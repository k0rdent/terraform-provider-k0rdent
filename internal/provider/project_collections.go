package provider

import (
	"context"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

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
	collection(nameCluster, listProjectClusters, func(c cluster.Observation) projectRow {
		return projectRow{id: c.Id, state: stateString(c.State), uid: uidOf(c.Uid)}
	}),
	collection("instance group", listProjectInstanceGroups, func(g instancegroup.Group) projectRow {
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
	collection(fileStoreKind, listProjectFileStores, func(f filestore.FileStore) projectRow {
		return projectRow{id: f.Id, state: stateString(f.State)}
	}),
}

type projectHoldings struct {
	held, unread     []string
	undeletable      []string // The rows in held that make the platform refuse the project's DELETE.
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

type projectLeftover struct {
	kind, id, line string
}
