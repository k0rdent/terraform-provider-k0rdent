package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

func (r *projectResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[projectResourceSuffix].version(),
		MarkdownDescription: "A project, which is the scope most other resources in this provider are created inside.\n\nA " +
			"project takes no `project` argument. Its `region` isn't part of its address. The project lives " +
			"on the global control-plane tier and is addressed within its organization. It's created in one region and " +
			"locked to it, and every regional resource in it has to be in that region. The value it " +
			"produces in `id` is what goes in the provider block's `project`, or in another resource's " +
			"`project` argument.\n\nThe provider block cannot take a value that is unknown at plan time. If " +
			"this configuration creates the provider block's target project, set `id` so the value is " +
			"known. A resource's own `project` argument can use a value that becomes known later.\n\nDeleting " +
			"a project doesn't delete what it holds. The platform refuses while it holds clusters, and " +
			"keeps its networks, subnets, VPCs, security groups, file stores and the like under the " +
			"project's id. A new project with the same id restores access to those objects. They continue " +
			"to count against the organization's quota after deletion. Destroy fails while the project still " +
			"holds objects that block deletion. It names each one. Set the provider's `" +
			deleteNonemptyAttribute +
			"` to `true` to delete it anyway. Destroy then names any remaining objects it finds and " +
			"warns when it cannot list the project's holdings. A " +
			"create names what a new project already holds. Delete those objects themselves to remove them. " +
			"Platform-owned objects don't block destroy. A VPC, its default security group and a cluster's " +
			"own network go with their cluster or instance group. If the owner is gone, the provider waits " +
			"up to 3 minutes for platform cleanup. It warns if the object remains because the tenant API " +
			"can't delete it.\n\n**This provider cannot create an organization.** That is an operator-plane " +
			"operation and is not reachable by a tenant credential, so `organization_id` is an input. The `" +
			ResourceName(projectsDataSourceSuffix) +
			"` data source reports it per project.",
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{Delete: true}),
		},
		Attributes: map[string]schema.Attribute{
			"id": generatedIDAttribute("Project id, the value the provider block's `project` takes. Unique inside its organization. " +
				"Omit it to generate an ID from `tf-` and 16 hex digits. The ID is known after apply. The " +
				"provider uses it to look up a create whose reply was lost."),
			nameOrganizationID: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The organization to create the project in. A project cannot be " +
					"moved between organizations, so changing this replaces it. The platform refuses " +
					"to delete a project that still holds clusters, so a replacement fails until they " +
					"are gone. It does not remove what else the project holds, and it does " +
					"not disable project-scoped API keys: revoke those yourself. The `" +
					ResourceName(organizationsDataSourceSuffix) + "` data source lists the " +
					"organizations the credential can see." +
					knownGap("An API key may list no organizations, and `"+
						ResourceName(projectsDataSourceSuffix)+"` can only report an organization that "+
						"already holds a project. So the first project in an organization takes "+
						"its id as a literal."),
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameRegion: schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "The region the project is created in and locked to. Every regional " +
					"resource in the project has to be in this region. Defaults to the provider's `region`, " +
					"and a project needs one or the other. The region has to be one that can hold a project: " +
					"the `" + ResourceName(regionsDataSourceSuffix) + "` data source lists each region's " +
					"`hosts_projects`. A project's region is fixed at create. Changing it directly or through the " +
					"provider's default region replaces the project. A project made before regions were " +
					"required reads back with none and can't be given one: leave `region` out for it.",
				Validators: regionIDValidators(),
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. Mutable. Removing it clears it.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Free-form description. Mutable. Removing it clears it.",
			},
			nameStatus: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle status as last read. `active` is usable. `suspended` and " +
					"`disabled` are steady states the platform can hold a project in, and are " +
					"reported rather than waited out or treated as a failure.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this project.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
	declareReplacementGuard(&resp.Schema, projectTenantState)
}
