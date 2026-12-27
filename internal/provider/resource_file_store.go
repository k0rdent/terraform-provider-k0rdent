package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const fileStoreKind = "file store"

var (
	_ resource.Resource                   = (*fileStoreResource)(nil)
	_ resource.ResourceWithConfigure      = (*fileStoreResource)(nil)
	_ resource.ResourceWithImportState    = (*fileStoreResource)(nil)
	_ resource.ResourceWithIdentity       = (*fileStoreResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*fileStoreResource)(nil)
	_ resource.ResourceWithValidateConfig = (*fileStoreResource)(nil)
	_ resource.ResourceWithUpgradeState   = (*fileStoreResource)(nil)
)

func newFileStoreResource() resource.Resource {
	r := &fileStoreResource{}
	r.kind = r.ops
	return r
}

type fileStoreResource struct {
	meta *Meta
	scopedResource[fileStoreModel, k0rdent.FileStore]
}

func (m fileStoreModel) metadata() tenantMetadata {
	return tenantMetadata{
		DisplayName: m.DisplayName,
		Description: m.Description,
	}
}

func fileStoreConsumerType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"type":         types.StringType,
		"access_level": types.StringType,
		"mount_path":   types.StringType,
		nameNetwork: types.ObjectType{AttrTypes: map[string]attr.Type{
			"type":         types.StringType,
			nameMACAddress: types.StringType,
			"guid":         types.StringType,
		}},
	}}
}

func consumersOf(ctx context.Context, m types.Map, diags *diag.Diagnostics) []keyedConsumer {
	if m.IsNull() || m.IsUnknown() {
		return nil
	}
	elems := m.Elements()
	refs := make([]string, 0, len(elems))
	for ref := range elems {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	out := make([]keyedConsumer, 0, len(refs))
	for _, ref := range refs {
		obj, ok := elems[ref].(types.Object)
		if !ok || obj.IsNull() || obj.IsUnknown() || obj.Attributes()[nameNetwork].IsUnknown() {
			continue
		}
		c := keyedConsumer{ref: ref}
		diags.Append(obj.As(ctx, &c.fileStoreConsumerModel, basetypes.ObjectAsOptions{})...)
		out = append(out, c)
	}
	return out
}

func fileStoreConsumerStatusType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameState:             types.StringType,
		nameStateReason:       types.StringType,
		nameResolvedAddresses: types.SetType{ElemType: types.StringType},
	}}
}

func preferredExportType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"path":       types.StringType,
		nameServer:   types.StringType,
		nameProtocol: types.StringType,
		nameOptions:  types.StringType,
	}}
}

func fileStoreExportLocationType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"path":        types.StringType,
		nameServer:    types.StringType,
		nameProtocol:  types.StringType,
		nameOptions:   types.StringType,
		namePreferred: types.BoolType,
		nameAdminOnly: types.BoolType,
	}}
}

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
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{
				Create: true, Update: true, Delete: true,
			}),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"id": generatedIDAttribute("Store name, and the id this resource is imported by. " +
				"Omit it and the provider generates one, `tf-` and 16 hex digits. Either way the " +
				"create names the store, so a repeat answers `409` rather than provisioning a " +
				"second one."),
			"share_type": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Capability class to provision from, as listed by `" +
					ResourceName(shareTypesDataSourceSuffix) + "`. Named by capability, for " +
					"example `general` or `high-speed`, never after a vendor or an array. " +
					"Immutable: moving a store between classes is a data migration, so changing " +
					"this replaces the store.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    idValidators(),
			},
			// Not RequiresReplace, which would destroy a store that holds data. ModifyPlan refuses a shrink.
			nameCapacityGiB: schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Declared capacity in binary gibibytes. **Expand-only**: Raise the capacity to grow the store. " +
					"The plan refuses a decrease. To release capacity, create a smaller store and migrate the data.\n" +
					"\n**Not enforced as a quota.** The storage behind this API does not currently cap consumption " +
					"at this figure, so it is a declaration for planning and accounting.",
				Validators: []validator.Int64{int64validator.Between(
					k0rdent.FileStoreCreateRequestCapacityGiBMinimum, k0rdent.FileStoreCreateRequestCapacityGiBMaximum)},
			},
			nameDisplayName: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Human-friendly name. Free text, not unique, not used for lookup.",
			},
			nameDescription: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descFreeForm,
			},

			"consumers": schema.MapNestedAttribute{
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
						nameState: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "`creating`, `active`, `deleting` or `failed`.",
						},
						nameStateReason: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "Machine-readable cause, upper-cased. Stable " +
								"enough to branch on.",
						},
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
					keepUnlessChanged("consumers", nameCapacityGiB).onceSettled(fileStoreStates.settle),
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
					keepUnlessChanged("consumers", nameCapacityGiB).onceSettled(fileStoreStates.settle),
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

			nameState: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: descLifecycleState,
			},
			"etag": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The store's current revision. Sent back on every update so " +
					"that a concurrent edit is refused rather than clobbered. A destroy does not " +
					"send it.",
				PlanModifiers: []planmodifier.String{
					keepUnlessChanged(nameDisplayName, nameDescription, nameCapacityGiB, "consumers"),
				},
			},
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this store.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
	declareReplacementGuard(&resp.Schema, fileStoreTenantState)
}

func (r *fileStoreResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config fileStoreModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	validateNullConsumerEntries(config.Consumers, &resp.Diagnostics)

	for _, consumer := range consumersOf(ctx, config.Consumers, &resp.Diagnostics) {
		r.validateConsumer(consumer, &resp.Diagnostics)
	}
}

