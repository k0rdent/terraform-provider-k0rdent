package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *vpcSecurityGroupsResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[vpcSecurityGroupsResourceSuffix].version(),
		MarkdownDescription: "The security groups attached to a VPC, in the order the fabric applies them.\n\nThe platform " +
			"creates a VPC with its cluster or instance group. Terraform can write only the binding because " +
			"the VPC has no lifecycle of its own. It is a whole-list replace: the groups named here are " +
			"attached, and any attached before and absent now are detached. A list without the VPC's " +
			"default group replaces it, and with it the default's rules for traffic between the VPC's " +
			"subnets. To keep them, list the default group's id too.\n\n**Destroying this resource does not " +
			"leave the VPC unfiltered.** It reinstates the VPC's platform-managed DEFAULT group. From the " +
			"k0rdent API v1.3.0-rc.3, a new VPC's default group permits traffic between the VPC's own " +
			"subnet prefixes and nothing else. Traffic leaving the VPC needs a group of your own. A default " +
			"group from an earlier release also carries an allow-all egress rule, which never took effect " +
			"on the `nico` fabric.\n\nFrom the API v1.3.0-rc.4, a VPC with no subnet prefixes, or more than " +
			"16, has no default group, and its binding starts empty. The platform won't take the groups off " +
			"such a VPC once any are bound. Destroy warns and removes the binding from state. The groups " +
			"remain attached until the platform deletes the VPC with its cluster or instance group. A " +
			"delete of one of those groups in the same run waits for that. The plan warns when a binding is " +
			"created on such a VPC, if the VPC is known by then, and the apply warns again. A plan that " +
			"sends such a VPC an empty list is refused, if the VPC is known by then.\n\nA replacement " +
			"destroys the old binding, so it does either of these to the old VPC. The plan warns about a " +
			"destroy, and about a replacement that a change to `vpc`, `region` or `project` causes. It " +
			"can't warn about one forced by `-replace` or `replace_triggered_by`, because Terraform decides " +
			"those without asking the provider.\n\nA destroy only clears the binding this resource holds. " +
			"Destroy first reads the VPC. It compares the groups and their order with the last read. If the " +
			"list differs or another binding wrote it in this apply, destroy leaves the VPC alone. It warns " +
			"and removes the old binding from state. `create_before_destroy` works on the same VPC because " +
			"the new binding writes first. Destroy leaves that binding in place even when the group list is " +
			"identical, as with `-replace`. It also means a destroy doesn't undo a binding that another " +
			"configuration or the console set since the last refresh. Writes to the same VPC from this " +
			"apply wait for the destroy's read and write to finish. A change from anywhere else that lands " +
			"between them is still overwritten, because the platform has no conditional write for a " +
			"binding.\n\nA cluster or instance group can take the VPC with it during destroy. A later plan " +
			"warns for a binding it would write if the owner is deleting or failed after teardown. If the " +
			"VPC is still gone when the apply runs, the apply fails with an error naming the VPC. Running " +
			"`terraform destroy` finishes the teardown.\n\nThese groups are applied *after* the owning " +
			"cluster or instance group's own groups, so an interface inside this VPC filters on the owner's " +
			"groups first. A group attached to both is applied once, at the owner's position. Writing here " +
			"re-renders the owner's network bundles, so the VPC enters `updating` during rendering and " +
			"the owner remains in its current state.\n" +
			"\nOnly a VPC on the `nico` fabric backend can carry security groups. Read `backend` from the `" +
			ResourceName(vpcDataSourceSuffix) +
			"` data source first. A live VPC always has `state`, so `state == null` marks a held read after " +
			"an interrupted destroy. A precondition on `backend` needs `state == null ||` to let that read " +
			"pass. If another expression can't use the held values, `terraform destroy -refresh=false` " +
			"finishes the teardown.\n\nRequires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: createUpdateDeleteTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"vpc": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Id of the VPC to bind. This is also the id this resource is " +
					"imported by, because a VPC has exactly one binding.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameSecurityGroups: schema.ListAttribute{
				Required:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Ids of the groups to attach, in the order the fabric should " +
					"apply them. Order is significant: it reaches the fabric as written, and rule " +
					"evaluation is first-match.\n\n" +
					"An empty list is accepted and means *reinstate the default group*, not " +
					"*attach nothing*. A VPC with no default group refuses it: the plan fails if the VPC " +
					"is known by then, and the apply fails with `409` otherwise.",
				Validators: []validator.List{
					listvalidator.SizeAtMost(k0rdent.VPCSecurityGroupsRequestSecurityGroupsMaxItems),
					idList("security group id"),
				},
			},
			"attached": schema.ListAttribute{
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "What the platform reports as attached after the write. This " +
					"differs from `security_groups` when the list sent was empty, because the " +
					"default group is then reported here explicitly.",
				PlanModifiers: []planmodifier.List{attachedGroups{"Planned as `security_groups` when that names any group."}},
			},
			"uid": vpcUIDAttribute(),
			nameState: computedResourceString("The VPC's lifecycle state as last read. `updating` means the platform accepted the binding and " +
				"is rendering it onto the owner's network bundles. `attached` shows the target list. The fabric " +
				"may still enforce the previous list."),
		},
	}
	describeReplacement(&resp.Schema, "binding", &resp.Diagnostics)
}
