package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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
	watch := r.meta.fileStoreScope().Client.WatchFileStore(target.region, target.project, id, heldUID(ctx, req.Private))
	patch := fileStorePatch{
		target: target, id: id, grants: grants, prior: state, private: resp.Private, watch: watch,
	}
	if grants.sends() && !patch.grantsStillAllowed(ctx, &resp.Diagnostics) {
		return
	}
	patch.restChanged = metadataChanged || !plan.CapacityGiB.Equal(state.CapacityGiB)

	if !grants.sends() && !patch.restChanged {
		state.Timeouts = plan.Timeouts
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}

	patch.body = updateRequest(ctx, plan, state, md, grants.sends(), &resp.Diagnostics)
	applied := r.patch(ctx, patch, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	r.recordUpdate(ctx, target, plan, state, applied, resp)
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

func newFileStoreResource() resource.Resource {
	r := &fileStoreResource{}
	r.kind = r.ops
	return r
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