func (r *fileStoreResource) validateConsumer(c keyedConsumer, diags *diag.Diagnostics) {
	where := path.Root("consumers").AtMapKey(c.ref)
	ref := c.ref
	if c.Type.IsUnknown() {
		return
	}
	if c.Type.ValueString() != string(k0rdent.ConsumerTypeInstanceGroup) && !grantableIPv4(ref) {
		diags.AddAttributeError(where,
			"A consumer address is not an IPv4 host address",
			fmt.Sprintf("%q is not an IPv4 host address. An `ipAddress` entry is keyed by one literal "+
				"IPv4 address that names a host: not a prefix, not an IPv6 spelling, and not "+
				"`0.0.0.0`, `255.255.255.255`, a loopback, multicast or link-local address. Set "+
				"`type = \"instanceGroup\"` if this was meant to name a group.", ref))
	}

	kind := c.Type.ValueString()
	if kind == "" {
		kind = string(k0rdent.ConsumerTypeIpAddress) // the documented default
	}

	if lvl := c.AccessLevel; !lvl.IsNull() && !lvl.IsUnknown() &&
		lvl.ValueString() != string(k0rdent.ConsumerAccessLevelRw) {
		diags.AddAttributeError(where,
			"Only read-write access can be granted",
			fmt.Sprintf("The consumer %q asks for `access_level = %q`. Only `rw` can be "+
				"granted. Ask an operator for read-only access.", ref, lvl.ValueString()))
	}

	switch {
	case kind == string(k0rdent.ConsumerTypeIpAddress) && c.Network != nil:
		diags.AddAttributeError(where,
			"An address entry has no interface to select",
			fmt.Sprintf("The consumer %q is an address and also sets `network`. ", ref)+
				"`network` selects which of a resolved member's interfaces supplies the "+
				"address to grant. On an `ipAddress` entry `ref` already is the address, "+
				"so there is nothing left to select. Remove `network`, or set "+
				"`type = \"instanceGroup\"` if this was meant to name a group.")
	case kind == string(k0rdent.ConsumerTypeInstanceGroup) && c.Network == nil:
		diags.AddAttributeError(where,
			"A group entry has to name a fabric",
			fmt.Sprintf("The consumer %q names an instance group and no `network`. ", ref)+
				"A member machine sits on several fabrics at once and only you know which one "+
				"the store should be mounted over, so the platform refuses an "+
				"`instanceGroup` entry that omits `network` rather than choosing an "+
				"interface on your behalf.")
	case kind == string(k0rdent.ConsumerTypeInstanceGroup):
		r.validateConsumerNetwork(*c.Network, where, ref, diags)
	}
}

func validateNullConsumerEntries(consumers types.Map, diags *diag.Diagnostics) {
	if consumers.IsNull() || consumers.IsUnknown() {
		return
	}
	for ref, entry := range consumers.Elements() {
		if !entry.IsNull() {
			continue
		}
		diags.AddAttributeError(path.Root("consumers").AtMapKey(ref),
			"A consumer entry is null",
			fmt.Sprintf("The consumer %q has no value. The platform has no null grant, so the "+
				"entry would never read back. Leave the key out instead, for example with a "+
				"`for` expression that filters on the condition.", ref))
	}
}

func (r *fileStoreResource) validateConsumerNetwork(n fileStoreConsumerNetworkModel, where path.Path, ref string, diags *diag.Diagnostics) {
	mac := !n.MacAddress.IsNull() && !n.MacAddress.IsUnknown()
	guid := !n.GUID.IsNull() && !n.GUID.IsUnknown()

	if mac && guid {
		diags.AddAttributeError(where,
			"An interface has one hardware identifier, not two",
			fmt.Sprintf("The consumer %q sets both `mac_address` and `guid`. ", ref)+
				"Supply the one that goes with `type`: "+
				"`mac_address` with `ethernet`, `guid` with `infiniband`.")
		return
	}

	switch n.Type.ValueString() {
	case string(k0rdent.ConsumerNetworkTypeEthernet):
		if guid {
			diags.AddAttributeError(where,
				"A GUID does not identify an Ethernet interface",
				fmt.Sprintf("The consumer %q sets `guid` with `type = \"ethernet\"`. ", ref)+
					"Use `mac_address` to narrow an Ethernet "+
					"selection, or set `type = \"infiniband\"`.")
		}
	case string(k0rdent.ConsumerNetworkTypeInfiniband):
		if mac {
			diags.AddAttributeError(where,
				"An InfiniBand interface has no MAC address",
				fmt.Sprintf("The consumer %q sets `mac_address` with `type = \"infiniband\"`. ", ref)+
					"Use `guid` to narrow an "+
					"InfiniBand selection, or set `type = \"ethernet\"`.")
		}
	}
}

