package provider

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func decodeModel[M any](ctx context.Context, get func(context.Context, any) diag.Diagnostics, diags *diag.Diagnostics) M {
	var model M
	diags.Append(get(ctx, &model)...)
	return model
}

func decodeChange[M any](ctx context.Context, plan tfsdk.Plan, state tfsdk.State, diags *diag.Diagnostics) (M, M) {
	next := decodeModel[M](ctx, plan.Get, diags)
	prior := decodeModel[M](ctx, state.Get, diags)
	return next, prior
}

func optionalString(v types.String) *string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return v.ValueStringPointer()
}

func stringOrNull(p *string) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(*p)
}

// Use only for read-only fields, since a configured empty string would read back as null.
func textOrNull(p *string) types.String {
	if p == nil || *p == "" {
		return types.StringNull()
	}
	return types.StringValue(*p)
}

func optionalStringMap(ctx context.Context, v types.Map) (*map[string]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if v.IsNull() || v.IsUnknown() {
		return nil, diags
	}
	out := map[string]string{}
	diags.Append(v.ElementsAs(ctx, &out, false)...)
	if diags.HasError() {
		return nil, diags
	}
	return &out, diags
}

type resourceConfig struct{ meta *Meta }

func (r *resourceConfig) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (r *resourceConfig) providerMeta() *Meta { return r.meta }

func configureMeta(providerData any, diags *diag.Diagnostics) *Meta {
	if providerData == nil {
		return nil
	}
	meta, ok := providerData.(*Meta)
	if !ok {
		diags.AddError(
			"Unexpected provider data",
			fmt.Sprintf("Expected *provider.Meta, got %T. This is always a bug in the provider.", providerData),
		)
		return nil
	}
	return meta
}

func providerConfigured(meta *Meta, diags *diag.Diagnostics) bool {
	if meta != nil {
		return true
	}
	diags.AddError(
		"The provider was not configured",
		"This was called before the provider's configuration was applied, so there is no "+
			"client to send the request with. This is always a bug in the provider.",
	)
	return false
}

func importID(raw, resourceName string) (id, region, project string, diags diag.Diagnostics) {
	id = strings.TrimSpace(raw)
	parts, counted, empty := splitImportID(id, 1, 3)
	switch {
	case !counted:
		diags.AddError(
			"Unrecognised import id",
			fmt.Sprintf("Got %q. Import %s as <id> or <region>/<project>/<id>.",
				id, resourceName),
		)
	case id == "":
		diags.AddError(
			"Empty import id",
			fmt.Sprintf("Import %s with the resource's id, for example:\n\n"+
				"%s\n\n"+
				"The region and project come from the provider configuration.",
				resourceName, shellCommands("    terraform import '"+resourceName+".example' my-cluster")),
		)
	case empty > 0:
		diags.AddError(
			"Incomplete import id",
			fmt.Sprintf("Got %q. Segment %d of <region>/<project>/<id> is empty.", id, empty),
		)
	default:
		region, project, parts, diags = importParts(parts, "id")
		return parts[0], region, project, diags
	}
	return "", "", "", diags
}

func keepConfigured(prior types.String, returned *string) types.String {
	if !prior.IsNull() && !prior.IsUnknown() {
		return prior
	}
	return stringOrNull(returned)
}

func optionalBool(v types.Bool) *bool {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return v.ValueBoolPointer()
}

func optionalInt64(v types.Int64) *int64 {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return v.ValueInt64Pointer()
}

func optionalStringList(ctx context.Context, v types.List) (*[]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if v.IsNull() || v.IsUnknown() {
		return nil, diags
	}
	out := []string{}
	diags.Append(v.ElementsAs(ctx, &out, false)...)
	if diags.HasError() {
		return nil, diags
	}
	return &out, diags
}

func stringSetOrNull(ctx context.Context, p *[]string) (types.Set, diag.Diagnostics) {
	if p == nil {
		return types.SetNull(types.StringType), nil
	}
	return types.SetValueFrom(ctx, types.StringType, *p)
}

func stringListOrNull(ctx context.Context, p *[]string) (types.List, diag.Diagnostics) {
	if p == nil {
		return types.ListNull(types.StringType), nil
	}
	return types.ListValueFrom(ctx, types.StringType, *p)
}

func listedIDs[M any](rows []M, id func(M) types.String) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if value := id(row); !value.IsNull() {
			ids = append(ids, value.ValueString())
		}
	}
	return ids
}

