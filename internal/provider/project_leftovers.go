package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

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
			"it no longer lists:\n\n  %s\n\nThe tenant API can't delete them, and deleting the "+
			"project doesn't remove them. If the platform doesn't remove them itself, they stay under the "+
			"project id %q, a project created again with that id in the original organization and region "+
			"lists them, and only the platform's "+
			"operator can remove them.", strings.Join(lines, "\n  "), id)))
}

func awaitLeftovers(ctx context.Context, meta *Meta, target clusterTarget, left []projectLeftover) {
	window := meta.Wait.LeftoverWindow
	if deadline, ok := ctx.Deadline(); ok {
		// Half at most, so the project's DELETE and its wait keep the rest.
		window = min(window, time.Until(deadline)/2)
	}
	if len(left) == 0 || window <= 0 {
		return
	}
	interval := meta.Wait.pollInterval()
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	tflog.Info(ctx, "waiting for the platform to remove its own objects before the project's delete",
		map[string]any{"objects": len(left), "up_to": window.String()})
	next := time.NewTimer(interval)
	defer next.Stop()
	for len(left) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-next.C:
		}
		left = stillLeft(ctx, meta, target, left)
		next.Reset(interval)
	}
}

func stillLeft(ctx context.Context, meta *Meta, target clusterTarget, left []projectLeftover) []projectLeftover {
	live := map[string]map[string]bool{}
	for _, c := range projectCollections {
		if !slices.ContainsFunc(left, func(l projectLeftover) bool { return l.kind == c.kind }) {
			continue
		}
		rows, ok, settled, _ := listProjectCollection(ctx, meta, target, c)
		if !ok || !settled {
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
