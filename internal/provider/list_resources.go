package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/list"
	listschema "github.com/hashicorp/terraform-plugin-framework/list/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type listedObject struct {
	identity map[string]string
	display  string
}

type listSpec struct {
	suffix      string
	newResource func() resource.Resource
	description string
	attributes  map[string]listschema.Attribute
	find        func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject
	validate    func(config listConfig, diags *diag.Diagnostics)
}

type listResource struct {
	spec listSpec
	meta *Meta
}

var (
	_ list.ListResourceWithConfigure      = (*listResource)(nil)
	_ list.ListResourceWithValidateConfig = (*listResource)(nil)
)

func (l *listResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(l.spec.suffix)
}

func (l *listResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	l.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (l *listResource) ListResourceConfigSchema(_ context.Context, _ list.ListResourceSchemaRequest, resp *list.ListResourceSchemaResponse) {
	attrs := make(map[string]listschema.Attribute, len(l.spec.attributes))
	for name, a := range l.spec.attributes {
		attrs[name] = a
	}
	resp.Schema = listschema.Schema{
		MarkdownDescription: fmt.Sprintf("Finds every `%s` a `terraform query` can adopt, by its "+
			"identity. With `include_resource = true`, or under `-generate-config-out`, each result also "+
			"carries the object as an import of that identity would read it, so the generated "+
			"configuration is what an import plans against. Terraform 1.14 and later.\n\n",
			ResourceName(l.spec.suffix)) + l.spec.description,
		Attributes: attrs,
	}
	documentListSchema(&resp.Schema)
}

func (l *listResource) ValidateListResourceConfig(_ context.Context, req list.ValidateConfigRequest, resp *list.ValidateConfigResponse) {
	l.validate(listConfig{config: req.Config}, &resp.Diagnostics)
}

func (l *listResource) validate(config listConfig, diags *diag.Diagnostics) {
	if l.spec.validate != nil {
		l.spec.validate(config, diags)
	}
}

func (l *listResource) List(ctx context.Context, req list.ListRequest, stream *list.ListResultsStream) {
	var diags diag.Diagnostics
	if !providerConfigured(l.meta, &diags) {
		stream.Results = list.ListResultsStreamDiagnostics(diags)
		return
	}
	config := listConfig{config: req.Config}
	l.validate(config, &diags)
	if diags.HasError() {
		stream.Results = list.ListResultsStreamDiagnostics(diags)
		return
	}
	found := l.spec.find(ctx, l.meta, config, &diags)
	if diags.HasError() {
		stream.Results = list.ListResultsStreamDiagnostics(diags)
		return
	}
	sortListed(found)

	stream.Results = func(push func(list.ListResult) bool) {
		l.emitResults(ctx, req, found, diags, push)
	}
}

func (l *listResource) emitResults(ctx context.Context, req list.ListRequest, found []listedObject, diags diag.Diagnostics, push func(list.ListResult) bool) {
	if len(diags) > 0 && !push(list.ListResult{Diagnostics: diags}) {
		return
	}
	sent := int64(0)
	for i, obj := range found {
		if req.Limit > 0 && sent == req.Limit {
			push(list.ListResult{Diagnostics: limitReached(req.Limit, len(found)-i)})
			return
		}
		result, outcome := l.result(ctx, req, obj)
		if outcome == resultGone {
			continue
		}
		if !push(result) || result.Diagnostics.HasError() {
			return
		}
		if outcome == resultFound {
			sent++
		}
	}
}

func limitReached(limit int64, left int) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.AddWarning(fmt.Sprintf("Stopped at the limit of %d", limit),
		fmt.Sprintf("%d more found objects weren't returned. Raise `limit` in the list block, or narrow "+
			"its `config`, to see them.", left))
	return diags
}

type resultOutcome int

const (
	resultFound resultOutcome = iota
	resultGone
	resultUnread
)

func (l *listResource) result(ctx context.Context, req list.ListRequest, obj listedObject) (list.ListResult, resultOutcome) {
	result := req.NewListResult(ctx)
	result.DisplayName = obj.display
	for _, name := range sortedKeys(obj.identity) {
		result.Diagnostics.Append(result.Identity.SetAttribute(ctx, path.Root(name), obj.identity[name])...)
	}
	if !req.IncludeResource || result.Diagnostics.HasError() {
		return result, resultFound
	}
	state, identity, diags := l.importAndRead(ctx, req, result.Identity)
	if diags.HasError() {
		var unread diag.Diagnostics
		var why []string
		for _, d := range diags.Errors() {
			why = append(why, d.Summary()+": "+d.Detail())
		}
		unread.AddWarning(fmt.Sprintf("%s was left out", obj.display),
			fmt.Sprintf("Reading %s %s failed, so it's not in the results:\n\n%s",
				ResourceName(l.spec.suffix), obj.display, strings.Join(why, "\n\n")))
		return list.ListResult{Diagnostics: unread}, resultUnread
	}
	result.Diagnostics.Append(diags...)
	if state.Raw.IsNull() {
		return result, resultGone
	}
	result.Resource = &tfsdk.Resource{Raw: state.Raw, Schema: state.Schema}
	if identity != nil && !identity.Raw.IsNull() {
		result.Identity = identity
	}
	return result, resultFound
}