func (r *fileStoreResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *fileStoreResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer guardPlan(ctx, r, fileStoreTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	if req.State.Raw.IsNull() {
		return
	}
	if req.Plan.Raw.IsNull() {
		var prior fileStoreModel
		if diags := req.State.Get(ctx, &prior); !diags.HasError() {
			warnOnDestroyingABoundStore(ctx, prior, &resp.Diagnostics)
		}
		return
	}
	planResume(ctx, req, resp)

	var plan, state fileStoreModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	replacing := len(resp.RequiresReplace) > 0 || !plan.ShareType.Equal(state.ShareType) ||
		(!plan.ID.IsUnknown() && !plan.ID.Equal(state.ID))
	if replacing {
		warnOnDestroyingABoundStore(ctx, state, &resp.Diagnostics)
	} else if lowered(state.CapacityGiB, plan.CapacityGiB) {
		resp.Diagnostics.AddAttributeError(path.Root(nameCapacityGiB),
			"A file store cannot be shrunk",
			fmt.Sprintf("`capacity_gib` goes from %d to %d. Capacity is expand-only: shrinking a "+
				"filesystem that already holds data is not a safe online operation, so the "+
				"platform refuses it.\n\nReleasing capacity means provisioning a smaller store "+
				"and migrating the data. Terraform will not do that for you, and this resource "+
				"deliberately does not replace the store on a shrink, because that would destroy "+
				"the data it holds.",
				state.CapacityGiB.ValueInt64(), plan.CapacityGiB.ValueInt64()))
		return
	}

	verdicts := judgeGrants(grantReportOf(ctx, state.ConsumerStatus, &resp.Diagnostics),
		configuredRefs(plan.Consumers), readRefused(ctx, req.Private))
	resp.Diagnostics.Append(verdicts.planDiagnostics(replacing)...)
	// An unknown `consumer_status` makes the plan an update, so the apply refuses it.
	if len(verdicts.ungrantable) > 0 {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("consumer_status"),
			types.MapUnknown(fileStoreConsumerStatusType()))...)
		return
	}

	if len(verdicts.resend) > 0 {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("etag"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("consumer_status"),
			types.MapUnknown(fileStoreConsumerStatusType()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("export_locations"),
			types.ListUnknown(fileStoreExportLocationType()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("preferred_export_location"),
			types.ObjectUnknown(preferredExportType().AttrTypes))...)
	} else if sameButOptIn(req.Plan.Raw, req.State.Raw) {
		return
	}
	// After the re-send above, so it sees that as a change.
	planSettledState(ctx, fileStoreStates.settle, req, resp)
}

func (r *fileStoreResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var plan fileStoreModel
	ctx, cancel, target, ok := beginScoped(ctx, req.Plan.Get, timeouts.Value.Create, &resp.Diagnostics, r.meta, fileStoreStates, &plan)
	if !ok {
		return
	}
	defer cancel()

	key, ok := checkedCreateKey(plan.ID, false, fileStoreKind, &resp.Diagnostics)
	if !ok {
		return
	}
	body := k0rdent.FileStoreCreateRequest{
		Id:          &key.id,
		ShareType:   plan.ShareType.ValueString(),
		CapacityGiB: plan.CapacityGiB.ValueInt64(),
		Consumers:   consumersRequest(consumersOf(ctx, plan.Consumers, &resp.Diagnostics)),
	}
	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	body.DisplayName, body.Description = md.DisplayName, md.Description

	create := convergingCreate{
		key: key, kind: fileStoreKind, what: "create the file store",
		resourceName: ResourceName(fileStoreResourceSuffix),
		importID:     scopedImportID(target),
		send: func(ctx context.Context) createAnswer {
			response, err := r.meta.Client.CreateFileStoreWithResponse(ctx, target.region, target.project, body)
			return createAnswerFrom(response, err, func(created *k0rdent.FileStore) (string, string) {
				return created.Id, uidOf(created.Uid)
			})
		},
		lookup: func(ctx context.Context, id string) createLookup {
			return lookupCreate(ctx, r.reader(target, id), func(found *k0rdent.FileStore) (string, string) {
				return "", uidOf(found.Uid)
			})
		},
		timeoutID: timeoutMetadataID("fileStoreId"),
	}
	state, ok := createFinish[fileStoreModel]{
		operation: "createFileStore", target: target,
		wait: func(ctx context.Context, id string) error {
			return r.waitForSettled(ctx, target, id, "the file store to finish provisioning")
		},
		read: func(ctx context.Context, id string) (fileStoreModel, bool, diag.Diagnostics) {
			return r.read(ctx, target, id, plan)
		},
	}.run(ctx, create, req.Plan, &resp.State, resp.Private, &resp.Diagnostics)
	if !ok {
		return
	}
	warnOnConsumerFailures(ctx, state, &resp.Diagnostics)
}

func (r *fileStoreResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	r.ops().Read(ctx, req, resp)
}

func (r *fileStoreResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	o := r.ops()
	update, ok := beginScopedUpdate(ctx, o, req, resp, "the file store to finish provisioning")
	if !ok {
		return
	}
	defer update.cancel()
	ctx, plan, state, target := update.ctx, update.plan, update.prior, update.target
	id := state.ID.ValueString()
	md, metadataChanged := update.metadata, update.changed
	grants, ok := planGrantChange(ctx, plan, state, req.Private, &resp.Diagnostics)
	if !ok {
		return
	}
	if grants.sends() && !r.grantsStillAllowed(ctx, target, id, plan, grants, &resp.Diagnostics) {
		return
	}
	restChanged := metadataChanged || !plan.CapacityGiB.Equal(state.CapacityGiB)

	if !grants.sends() && !restChanged {
		state.Timeouts = plan.Timeouts
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}

	body := updateRequest(ctx, plan, state, md, grants.sends(), &resp.Diagnostics)
	applied := r.patch(ctx, fileStorePatch{
		target: target, id: id, body: body, grants: grants,
		restChanged: restChanged, prior: state, private: resp.Private,
	}, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.recordUpdate(ctx, target, plan, state, applied, resp)
}

func updateRequest(ctx context.Context, plan, state fileStoreModel, md metadataFields, sendConsumers bool, diags *diag.Diagnostics) k0rdent.FileStoreUpdateRequest {
	capacity := plan.CapacityGiB.ValueInt64()
	body := k0rdent.FileStoreUpdateRequest{
		DisplayName: md.DisplayName,
		Description: md.Description,
		CapacityGiB: &capacity,
		Etag:        optionalString(state.Etag),
	}
	if !sendConsumers {
		return body
	}
	body.Consumers = consumersRequest(consumersOf(ctx, plan.Consumers, diags))
	// An absent `consumers` leaves the grants alone, so an empty list is sent to clear them.
	if body.Consumers == nil {
		body.Consumers = &[]k0rdent.Consumer{}
	}
	return body
}

func (r *fileStoreResource) recordUpdate(ctx context.Context, target clusterTarget, plan, state fileStoreModel, applied bool, resp *resource.UpdateResponse) {
	o, what := r.ops(), "the file store to settle"
	if applied {
		if err := o.wait(ctx, target, state, what); err != nil {
			addWaitError(&resp.Diagnostics, "The file store did not settle after the change", err)
			return
		}
	}
	if next, ok := o.readBack(ctx, target, plan, state, what, "The file store did not settle after the change", resp); ok {
		warnOnConsumerFailures(ctx, next, &resp.Diagnostics)
	}
}

func (r *fileStoreResource) ops() scopedOps[fileStoreModel, k0rdent.FileStore] {
	return scopedOps[fileStoreModel, k0rdent.FileStore]{
		meta: r.meta, states: fileStoreStates,
		reader: func(t clusterTarget, at fileStoreModel) stateRead[k0rdent.FileStore] {
			return r.reader(t, at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior fileStoreModel) (fileStoreModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.ID.ValueString(), prior)
		},
	}
}

func (m fileStoreModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.uid, m.State, m.Timeouts}
}