func stringMapOrNull(ctx context.Context, p *map[string]string) (types.Map, diag.Diagnostics) {
	if p == nil {
		return types.MapNull(types.StringType), nil
	}
	return types.MapValueFrom(ctx, types.StringType, *p)
}

func int64OrNull[T ~int | ~int32 | ~int64](p *T) types.Int64 {
	if p == nil {
		return types.Int64Null()
	}
	return types.Int64Value(int64(*p))
}

func boolOrNull(p *bool) types.Bool {
	if p == nil {
		return types.BoolNull()
	}
	return types.BoolValue(*p)
}

func boolOrFalse(p *bool) types.Bool {
	return types.BoolValue(p != nil && *p)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func stateString[T ~string](p *T) string {
	if p == nil {
		return ""
	}
	return string(*p)
}

func joinWithAnd(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	default:
		return strings.Join(names[:len(names)-1], "`, `") + "` and `" + names[len(names)-1]
	}
}

func nestedImportID(raw, resourceName, parentName, example string) (parent, id, region, project string, diags diag.Diagnostics) {
	parts, counted, empty := splitImportID(strings.TrimSpace(raw), 2, 4)
	switch {
	case empty > 0:
		diags.AddError(
			"Incomplete import id",
			fmt.Sprintf("Got %q. Segment %d is empty.", raw, empty),
		)
	case !counted:
		diags.AddError(
			"Unrecognised import id",
			fmt.Sprintf("Got %q. Import %s as <%s>/<id> or <region>/<project>/<%s>/<id>, "+
				"for example:\n\n%s",
				raw, resourceName, parentName, parentName, shellCommands("    terraform import '"+resourceName+".example' "+example)),
		)
	default:
		region, project, parts, diags = importParts(parts, parentName, "id")
		return parts[0], parts[1], region, project, diags
	}
	return "", "", "", "", diags
}

func splitImportID(id string, counts ...int) (parts []string, counted bool, empty int) {
	parts = strings.Split(id, "/")
	for i, part := range parts {
		if empty == 0 && strings.TrimSpace(part) == "" {
			empty = i + 1
		}
	}
	return parts, slices.Contains(counts, len(parts)), empty
}

func importParts(parts []string, names ...string) (region, project string, named []string, diags diag.Diagnostics) {
	named = parts
	if len(parts) == len(names)+2 {
		region, project, named = parts[0], parts[1], parts[2:]
		diags.Append(validateRegion(region)...)
		diags.Append(validateProject(project)...)
	}
	for i, name := range names {
		diags.Append(validatePathSegment(name, named[i])...)
	}
	return region, project, named, diags
}

func freeformTags(strs *map[string]string) *map[string]any {
	if strs == nil {
		return nil
	}
	out := make(map[string]any, len(*strs))
	for k, s := range *strs {
		out[k] = s
	}
	return &out
}

func presentMap[V any](m map[string]V) *map[string]V {
	if len(m) == 0 {
		return nil
	}
	return &m
}

func presentList(s []string) *[]string {
	if len(s) == 0 {
		return nil
	}
	return &s
}

func timeOrNull(p *time.Time) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(p.UTC().Format(time.RFC3339))
}

func enumOrNull[T ~string](p *T) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(string(*p))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func known(v types.String) (string, bool) {
	if v.IsNull() || v.IsUnknown() {
		return "", false
	}
	return v.ValueString(), true
}

func hasKnownValue(v attr.Value) bool {
	return !v.IsNull() && !v.IsUnknown()
}

func leftOut(v attr.Value) bool { return v.IsNull() || v.IsUnknown() }

func lowered(from, to types.Int64) bool {
	return hasKnownValue(from) && hasKnownValue(to) && to.ValueInt64() < from.ValueInt64()
}

type sshUserModel struct {
	Username      types.String `tfsdk:"username"`
	SSHPublicKeys types.List   `tfsdk:"ssh_public_keys"`
	Credentials   types.List   `tfsdk:"ssh_public_key_refs"`
	Sudo          types.String `tfsdk:"sudo"`
	DisplayName   types.String `tfsdk:"display_name"`
}

func sshUserObjectType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameUsername:         types.StringType,
		nameSSHPublicKeys:    types.ListType{ElemType: types.StringType},
		nameSSHPublicKeyRefs: types.ListType{ElemType: types.StringType},
		"sudo":               types.StringType,
		nameDisplayName:      types.StringType,
	}}
}

func derefOrNil[S ~[]E, E any](p *S) S {
	if p == nil {
		return nil
	}
	return *p
}
