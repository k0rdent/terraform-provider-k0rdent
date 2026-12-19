package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

type listScopedFetch[T any] func(context.Context, *Meta, clusterTarget, *diag.Diagnostics) ([]T, bool)

func listScopedRows[T any](rows listScopedFetch[T], project func(T) listRow) func(context.Context, *Meta, listConfig, *diag.Diagnostics) []listedObject {
	return listScopedCatalog(rows, false, func(row T, _ bool, _ *diag.Diagnostics) listRow {
		return project(row)
	})
}

func listScopedOwnedRows[T any](rows listScopedFetch[T], project func(T, bool, *diag.Diagnostics) listRow) func(context.Context, *Meta, listConfig, *diag.Diagnostics) []listedObject {
	return listScopedCatalog(rows, true, project)
}

func listScopedCatalog[T any](rows listScopedFetch[T], ownershipFilter bool,
	project func(T, bool, *diag.Diagnostics) listRow) func(context.Context, *Meta, listConfig, *diag.Diagnostics) []listedObject {
	return func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
		target, ok := listScope(meta, config, diags)
		owned := false
		if ownershipFilter {
			owned = config.flag(nameIncludePlatformOwned, diags)
		}
		if !ok || diags.HasError() {
			return nil
		}
		found, ok := rows(ctx, meta, target, diags)
		if !ok {
			return nil
		}
		return appendVisibleRows(nil, found, func(row T) listRow {
			return project(row, owned, diags)
		}, func(id string) map[string]string {
			return scopedIdentity(target, "id", id)
		})
	}
}

type listParent struct {
	target          clusterTarget
	name, key, noun string
	named           bool
}

type listRow struct {
	id, state string
	display   *string
	excluded  bool
}

func (r listRow) visible() bool {
	return r.id != "" && !goingAway(r.state) && !r.excluded
}

func appendVisibleRows[T any](out []listedObject, rows []T, project func(T) listRow, identity func(string) map[string]string) []listedObject {
	for _, item := range rows {
		row := project(item)
		if row.visible() {
			out = append(out, listedObject{identity(row.id), displayName(row.display, row.id)})
		}
	}
	return out
}

func listChildren[T any](parent listParent, diags *diag.Diagnostics,
	discover func() ([]string, bool), children func(string, *diag.Diagnostics) ([]T, bool),
	row func(T) listRow) []listedObject {
	parents := []string{parent.name}
	if !parent.named {
		var ok bool
		parents, ok = discover()
		if !ok {
			return nil
		}
	}
	var out []listedObject
	found := underEach(parents, parent.noun, !parent.named, diags, func(id string, d *diag.Diagnostics) bool {
		children, ok := children(id, d)
		out = appendVisibleRows(out, children, row, func(child string) map[string]string {
			return scopedIdentity(parent.target, "id", child, parent.key, id)
		})
		return ok
	})
	if !found {
		return nil
	}
	return out
}

const goingAwayNote = "An object being deleted is left out: adopting it plans against something " +
	"about to be gone."