type grantChange struct {
	report     grantReport
	refusals   refusedResends
	drifted    []string
	changed    bool
	configured []string
}

func planGrantChange(ctx context.Context, plan, state fileStoreModel, private privateState, diags *diag.Diagnostics) (grantChange, bool) {
	g := grantChange{
		report:     grantReportOf(ctx, state.ConsumerStatus, diags),
		refusals:   readRefused(ctx, private),
		changed:    !plan.Consumers.Equal(state.Consumers),
		configured: configuredRefs(plan.Consumers),
	}
	verdicts := judgeGrants(g.report, g.configured, g.refusals)
	if refusal := verdicts.ungrantableErrors(); refusal.HasError() {
		diags.Append(refusal...)
		return g, false
	}
	g.drifted = verdicts.resend
	return g, true
}

func (r *fileStoreResource) grantsStillAllowed(ctx context.Context, target clusterTarget, id string, plan fileStoreModel, g grantChange, diags *diag.Diagnostics) bool {
	live, found, d := r.read(ctx, target, id, plan)
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	if !found {
		return true
	}
	report := grantReportOf(ctx, live.ConsumerStatus, diags)
	diags.Append(judgeGrants(report, configuredRefs(plan.Consumers), g.refusals).ungrantableErrors()...)
	return !diags.HasError()
}

func (g grantChange) sends() bool { return g.changed || len(g.drifted) > 0 }

func (g grantChange) driftOnly() bool { return !g.changed && len(g.drifted) > 0 }

type fileStorePatch struct {
	target      clusterTarget
	id          string
	body        k0rdent.FileStoreUpdateRequest
	grants      grantChange
	restChanged bool
	prior       fileStoreModel
	private     privateWriter
}

func (r *fileStoreResource) patch(ctx context.Context, p fileStorePatch, diags *diag.Diagnostics) bool {
	updated, sent, err := r.sendUpdate(ctx, p.target, p.id, &p.body, p.grants, p.prior, diags)
	if !sent {
		return false
	}
	if p.grants.driftOnly() && err == nil && updated.StatusCode() == http.StatusUnprocessableEntity {
		return r.patchWithoutResend(ctx, p, updated, diags)
	}
	if len(p.grants.drifted) > 0 {
		p.grants.refusals.forget(p.grants.drifted)
		diags.Append(writeRefused(ctx, p.private, p.grants.refusals)...)
	}
	return updateAccepted(updated, err, diags)
}

func (r *fileStoreResource) sendUpdate(ctx context.Context, target clusterTarget, id string, body *k0rdent.FileStoreUpdateRequest, g grantChange, prior fileStoreModel, diags *diag.Diagnostics) (*k0rdent.UpdateFileStoreResponse, bool, error) {
	var last *k0rdent.FileStore
	read := r.reader(target, id)
	self := dependsOn(fmt.Sprintf("the file store %q", id),
		func(ctx context.Context) (*k0rdent.FileStore, *http.Response, []byte, error) {
			fs, resp, raw, err := read(ctx)
			if err == nil && fs != nil {
				last = fs
			}
			return fs, resp, raw, err
		},
		fileStoreStates.state, string(k0rdent.FileStoreStateCreating))
	busy := newBusyRetry("updateFileStore", r.meta.Wait, self)

	var updated *k0rdent.UpdateFileStoreResponse
	var sendErr error
	resend, refused := false, false
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		if resend {
			if refusal := grantsRefusedBy(ctx, last, prior, g); body.Consumers != nil && refusal.HasError() {
				diags.Append(refusal...)
				refused = true
				return nil, nil, errGrantsRefused
			}
			body.Etag = etagAfterWait(ctx, last, prior, body.Etag)
		}
		resend, last = true, nil
		updated, sendErr = r.meta.Client.UpdateFileStoreWithResponse(ctx, target.region, target.project, id, *body)
		return rawWriteResult(updated, sendErr)
	})
	if waitErr != nil {
		busy.report(diags, "update the file store", updated.HTTPResponse, updated.Body, waitErr)
		return nil, false, nil
	}
	if refused {
		return nil, false, nil
	}
	return updated, true, sendErr
}

var errGrantsRefused = errors.New("a consumer group can no longer be granted")

func grantsRefusedBy(ctx context.Context, last *k0rdent.FileStore, prior fileStoreModel, g grantChange) diag.Diagnostics {
	var diags diag.Diagnostics
	if last == nil {
		return diags
	}
	now, d := fileStoreStateFrom(ctx, *last, prior)
	if d.HasError() {
		return diags
	}
	return judgeGrants(grantReportOf(ctx, now.ConsumerStatus, &d), g.configured, g.refusals).ungrantableErrors()
}

