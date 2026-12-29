package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *fileStoreResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[fileStoreResourceSuffix].version(),
		MarkdownDescription: "An account-level file store: a shared filesystem provisioned from a capability class, exported " +
			"to the addresses and instance groups named in `consumers`.\n\nThis is storage the platform " +
			"allocates and the tenant mounts. Storage *inside* a cluster is a CSI concern and is driven " +
			"through the cluster's kubeconfig, not here.\n\n`capacity_gib` is expand-only and `share_type` is " +
			"fixed for the life of the store. The API won't delete a store while it lists consumers. The " +
			"provider detaches all consumers first. It warns when it detaches consumers that aren't in the " +
			"configuration. If destroy fails after detaching consumers, state records the detach because " +
			"the consumers lost access. Another destroy continues the teardown. An apply grants access " +
			"again. See the note on `consumers`.\n\nRequires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: createUpdateDeleteTimeouts(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:               regionAttribute(),
			nameProject:              projectAttribute(),
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttributeFor("file store"),
			adoptUIDAttribute:        adoptUIDSchemaAttribute(fileStoreKind, false),
			"id": derivableIDAttribute("Store name, and the id this resource is imported by. " +
				"Set it, or set `create_token` and the provider derives it. " +
				"The same project, region, and token derive the same ID on every retry."),
			createTokenAttribute: durableCreateTokenAttribute(fileStoreKind),
			nameShareType: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Capability class to provision from, as listed by `" +
					ResourceName(shareTypesDataSourceSuffix) + "`. Named by capability, for " +
					"example `general` or `high-speed`, never after a vendor or an array. " +
					"Immutable: moving a store between classes is a data migration, so changing " +
					"this replaces the store.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    idValidators(),
			},
			// ModifyPlan rejects attempts to shrink a settled store.
			// RequiresReplace would destroy the store and its data.
			nameCapacityGiB: schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Declared capacity in binary gibibytes. **Expand-only**: Raise the capacity to grow the store. " +
					"The plan refuses a decrease, unless the store's last change failed. Then the plan warns and allows a smaller size, so you can go back from an expansion that can't land. API v1.3.2 may accept any smaller size, because it doesn't record how much a store holds. Check what the store holds before you apply. To release capacity, create a smaller store and migrate the data.\n" +
					"\n**Not enforced as a quota.** The storage behind this API does not currently cap consumption " +
					"at this figure, so it is a declaration for planning and accounting.",
				Validators: []validator.Int64{int64validator.Between(
					k0rdent.FileStoreCreateRequestCapacityGiBMinimum, k0rdent.FileStoreCreateRequestCapacityGiBMaximum)},
			},
			nameDisplayName: metadataStringAttribute("Human-friendly name. Free text, not unique, not used for lookup."),
			nameDescription: metadataStringAttribute(descFreeForm),

			nameConsumers: schema.MapNestedAttribute{
				Optional: true,
				MarkdownDescription: "Who may mount the store, keyed by `ref`: the address for an `ipAddress` entry, or the instance " +
					"group's id for an `instanceGroup` entry. This is the desired set, replaced wholesale on every " +
					"change. To attach a consumer, add an entry. To detach a consumer, remove its entry.\n\nAn empty or absent map is a " +
					"store mountable by nobody, which is the intended default.\n\nEntries are resolved before the " +
					"store is accepted. An `instanceGroup` entry fails the whole create when it resolves to no " +
					"address. On API v1.3.1 it also fails when a member outside the states below has no address " +
					"where `network` selects one. On API v1.3.0 this per-member failure applies to every member " +
					"unless `network` names one interface. A host still being provisioned may have none yet. From " +
					"API v1.3.1 a member whose `state` on the `" +
					ResourceName(instancesDataSourceSuffix) +
					"` data source is `not_provisioned`, `provisioning`, `deprovisioning` or `degraded` isn't " +
					"required to have an address. It contributes any IPv4 address it already has on the interfaces " +
					"`network` selects, and a missing address doesn't refuse the entry. Other member states keep " +
					"the per-member checks. A `deleting` member is left out. Grant progress and the addresses it " +
					"resolved to are in `consumer_status`, whose `state` says whether they are enforced yet.\n\nThe " +
					"platform resolves an `instanceGroup` entry to addresses when it's sent. The platform resolves " +
					"it again when the group's membership changes. When that repair is off or does not stick, " +
					"`consumer_status` reports `GROUP_MEMBERSHIP_DRIFTED` and the next plan proposes sending the " +
					"entry again. If the platform refuses that, the rest of the change is applied and plans stop " +
					"proposing the re-send until its report changes. A group reported as " +
					"`GROUP_NO_LONGER_GRANTABLE` is gone or now names a different group. Until its entry is " +
					"removed, the plan warns, and an apply that changes the store in place fails without changing " +
					"it. A replacement forced with `-replace` or `replace_triggered_by` deletes the store and " +
					"creates the new one with the entry, so remove the entry first.\n\nA key taken from another " +
					"resource's attribute that is not known until apply hides the whole map from the plan. Set the " +
					"instance group's `id` in configuration so a reviewer can see who is granted access.",
				Validators: []validator.Map{mapvalidator.SizeAtMost(k0rdent.FileStoreCreateRequestConsumersMaxItems)},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"type": schema.StringAttribute{
							Optional: true,
							Computed: true,
							Default:  stringdefault.StaticString(string(k0rdent.ConsumerTypeIpAddress)),
							MarkdownDescription: "`ipAddress` to grant one address directly, or " +
								"`instanceGroup` to grant the addresses a group's members have on " +
								"the interfaces `network` selects.",
							Validators: []validator.String{oneOfEnum(k0rdent.ConsumerTypeValues())},
						},
						// The enum admits `ro` and ValidateConfig refuses it, since only `rw` is granted today.
						"access_level": schema.StringAttribute{
							Optional: true,
							Computed: true,
							Default:  stringdefault.StaticString(string(k0rdent.ConsumerAccessLevelRw)),
							MarkdownDescription: "Mount level for the whole export. Only `rw` can " +
								"be granted. Ask an operator for read-only access.",
							Validators: []validator.String{oneOfEnum(k0rdent.ConsumerAccessLevelValues())},
						},
						"mount_path": schema.StringAttribute{
							Optional: true,
							MarkdownDescription: "Advisory mount point, recorded so configuration management on the host has one place to read " +
								"it from. The platform publishes the mount path. It doesn't mount the store or report drift " +
								"when a host mounts it elsewhere. Must be a clean absolute POSIX path.",
							Validators: []validator.String{
								stringvalidator.LengthAtMost(k0rdent.ConsumerMountPathMaxLength),
								stringvalidator.RegexMatches(mountPathPattern, "must be an absolute path with no "+
									"empty segment and no control character, such as /mnt/data"),
							},
						},
						nameNetwork: schema.SingleNestedAttribute{
							Optional: true,
							MarkdownDescription: "Which of a resolved member's interfaces supplies " +
								"the address to grant. Required on an `instanceGroup` entry and " +
								"refused on an `ipAddress` entry, where `ref` already is the " +
								"address.\n\n" +
								"Name the fabric because a machine can sit on several fabrics at once. The platform can't infer it.",
							Attributes: map[string]schema.Attribute{
								"type": schema.StringAttribute{
									Required:            true,
									MarkdownDescription: enumProse(k0rdent.ConsumerNetworkTypeValues()) + ".",
									Validators:          []validator.String{oneOfEnum(k0rdent.ConsumerNetworkTypeValues())},
								},
								nameMACAddress: schema.StringAttribute{
									Optional: true,
									MarkdownDescription: "Narrows the selection to one Ethernet " +
										"interface. Only valid with `type = \"ethernet\"`. Read it from " +
										"`network_interfaces.mac_address` on the `" + ResourceName(instancesDataSourceSuffix) +
										"` data source.",
									Validators: []validator.String{stringvalidator.RegexMatches(macAddressPattern,
										"must be six colon-separated pairs of hex digits, such as 0c:42:a1:00:00:01")},
								},
								"guid": schema.StringAttribute{
									Optional: true,
									MarkdownDescription: "Narrows the selection to one InfiniBand " +
										"interface. Only valid with `type = \"infiniband\"`. Read it from " +
										"`network_interfaces.guid` on the `" + ResourceName(instancesDataSourceSuffix) +
										"` data source.",
									Validators: []validator.String{stringvalidator.RegexMatches(guidPattern,
										"must be 0x and 16 hex digits, such as 0x0002c90300a1b2c3")},
								},
							},
						},
					},
				},
			},

			"consumer_status": schema.MapNestedAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.Map{keptGrantStatus{
					described: "Keeps its value through an update that leaves `consumers` and `capacity_gib` as they are, " +
						"while every grant is an active one to an address.",
					settledBy: fileStoreStates.settle,
				}},
				MarkdownDescription: "Observed state of each grant, keyed by `ref`, as last read. A **superset** of `consumers`: an " +
					"entry being revoked appears here as `deleting` after it has left `consumers`.\n\n`active` means " +
					"the backing storage enforces the grant and the host can mount.\n\n**A `failed` entry is not necessarily an outage.** " +
					"`GROUP_MEMBERSHIP_DRIFTED` appears as `failed` while the grant still covers its original " +
					"machines. The group membership has changed, and the platform's repair hasn't run or didn't " +
					"take effect. An entry being repaired reads `creating` with no reason. Alert on `state == " +
					"\"failed\" && state_reason != \"GROUP_MEMBERSHIP_DRIFTED\"`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						nameState: computedResourceString("`creating`, `active`, `deleting` or `failed`."),
						nameStateReason: computedResourceString("Machine-readable cause, upper-cased. Stable " +
							"enough to branch on."),
						nameResolvedAddresses: schema.SetAttribute{
							Computed:    true,
							ElementType: types.StringType,
							MarkdownDescription: "The addresses this entry actually authored. For " +
								"an `instanceGroup` entry this is the record of which machines the " +
								"grant was derived from. IPv4 only.",
						},
					},
				},
			},

			"export_locations": schema.ListNestedAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.List{
					keepUnlessChanged(nameConsumers, nameCapacityGiB).onceSettled(fileStoreStates.settle),
				},
				MarkdownDescription: "Where the store can be mounted from, sorted by `server` and " +
					"then `path`. To mount, use `preferred_export_location`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"path":        schema.StringAttribute{Computed: true, MarkdownDescription: descExportPath},
						nameServer:    schema.StringAttribute{Computed: true, MarkdownDescription: descStorageServer},
						nameProtocol:  schema.StringAttribute{Computed: true, MarkdownDescription: descExportProtocol},
						nameOptions:   schema.StringAttribute{Computed: true, MarkdownDescription: descMountOptions},
						namePreferred: schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether this is the location to prefer."},
						nameAdminOnly: schema.BoolAttribute{
							Computed: true,
							MarkdownDescription: "Whether this location is meant for the operator " +
								"rather than for tenant hosts.",
						},
					},
				},
			},

			"preferred_export_location": schema.SingleNestedAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.Object{
					keepUnlessChanged(nameConsumers, nameCapacityGiB).onceSettled(fileStoreStates.settle),
				},
				MarkdownDescription: "The location a tenant host should mount: the one the platform " +
					"marks preferred and not operator-only. Null until the store is active. The " +
					"mount source is `<server>:<path>`.",
				Attributes: map[string]schema.Attribute{
					"path":       schema.StringAttribute{Computed: true, MarkdownDescription: descExportPath},
					nameServer:   schema.StringAttribute{Computed: true, MarkdownDescription: descStorageServer},
					nameProtocol: schema.StringAttribute{Computed: true, MarkdownDescription: descExportProtocol},
					nameOptions:  schema.StringAttribute{Computed: true, MarkdownDescription: descMountOptions},
				},
			},

			nameState: computedResourceString(descLifecycleState),
			"etag": computedResourceString("The store's current revision. Sent back on every update so "+
				"that a concurrent edit is refused rather than clobbered. A destroy does not "+
				"send it.", keepUnlessChanged(nameDisplayName, nameDescription, nameCapacityGiB, nameConsumers)),
			"uid":        uidAttribute(fileStoreKind),
			nameSelfLink: computedStringUseStateForUnknown("Platform-defined reference to this store."),
		},
	}
	declareReplacementGuard(&resp.Schema, fileStoreTenantState, &resp.Diagnostics)
}
