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
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Conversions between Terraform values and the generated client's pointers.
//
// The pointers are the point. ADR D4 keeps the generated types as generated
// precisely so that unset and zero stay distinguishable: a `*string` with
// `omitempty` drops when nil and serialises when it points at "". Terraform has
// the same distinction: null is not "". So these helpers are a straight
// mapping, and the one thing they must never do is turn a null into a zero.

func optionalString(v types.String) *string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	s := v.ValueString()
	return &s
}

func stringOrNull(p *string) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(*p)
}

// textOrNull is stringOrNull for a field the platform always sends, as "" when
// there's nothing in it. Only for read-only attributes: a configured "" would
// read back as null.
func textOrNull(p *string) types.String {
	if p == nil || *p == "" {
		return types.StringNull()
	}
	return types.StringValue(*p)
}

// optionalStringMap maps a Terraform map to a request pointer, preserving the
// difference between "no map" and "an empty map".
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

// configureMeta pulls the provider's Meta out of the framework's untyped
// ProviderData. It tolerates nil, which the framework passes during the
// validate and early plan phases before Configure has run.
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

// providerConfigured reports whether Configure handed over a Meta, adding the
// error when it did not. Terraform configures the provider before it calls
// anything else, and Configure either sets the Meta or fails the run, so this
// is the provider's own invariant. Checking it turns a broken invariant into a
// diagnostic rather than a nil dereference that kills the plugin.
func providerConfigured(meta *Meta, diags *diag.Diagnostics) bool {
	if meta != nil {
		return true
	}
	// Local: no request made and no upstream code.
	diags.AddError(
		"The provider was not configured",
		"This was called before the provider's configuration was applied, so there is no "+
			"client to send the request with. This is always a bug in the provider.",
	)
	return false
}

// importID parses a resource import address.
//
// Two accepted forms, and both are a permanent public API once anyone scripts
// them, so they are stated rather than grown:
//
//	<id>                      use the provider's configured region and project
//	<region>/<project>/<id>   ignore the provider's targeting for this resource
//
// Every part becomes a segment of the request URL and the import id reaches
// state without passing a schema validator, so the id is checked here with
// the region and project, rather than left to the request it would rewrite.
//
// The triple writes region and project into state. State alone does not hold
// the resource there: the resource block has to repeat them, or the next plan
// resolves the scope from the provider block and proposes a replacement.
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
				"    terraform import %s.example my-cluster\n\n"+
				"The region and project come from the provider configuration.",
				resourceName, resourceName),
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

// zeroPtr allocates the zero value of whatever a pointer field points at.
//
// The contract nests several one-field objects, such as a network's `vlan`
// and an NVLink's `nvlink`, and the generator renders those as pointers to
// anonymous structs. An anonymous struct type cannot be written down a second time
// without repeating its json tags exactly, and a tag that drifts silently
// changes the wire format. Allocating from the field itself cannot drift.
func zeroPtr[T any](_ *T) *T { return new(T) }

// keepConfigured chooses between what the user wrote and what the platform
// returned, for an immutable attribute the platform may resolve or default.
//
// Taking the platform's value unconditionally is what produces a permanent diff
// on `vlan_id = "auto"`: the config says `auto`, the response says `100`, and
// every subsequent plan proposes replacing a working network. So a configured
// value stays, and the resolved value is published beside it. Same shape as
// `cluster_type` / `cluster_type_resolved`.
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
	b := v.ValueBool()
	return &b
}

func optionalInt(v types.Int64) *int {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	n := int(v.ValueInt64())
	return &n
}

// optionalStringList maps a Terraform list to a request pointer, preserving the
// difference between "no list" and "an empty list".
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

// stringSetOrNull is stringListOrNull for a collection the server declares no
// order for. Separate rather than a flag, because which one a caller wants is a
// statement about the API and belongs at the call site.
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

// listedIDs preserves row order and omits null IDs.
func listedIDs[M any](ctx context.Context, rows []M, id func(M) types.String) (types.List, diag.Diagnostics) {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if value := id(row); !value.IsNull() {
			ids = append(ids, value.ValueString())
		}
	}
	return types.ListValueFrom(ctx, types.StringType, ids)
}