func etagAfterWait(ctx context.Context, fresh *k0rdent.FileStore, prior fileStoreModel, sent *string) *string {
	if fresh == nil || fresh.Etag == nil || sent == nil {
		return sent
	}
	now, diags := fileStoreStateFrom(ctx, *fresh, prior)
	if diags.HasError() {
		return sent
	}
	if !now.DisplayName.Equal(prior.DisplayName) || !now.Description.Equal(prior.Description) ||
		!now.CapacityGiB.Equal(prior.CapacityGiB) || !now.Consumers.Equal(prior.Consumers) {
		tflog.Info(ctx, "the file store changed while the update waited for it, so the update keeps the "+
			"etag state holds and the platform can refuse it as a concurrent edit", map[string]any{nameStore: fresh.Id})
		return sent
	}
	return fresh.Etag
}

func (r *fileStoreResource) patchWithoutResend(ctx context.Context, p fileStorePatch, refused *k0rdent.UpdateFileStoreResponse, diags *diag.Diagnostics) bool {
	if p.restChanged {
		p.body.Consumers = nil
		retried, err := r.meta.Client.UpdateFileStoreWithResponse(ctx, p.target.region, p.target.project, p.id, p.body)
		if !updateAccepted(retried, err, diags) {
			return false
		}
	}
	g := p.grants
	g.refusals.remember(g.report, g.drifted)
	diags.Append(writeRefused(ctx, p.private, g.refusals)...)
	diags.Append(refusedResendWarning(g.drifted, refusalMessage(refused.HTTPResponse, refused.Body))...)
	return p.restChanged
}

func updateAccepted(updated *k0rdent.UpdateFileStoreResponse, err error, diags *diag.Diagnostics) bool {
	if err == nil && updated.JSON200 != nil {
		return true
	}
	httpResp, respBody := updated.HTTPResult()
	addAPIError(diags, "update the file store", httpResp, respBody, err)
	addConcurrentEditHint(httpResp, respBody, diags)
	return false
}

func (r *fileStoreResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state fileStoreModel
	ctx, cancel, target, ok := beginScoped(ctx, req.State.Get, timeouts.Value.Delete, &resp.Diagnostics, r.meta, fileStoreStates, &state)
	if !ok {
		return
	}
	defer cancel()
	id := state.ID.ValueString()
	owned := r.deleteTarget(target, deleteIdentity{id: id, uid: heldUID(ctx, req.Private)})

	live, err := r.awaitDeletable(ctx, owned)
	if err != nil {
		addDeleteError(&resp.Diagnostics, "The file store could not be deleted", err)
		return
	}
	if live == nil {
		return
	}
	if stateString(live.State) == fileStoreStates.deleting {
		tflog.Info(ctx, "the file store is already being deleted, so that delete is waited out rather than sent again",
			map[string]any{"file_store": id})
		fileStoreStates.reportDeleteWait(&resp.Diagnostics,
			fileStoreStates.awaitDeleted(ctx, r.meta.Wait, "the file store to finish deleting", r.reader(target, id)))
		return
	}

	detached := consumersBlockDelete(*live)
	if detached {
		hooks := detachHooks{
			sending: func() { warnOnUnlistedConsumers(ctx, state, *live, &resp.Diagnostics) },
			record:  func(fs k0rdent.FileStore) { recordDetach(ctx, fs, state, &resp.State, &resp.Diagnostics) },
		}
		if !r.detachConsumers(ctx, target, owned, live.CapacityGiB, hooks, &resp.Diagnostics) {
			return
		}
	}

	gone, err := r.deleteOnceIdle(ctx, target, owned)
	if err != nil {
		if !reportFileStoreDelete(&resp.Diagnostics, err) && detached {
			addDetachedNote(id, &resp.Diagnostics)
		}
		return
	}
	if gone {
		return
	}

	fileStoreStates.reportDeleteWait(&resp.Diagnostics,
		fileStoreStates.awaitDeleted(ctx, r.meta.Wait, "the file store to finish deleting", r.reader(target, id)))
}

// The platform checks consumers on an active store alone, and refuses a detach on a failed one.
func consumersBlockDelete(fs k0rdent.FileStore) bool {
	return stateString(fs.State) == string(k0rdent.FileStoreStateActive) && attached(fs)
}

func attached(fs k0rdent.FileStore) bool {
	return fs.Consumers != nil && len(*fs.Consumers) > 0
}

func warnOnUnlistedConsumers(ctx context.Context, state fileStoreModel, fs k0rdent.FileStore, diags *diag.Diagnostics) {
	var unlisted []string
	known := state.Consumers.Elements()
	for _, c := range *fs.Consumers {
		if _, ok := known[c.Ref]; !ok {
			unlisted = append(unlisted, c.Ref)
		}
	}
	if len(unlisted) == 0 {
		return
	}
	sort.Strings(unlisted)
	tflog.Info(ctx, "detaching consumers state did not list", map[string]any{nameStore: state.ID.ValueString()})
	diags.AddWarning("Detaching consumers this configuration did not list", redactDiagnosticText(fmt.Sprintf(
		"The platform lists consumers on %s that state did not, so the plan could not name them. "+
			"They lose access to the store along with the rest:\n\n  %s",
		state.ID.ValueString(), strings.Join(unlisted, "\n  "))))
}

