package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

func projectHolds(ctx context.Context, meta *Meta, region, project string) projectHoldings {
	var h projectHoldings
	if region == "" {
		h.unread = []string{"the project has no region to list in"}
		return h
	}
	target := clusterTarget{region: region, project: project}
	inventory := listProjectInventory(ctx, meta, target, &h)
	classifyProjectInventory(&h, inventory)
	return h
}

func projectKeeps(id string) string {
	return fmt.Sprintf("Deleting a project doesn't delete what it holds. The platform keeps it under "+
		"the id %q, a project created again with that id in the original organization and region gets "+
		"those objects back, and they still "+
		"count against the organization's quota until they're deleted themselves. For a legacy project with "+
		"no assigned region, recreate it with that ID in the original organization and recover each holding "+
		"in its own region.", id)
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

func projectHoldsAfterLeftoverWait(ctx context.Context, meta *Meta, region, id string) projectHoldings {
	found := projectHolds(ctx, meta, region, id)
	if !meta.DeleteNonemptyProjects && len(found.held)+len(found.unread) > 0 {
		return found
	}
	if len(found.leftover) == 0 {
		return found
	}
	awaitLeftovers(ctx, meta, clusterTarget{region: region, project: id}, found.leftover)
	return projectHolds(ctx, meta, region, id)
}

func checkProjectDelete(ctx context.Context, meta *Meta, region, id string, diags *diag.Diagnostics) error {
	regions, unread := projectDeleteRegions(ctx, meta, region)
	h := projectHoldings{unread: unread}
	for _, region := range regions {
		found := projectHoldsAfterLeftoverWait(ctx, meta, region, id)
		h.held = append(h.held, found.held...)
		h.unread = append(h.unread, found.unread...)
		h.undeletable = append(h.undeletable, found.undeletable...)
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
				"another workspace, the console or the CLI.\n\n%s\n\n%s",
				id, strings.Join(h.held, "\n  "), projectKeeps(id), projectHeldAdvice(h, skip))))
	}
	if len(h.unread) > 0 {
		diags.AddError(fmt.Sprintf("Couldn't check what project %q still holds, so it wasn't deleted", id),
			redactDiagnosticText(fmt.Sprintf("The project's contents couldn't be read completely, so its DELETE was not sent. "+
				"These lists couldn't be read:\n\n  %s\n\n"+
				"A project is only deleted once the check shows it holds nothing. %s\n\n"+
				"Run the destroy again once the lists can be read. To delete the project anyway when this "+
				"check fails, %s.", strings.Join(h.unread, "\n  "), projectKeeps(id), skip)))
	}
	return errDeleteRefused
}

// projectHeldAdvice offers the setting only for what it can leave behind. The
// platform refuses to delete a project that holds clusters or file stores.
func projectHeldAdvice(h projectHoldings, skip string) string {
	const remove = "in the console or the CLI, or import it into a configuration and destroy it there. Then run the destroy again."
	if len(h.undeletable) == 0 {
		return "To go on, do one of these:\n\n  - Delete each of them, " + remove +
			"\n  - To delete the project anyway and leave them under its id, " + skip + "."
	}
	refused := fmt.Sprintf("The platform refuses to delete a project that holds clusters or, on API v1.3.2, file stores. `%s` can't skip these:\n\n  %s\n\n",
		deleteNonemptyAttribute, strings.Join(h.undeletable, "\n  "))
	if len(h.undeletable) == len(h.held) {
		return refused + "To go on, delete each of them, " + remove
	}
	return refused + "To go on, do one of these:\n\n  - Delete each object the project holds, " + remove +
		"\n  - Delete only those. Then, to leave the rest under the project's id, " + skip + "."
}

func warnProjectLeaves(id string, held, unread []string, diags *diag.Diagnostics) {
	keeps := projectKeeps(id)
	removal := fmt.Sprintf("To remove them, create a project with the id %q again in the original "+
		"organization and region, and delete each one in it: import it into a configuration and destroy "+
		"it, or delete it in the console or the CLI.", id)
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

func warnProjectInherits(ctx context.Context, meta *Meta, region, id, org string, diags *diag.Diagnostics) {
	h := projectHolds(ctx, meta, region, id)
	warnPlatformLeftovers(id, h.leftover, diags)
	if len(h.unread) > 0 {
		diags.AddWarning(fmt.Sprintf("The new project %q's inheritance couldn't be fully checked", id),
			redactDiagnosticText(fmt.Sprintf("Project %q in organization %q may already hold objects from an earlier "+
				"project with the same id. These lists couldn't be read:\n\n  %s\n\nCheck what the new project "+
				"inherits once the lists are readable.", id, org, strings.Join(h.unread, "\n  "))))
	}
	if len(h.held) == 0 {
		return
	}
	diags.AddWarning(fmt.Sprintf("The new project %q already holds objects", id),
		redactDiagnosticText(fmt.Sprintf("Project %q in organization %q holds these as soon as it's made:\n\n  %s\n\n"+
			"They belong to an earlier project with the same id. Deleting a project keeps what it holds "+
			"under its id, and a project created again with that id in the original organization and "+
			"region gets it back. They still count "+
			"against the organization's quota. Import the ones you want to manage, or delete them, and "+
			"a create here with one of their ids fails until you do.", id, org, strings.Join(h.held, "\n  "))))
}