func stringMapOrNull(ctx context.Context, p *map[string]string) (types.Map, diag.Diagnostics) {
	if p == nil {
		return types.MapNull(types.StringType), nil
	}
	return types.MapValueFrom(ctx, types.StringType, *p)
}

// int64OrNull is generic because the contract sets `format: int32` on some
// counts and leaves others plain, so the generated widths differ across
// operations. Terraform has one integer type either way.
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

// boolOrFalse reads an absent flag as false, for a flag whose unset value the
// fabric treats as off. The platform omits a flag nobody set and passes it on
// unset. For `dhcp_enabled`, which the schema defaults to false, a null would
// plan a replacement after every import.
func boolOrFalse(p *bool) types.Bool {
	return types.BoolValue(p != nil && *p)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// stateString flattens one of the contract's per-resource state enums, each of
// which is its own named string type with the same five members.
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

// nestedImportID parses the import address of a resource that lives under a
// parent object.
//
// A subnet's id is unique only inside its network, a peering's only under its
// VPC, and every operation on either takes both, so the parent is part of the
// address rather than something the provider could look up. Two forms, matching
// importID's two:
//
//	<parent>/<id>
//	<region>/<project>/<parent>/<id>
//
// The parent and the id are checked as importID checks its id.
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
				"for example:\n\n    terraform import %s.example %s",
				raw, resourceName, parentName, parentName, resourceName, example),
		)
	default:
		region, project, parts, diags = importParts(parts, parentName, "id")
		return parts[0], parts[1], region, project, diags
	}
	return "", "", "", "", diags
}

// splitImportID splits an import id at its slashes, for every kind's import.
// counted is whether it has one of counts segments, and empty is its first
// blank segment, counted from 1, or 0 when none is.
func splitImportID(id string, counts ...int) (parts []string, counted bool, empty int) {
	parts = strings.Split(id, "/")
	for i, part := range parts {
		if empty == 0 && strings.TrimSpace(part) == "" {
			empty = i + 1
		}
	}
	return parts, slices.Contains(counts, len(parts)), empty
}

// importParts checks an import id's segments: the region and project when it
// leads with them, then one segment for each name. It returns the region and
// project, empty when the id leaves them to the provider, and the named
// segments.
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

// freeformTags maps the string tags a request carries onto the contract's
// freeform tag type.
//
// The contract types security-group tag values as `additionalProperties: true`,
// so any JSON value is legal on the wire. A Terraform map has one element type,
// and a string is the only one every value survives a round trip through, so
// the schema takes strings and this widens them. The cost is that a tag someone
// set to a number or an object through another client cannot be represented.
// tagAnswer.forResource says so rather than silently rewriting it.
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

// presentMap is a collection v1.3.0-dev.4 requires on every read, as the
// pointer the readers here were written for. Before dev.4 the contract let
// the platform leave tags out, and a reader took the nil that left as null,
// "nothing here". Now the platform has to answer {} instead, and the address
// of a value is never nil, so an empty map is the nil it replaces. Without
// that, a configuration that sets no tags would read {} back where it reads
// null, and plan a change it can never apply.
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

// timeOrNull renders a timestamp in UTC, so the same instant always reads the
// same.
func timeOrNull(p *time.Time) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(p.UTC().Format(time.RFC3339))
}

// enumOrNull flattens one of the contract's named string enums.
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

// known is a string filter's value when it's set and known.
func known(v types.String) (string, bool) {
	if v.IsNull() || v.IsUnknown() {
		return "", false
	}
	return v.ValueString(), true
}

// lowered is a size that goes down, when both values are known: the one
// change the cluster's storage ceiling and a file store's capacity refuse.
func lowered(from, to types.Int64) bool {
	return !from.IsNull() && !from.IsUnknown() && !to.IsNull() && !to.IsUnknown() && to.ValueInt64() < from.ValueInt64()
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

// zeroElem returns the zero value of a slice's element type.
//
// It exists so that request bodies whose generated shape is an anonymous struct
// (`ClusterScaleRequest.NodePools` and the two `InstanceGroup` equivalents) can
// be built without this repository restating that shape. A literal spelling out
// the anonymous type's fields and JSON tags would compile until the day the
// field names matched but the tags did not.
func zeroElem[S ~[]E, E any](_ S) (zero E) { return }

func derefOrNil[S ~[]E, E any](p *S) S {
	if p == nil {
		return nil
	}
	return *p
}