// It only warns: an error would fail a destroy whose DELETE then goes through.
func recordDetach(ctx context.Context, fs k0rdent.FileStore, prior fileStoreModel, st *tfsdk.State, diags *diag.Diagnostics) {
	next, d := fileStoreStateFrom(ctx, fs, prior)
	if !d.HasError() {
		d.Append(st.Set(ctx, &next)...)
	}
	if !d.HasError() {
		diags.Append(d...)
		return
	}
	var reasons []string
	for _, e := range d.Errors() {
		reasons = append(reasons, e.Summary()+": "+e.Detail())
	}
	tflog.Warn(ctx, "could not record the file store's detach in state", map[string]any{nameStore: fs.Id})
	diags.AddWarning("Could not record the detach in state", redactDiagnosticText(fmt.Sprintf(
		"The platform accepted the detach of every consumer from %s, but writing that to state "+
			"failed, so if the destroy stops before the store is gone, state may still list them. "+
			"The destroy carries on.\n\n%s", fs.Id, strings.Join(reasons, "\n"))))
}

func reportFileStoreDelete(diags *diag.Diagnostics, err error) (dropped bool) {
	var another anotherObject
	if !errors.As(err, &another) && deleteLeftUnanswered(err) {
		addUnansweredDelete(diags, fileStoreStates.name, err)
		return false
	}
	return addDeleteError(diags, "Could not delete the file store", err)
}

func addDetachedNote(id string, diags *diag.Diagnostics) {
	diags.AddWarning("The file store's consumers were detached", redactDiagnosticText(fmt.Sprintf(
		"The destroy detached every consumer from %s before the step that failed, so they have "+
			"lost access to it, and state records that. Running the destroy again carries on from "+
			"here. Running `terraform apply` instead grants the configured consumers again.", id)))
}

func (r *fileStoreResource) deleteTarget(target clusterTarget, identity deleteIdentity) deleteTarget[k0rdent.FileStore] {
	return fileStoreStates.deleteTarget(identity, r.reader(target, identity.id))
}

func (r *fileStoreResource) deleteOnceIdle(ctx context.Context, target clusterTarget, owned deleteTarget[k0rdent.FileStore]) (bool, error) {
	var gone bool
	// Never `force=true`: it drops the record and leaves the backing data orphaned.
	err := awaitAdmitted(ctx, r.meta.Wait, "the file store to accept the delete",
		func(ctx context.Context) (*http.Response, []byte, error) {
			return owned.checkThenDelete(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
				return rawWriteResult(r.meta.Client.DeleteFileStoreWithResponse(ctx, target.region, target.project, owned.identity.id,
					&k0rdent.DeleteFileStoreParams{}))
			})
		},
		func(ctx context.Context, resp *http.Response, body []byte) (bool, *k0rdent.APIError, error) {
			switch {
			case isNotFound(resp, body):
				gone = true
				return true, nil, nil
			case resp != nil && resp.StatusCode < 300:
				return true, nil, nil
			}
			checked := k0rdent.CheckResponse(resp, body)
			if gatewayOrDrop(resp, nil) {
				return false, nil, unansweredDelete{checked}
			}
			var refusal *k0rdent.APIError
			if !errors.As(checked, &refusal) || !refusal.HasReason("CONFLICT_IN_USE") {
				return false, nil, checked
			}
			live, vanished, readErr := owned.current(ctx)
			switch {
			case vanished:
				gone = true
				return true, nil, nil
			case readErr != nil && owned.identity.uid != "":
				return false, nil, readErr
			case live == nil:
				return false, nil, checked
			case stateString(live.State) == fileStoreStates.deleting:
				return true, nil, nil
			case stateString(live.State) == string(k0rdent.FileStoreStateActive) && !attached(*live):
				return false, refusal, nil
			}
			return false, nil, checked
		})
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return true, nil
	case errors.Is(err, errDeleteUnderWay):
		return false, nil
	}
	return gone, err
}

func (r *fileStoreResource) awaitDeletable(ctx context.Context, owned deleteTarget[k0rdent.FileStore]) (*k0rdent.FileStore, error) {
	var live *k0rdent.FileStore
	err := waitFor(ctx, r.meta.Wait, "the file store to finish provisioning before it is deleted", func(ctx context.Context) (bool, error) {
		var gone bool
		var err error
		live, gone, err = owned.current(ctx)
		if live == nil {
			return gone, err
		}
		return stateString(live.State) != string(k0rdent.FileStoreStateCreating), nil
	})
	return live, err
}

type detachHooks struct {
	sending func()
	record  func(k0rdent.FileStore)
}

func (r *fileStoreResource) detachConsumers(ctx context.Context, target clusterTarget, owned deleteTarget[k0rdent.FileStore], capacity int64, hooks detachHooks, diags *diag.Diagnostics) bool {
	const action = "detach the file store's consumers before deleting it"
	// The contract wants an updatable field, so capacity goes unchanged. No etag: a stale one would refuse an approved destroy.
	id := owned.identity.id
	busy := newBusyRetry("updateFileStore", r.meta.Wait, dependsOn(fmt.Sprintf("the file store %q", id),
		owned.read, fileStoreStates.state, string(k0rdent.FileStoreStateCreating)))
	var detached *k0rdent.UpdateFileStoreResponse
	var err error
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		if err = owned.verify(ctx); err != nil {
			return nil, nil, err
		}
		if hooks.sending != nil {
			hooks.sending()
			hooks.sending = nil
		}
		detached, err = r.meta.Client.UpdateFileStoreWithResponse(owned.withConfirmation(ctx), target.region, target.project, id,
			k0rdent.FileStoreUpdateRequest{
				CapacityGiB: &capacity,
				Consumers:   &[]k0rdent.Consumer{},
			})
		return rawWriteResult(detached, err)
	})
	var another anotherObject
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return true
	case errors.As(err, &another):
		another.report(diags)
		return false
	case waitErr != nil:
		busy.report(diags, action, detached.HTTPResponse, detached.Body, waitErr)
		return false
	case err != nil:
		addAPIError(diags, action, nil, nil, err)
		return false
	case isNotFound(detached.HTTPResponse, detached.Body):
		return true
	case detached.JSON200 == nil:
		addAPIError(diags, action,
			detached.HTTPResponse, detached.Body, nil)
		addConcurrentEditHint(detached.HTTPResponse, detached.Body, diags)
		return false
	}
	if hooks.record != nil {
		hooks.record(*detached.JSON200)
	}

	err = waitFor(ctx, r.meta.Wait, "the file store's consumers to be detached", func(ctx context.Context) (bool, error) {
		got, gone, readErr := owned.current(ctx)
		if got == nil {
			return gone, readErr
		}
		if hooks.record != nil {
			hooks.record(*got)
		}
		return detachSettled(*got), nil
	})
	if err != nil {
		if !addDeleteError(diags, "The file store's consumers did not finish detaching before the delete", err) {
			addDetachedNote(id, diags)
		}
		return false
	}
	return true
}