// List results pass nil private state to ImportState and Read.
func (l *listResource) importAndRead(ctx context.Context, req list.ListRequest, identity *tfsdk.ResourceIdentity) (tfsdk.State, *tfsdk.ResourceIdentity, diag.Diagnostics) {
	var diags diag.Diagnostics
	r := l.spec.newResource()
	if c, ok := r.(resource.ResourceWithConfigure); ok {
		var resp resource.ConfigureResponse
		c.Configure(ctx, resource.ConfigureRequest{ProviderData: l.meta}, &resp)
		diags.Append(resp.Diagnostics...)
	}
	importer, ok := r.(resource.ResourceWithImportState)
	if !ok {
		diags.AddError("This resource has no import",
			fmt.Sprintf("%s can't be read for a list result. This is always a bug in the provider.", ResourceName(l.spec.suffix)))
	}
	if diags.HasError() {
		return tfsdk.State{}, nil, diags
	}

	empty := tfsdk.State{Raw: tftypes.NewValue(req.ResourceSchema.Type().TerraformType(ctx), nil), Schema: req.ResourceSchema}
	imported := resource.ImportStateResponse{State: empty, Identity: copyIdentity(identity)}
	importer.ImportState(ctx, resource.ImportStateRequest{Identity: copyIdentity(identity)}, &imported)
	diags.Append(imported.Diagnostics.Errors()...)
	if diags.HasError() {
		return tfsdk.State{}, nil, diags
	}

	read := resource.ReadResponse{
		State:    tfsdk.State{Raw: imported.State.Raw.Copy(), Schema: imported.State.Schema},
		Identity: copyIdentity(imported.Identity),
	}
	r.Read(ctx, resource.ReadRequest{
		State:    imported.State,
		Identity: copyIdentity(imported.Identity),
	}, &read)
	diags.Append(read.Diagnostics...)
	return read.State, read.Identity, diags
}

func copyIdentity(identity *tfsdk.ResourceIdentity) *tfsdk.ResourceIdentity {
	if identity == nil {
		return nil
	}
	return &tfsdk.ResourceIdentity{Raw: identity.Raw.Copy(), Schema: identity.Schema}
}

func sortListed(found []listedObject) {
	key := func(o listedObject) string {
		parts := make([]string, 0, len(o.identity))
		for _, name := range sortedKeys(o.identity) {
			parts = append(parts, o.identity[name])
		}
		return strings.Join(parts, "/")
	}
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].display != found[j].display {
			return found[i].display < found[j].display
		}
		return key(found[i]) < key(found[j])
	})
}

func displayName(display *string, id string) string {
	// Escaping newline and tab keeps each terminal result on one line.
	d, id := oneLine(strings.TrimSpace(deref(display))), oneLine(id)
	if d == "" || d == id {
		return id
	}
	return fmt.Sprintf("%s (%s)", d, id)
}

type listConfig struct{ config tfsdk.Config }

func (c listConfig) str(name string, diags *diag.Diagnostics) types.String {
	var v types.String
	if c.config.Raw.IsNull() {
		return types.StringNull()
	}
	diags.Append(c.config.GetAttribute(context.Background(), path.Root(name), &v)...)
	return v
}

func (c listConfig) flag(name string, diags *diag.Diagnostics) bool {
	var v types.Bool
	if c.config.Raw.IsNull() {
		return false
	}
	diags.Append(c.config.GetAttribute(context.Background(), path.Root(name), &v)...)
	return v.ValueBool()
}

func listRegionAttribute() listschema.StringAttribute {
	return listschema.StringAttribute{
		Optional:            true,
		MarkdownDescription: "Region to search. Defaults to the provider's `region`.",
		Validators:          []validator.String{urlSafeIdentifier},
	}
}

func listProjectAttribute() listschema.StringAttribute {
	return listschema.StringAttribute{
		Optional:            true,
		MarkdownDescription: "Project to search. Defaults to the provider's `project`.",
		Validators:          []validator.String{urlSafeIdentifier},
	}
}

func listPlatformOwnedAttribute(what, marker string) listschema.BoolAttribute {
	return listschema.BoolAttribute{
		Optional: true,
		MarkdownDescription: fmt.Sprintf("Also find the %s the platform made for itself, the ones with "+
			"`%s` set. Left out or `false`, they're skipped: a managed resource refuses to change one, "+
			"so adopting it adds configuration that can never be applied.", what, marker),
	}
}

func scopedAttributes(extra map[string]listschema.Attribute) map[string]listschema.Attribute {
	attrs := map[string]listschema.Attribute{
		nameRegion:  listRegionAttribute(),
		nameProject: listProjectAttribute(),
	}
	for name, a := range extra {
		attrs[name] = a
	}
	return attrs
}

func listScope(meta *Meta, config listConfig, diags *diag.Diagnostics) (clusterTarget, bool) {
	region, project := config.str(nameRegion, diags), config.str(nameProject, diags)
	if diags.HasError() {
		return clusterTarget{}, false
	}
	return resolveScope(meta, region, project, diags)
}

func scopedIdentity(target clusterTarget, key, id string, parents ...string) map[string]string {
	out := map[string]string{nameRegion: target.region, nameProject: target.project, key: id}
	for i := 0; i+1 < len(parents); i += 2 {
		out[parents[i]] = parents[i+1]
	}
	return out
}
