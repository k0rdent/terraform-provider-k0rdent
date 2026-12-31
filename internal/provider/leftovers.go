package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
)

// Without `id` or `create_token`, v0.1.0 generated a random ID, of another form
// than this version's (see madeUpID). If a run
// stopped before saving state, a retry could create a second object. Another
// state may still manage the original object, so plan and apply identify
// possible duplicates without blocking creation.

// leftovers are the objects v0.1.0 can have left beside a free name. The list
// is read once for each place in a run, before the first create there.
func (s scopedCreateTarget) leftovers(ctx context.Context, id string) []leftover {
	if s.list == nil || s.meta == nil || s.meta.Client == nil || s.target.region == "" || s.target.project == "" {
		return nil
	}
	place := strings.Join([]string{s.resourceType, s.target.region, s.target.project, s.parent}, "/")
	listed, _ := s.meta.listedLeftovers.get(place, func() ([]leftover, bool) { return s.list(ctx), true })
	if slices.ContainsFunc(listed, func(l leftover) bool { return id != "" && l.id == id }) {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(listed), func(l leftover) bool { return !s.mayBeLeftover(l) })
}

func (s scopedCreateTarget) mayBeLeftover(l leftover) bool {
	if !madeUpID.MatchString(l.id) || l.uid == "" || goingAway(l.state) || s.meta.plannedIDs.holds(l.uid) {
		return false
	}
	// v0.1.0 tagged what it could. A token that derives the ID is a later version's.
	return !s.tagged || legacyToken.MatchString(l.token) && derivedIDScope{s.target, s.resourceType}.derive(l.token) != l.id
}

func (s scopedCreateTarget) warnLeftovers(ctx context.Context, id string, ds *diag.Diagnostics) {
	found := s.leftovers(ctx, id)
	if len(found) == 0 {
		return
	}
	var lines strings.Builder
	for _, l := range found[:min(len(found), maxNamedLeftovers)] {
		fmt.Fprintf(&lines, "    id        = %q\n%s\n\n", l.id, adoptLine(l.uid))
	}
	if more := len(found) - maxNamedLeftovers; more > 0 {
		fmt.Fprintf(&lines, "And %d more.\n\n", more)
	}
	advice := "If one belongs to this resource, set both of its lines, and the next apply takes it over instead of creating another. "
	if s.tagged {
		advice += "Leave `create_token` out for that, because the object carries a token v0.1.0 made up. "
	} else {
		advice += "A `create_token` in another configuration gives names of the same form. "
	}
	ds.AddAttributeWarning(path.Root("id"), fmt.Sprintf("A stopped create may have left a %s here", s.kind),
		redactDiagnosticText(fmt.Sprintf("Version 0.1.0 made up a name like these when neither `id` nor `create_token` was set, and a run "+
			"that stopped too early left the %s without a state that holds it:\n\n%s%s"+
			"If this state or another one holds it, leave it alone.", s.kind, lines.String(), advice)))
}