// A failed store, or an active one whose last change failed, keeps `reconciling` true for good.
func detachSettled(fs k0rdent.FileStore) bool {
	if attached(fs) {
		return false
	}
	if fs.Reconciling == nil || !*fs.Reconciling {
		return true
	}
	return lastChangeFailed(fs) && !revoking(fs)
}

func lastChangeFailed(fs k0rdent.FileStore) bool {
	return stateString(fs.State) == string(k0rdent.FileStoreStateFailed) ||
		stateString(fs.StateReason) != "" || deref(fs.StateMessage) != "" || deref(fs.StatusReason) != ""
}

func revoking(fs k0rdent.FileStore) bool {
	if fs.ConsumerStatus == nil {
		return false
	}
	for _, cs := range *fs.ConsumerStatus {
		if stateString(cs.State) == string(k0rdent.FileStoreConsumerStatusStateDeleting) {
			return true
		}
	}
	return false
}

func (r *fileStoreResource) read(ctx context.Context, target clusterTarget, id string, prior fileStoreModel) (fileStoreModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, fileStoreKind, r.reader(target, id))
	if got == nil {
		return fileStoreModel{}, false, diags
	}
	out, d := fileStoreStateFrom(ctx, *got, prior)
	diags.Append(d...)
	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *fileStoreResource) waitForSettled(ctx context.Context, target clusterTarget, id, what string) error {
	return fileStoreStates.awaitSettled(ctx, r.meta.Wait, what, r.reader(target, id))
}

func (r *fileStoreResource) reader(target clusterTarget, id string) stateRead[k0rdent.FileStore] {
	return func(ctx context.Context) (*k0rdent.FileStore, *http.Response, []byte, error) {
		return readJSON200(r.meta.Client.GetFileStoreWithResponse(ctx, target.region, target.project, id))
	}
}

func (r *fileStoreResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	found, ok := readPlanned(ctx, r.meta, plan, fileStoreKind, fileStoreResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, _, _, err := r.reader(target, id)(ctx)
		if got == nil {
			return "", false, err
		}
		return stateString(got.State), true, nil
	})
	if ok {
		found.warnImport(diags, scopedImportID(found.target)(found.id))
	}
}

var fileStoreStates = stateKind[k0rdent.FileStore]{
	name:     fileStoreKind,
	resource: fileStoreResourceSuffix,
	uid:      func(fs k0rdent.FileStore) string { return uidOf(fs.Uid) },
	deleting: string(k0rdent.FileStoreStateDeleting),
	state: func(fs k0rdent.FileStore) (string, bool) {
		return stateString(fs.State), stateString(fs.State) != ""
	},
	detail: func(fs k0rdent.FileStore) string {
		return stateDetail(fs.StateMessage, stateString(fs.StateReason))
	},
	ready: fileStoreApplied,
	settle: stateTable{
		missing: stateRule{verdict: unrecognised},
		states: map[string]stateRule{
			string(k0rdent.FileStoreStateActive):   {verdict: settledOnceReady},
			string(k0rdent.FileStoreStateCreating): {verdict: keepWaiting},
			string(k0rdent.FileStoreStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.FileStoreStateDeleting): {
				verdict: failsTerminally, detail: true,
				says: "the platform reports %s as %s, so it is being torn down and will not become active",
			},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: unrecognised},
		states: map[string]stateRule{
			string(k0rdent.FileStoreStateDeleting): {verdict: keepWaiting},
			string(k0rdent.FileStoreStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.FileStoreStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.FileStoreStateCreating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

func fileStoreApplied(fs k0rdent.FileStore) (bool, error) {
	if reason := stateString(fs.StateReason); reason != "" || deref(fs.StateMessage) != "" ||
		deref(fs.StatusReason) != "" {
		return false, fmt.Errorf("a change to the file store failed, and the store stays active%s",
			stateDetail(fs.StateMessage, reason))
	}
	// A failed consumer can hold `reconciling` true for good, so it ends the wait and is warned about.
	grantFailed := false
	if fs.ConsumerStatus != nil {
		for _, cs := range *fs.ConsumerStatus {
			switch stateString(cs.State) {
			case string(k0rdent.FileStoreConsumerStatusStateCreating),
				string(k0rdent.FileStoreConsumerStatusStateDeleting):
				return false, nil
			case string(k0rdent.FileStoreConsumerStatusStateFailed):
				grantFailed = true
			}
		}
	}
	return grantFailed || fs.Reconciling == nil || !*fs.Reconciling, nil
}

func addConcurrentEditHint(resp *http.Response, body []byte, diags *diag.Diagnostics) {
	var apiErr *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(resp, body), &apiErr) {
		return
	}
	if !apiErr.HasReason("CONFLICT_VERSION") {
		return
	}
	diags.AddWarning(
		"The file store was changed by something else",
		"The update carried the revision this provider last read and the platform has a newer "+
			"one, so the change was refused rather than clobbering whatever else wrote to the "+
			"store. Run `terraform refresh`, check what changed, then apply again.",
	)
}

func fileStoreStateFrom(ctx context.Context, fs k0rdent.FileStore, prior fileStoreModel) (fileStoreModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	md := prior.metadata().read(metadataAnswer{DisplayName: fs.DisplayName, Description: fs.Description})
	out := fileStoreModel{
		ID:          types.StringValue(fs.Id),
		Region:      prior.Region,
		Project:     prior.Project,
		Timeouts:    prior.Timeouts,
		ShareType:   types.StringValue(fs.ShareType),
		CapacityGiB: types.Int64Value(fs.CapacityGiB),
		DisplayName: md.DisplayName,
		Description: md.Description,
		State:       enumOrNull(fs.State),
		Etag:        stringOrNull(fs.Etag),
		SelfLink:    stringOrNull(fs.SelfLink),
	}
	out.Consumers = fileStoreConsumersFrom(ctx, derefOrNil(fs.Consumers), prior.Consumers, &diags)
	out.ConsumerStatus = fileStoreStatusesFrom(ctx, fs, &diags)
	out.ExportLocations, out.PreferredExport = fileStoreExportsFrom(ctx, derefOrNil(fs.ExportLocations), &diags)
	return out, diags
}

func fileStoreConsumersFrom(ctx context.Context, listed []k0rdent.Consumer, prior types.Map, diags *diag.Diagnostics) types.Map {
	// The API answers an empty list for omitted and empty input alike, so a null stays null.
	if len(listed) == 0 && prior.IsNull() {
		return types.MapNull(fileStoreConsumerType())
	}
	grants := make(map[string]fileStoreConsumerModel, len(listed))
	for _, c := range listed {
		grants[c.Ref] = fileStoreConsumerFrom(c)
	}
	out, d := types.MapValueFrom(ctx, fileStoreConsumerType(), grants)
	diags.Append(d...)
	return out
}

func fileStoreConsumerFrom(c k0rdent.Consumer) fileStoreConsumerModel {
	// The platform can omit its defaults, `ipAddress` and `rw`.
	out := fileStoreConsumerModel{
		Type:        types.StringValue(string(k0rdent.ConsumerTypeIpAddress)),
		AccessLevel: types.StringValue(string(k0rdent.ConsumerAccessLevelRw)),
		MountPath:   stringOrNull(c.MountPath),
	}
	if c.Type != nil {
		out.Type = enumOrNull(c.Type)
	}
	if c.AccessLevel != nil {
		out.AccessLevel = enumOrNull(c.AccessLevel)
	}
	if c.Network != nil {
		out.Network = &fileStoreConsumerNetworkModel{
			Type:       types.StringValue(string(c.Network.Type)),
			MacAddress: stringOrNull(c.Network.MacAddress),
			GUID:       stringOrNull(c.Network.Guid),
		}
	}
	return out
}

func fileStoreStatusesFrom(ctx context.Context, fs k0rdent.FileStore, diags *diag.Diagnostics) types.Map {
	statuses := make(map[string]fileStoreConsumerStatusModel)
	for _, cs := range derefOrNil(fs.ConsumerStatus) {
		ref := deref(cs.Ref)
		if ref == "" {
			continue
		}
		addresses, d := stringSetOrNull(ctx, cs.ResolvedAddresses)
		diags.Append(d...)
		statuses[ref] = fileStoreConsumerStatusModel{
			State:             enumOrNull(cs.State),
			StateReason:       enumOrNull(cs.StateReason),
			ResolvedAddresses: addresses,
		}
	}
	out, d := types.MapValueFrom(ctx, fileStoreConsumerStatusType(), statuses)
	diags.Append(d...)
	return out
}

func fileStoreExportsFrom(ctx context.Context, exports []k0rdent.ExportLocation, diags *diag.Diagnostics) (types.List, types.Object) {
	locations := make([]fileStoreExportLocationModel, 0, len(exports))
	for _, e := range exports {
		locations = append(locations, fileStoreExportLocationModel{
			Path:      stringOrNull(e.Path),
			Server:    stringOrNull(e.Server),
			Protocol:  enumOrNull(e.Protocol),
			Options:   stringOrNull(e.Options),
			Preferred: boolOrNull(e.Preferred),
			AdminOnly: boolOrNull(e.AdminOnly),
		})
	}
	sort.SliceStable(locations, func(i, j int) bool {
		a, b := locations[i], locations[j]
		if a.Server.ValueString() != b.Server.ValueString() {
			return a.Server.ValueString() < b.Server.ValueString()
		}
		return a.Path.ValueString() < b.Path.ValueString()
	})
	out, d := types.ListValueFrom(ctx, fileStoreExportLocationType(), locations)
	diags.Append(d...)
	preferred, d := fileStorePreferredExport(locations)
	diags.Append(d...)
	return out, preferred
}

func fileStorePreferredExport(locations []fileStoreExportLocationModel) (types.Object, diag.Diagnostics) {
	attributes := preferredExportType().AttrTypes
	for _, location := range locations {
		if location.Preferred.ValueBool() && !location.AdminOnly.ValueBool() {
			return types.ObjectValue(attributes, map[string]attr.Value{
				"path": location.Path, nameServer: location.Server, nameProtocol: location.Protocol, nameOptions: location.Options,
			})
		}
	}
	return types.ObjectNull(attributes), nil
}

func grantableIPv4(ref string) bool {
	addr, err := netip.ParseAddr(ref)
	if err != nil || !addr.Is4() {
		return false
	}
	return !addr.IsUnspecified() && !addr.IsLoopback() && !addr.IsMulticast() &&
		!addr.IsLinkLocalUnicast() && addr != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}
