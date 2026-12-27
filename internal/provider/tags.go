package provider

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const defaultTagsAttribute = "default_tags"

func defaultTagsFrom(ctx context.Context, v types.Map) (defaultTags, diag.Diagnostics) {
	if v.IsNull() {
		return defaultTags{}, nil
	}
	if !fullyKnown(v) {
		return defaultTags{unknown: true}, nil
	}
	out := map[string]string{}
	diags := v.ElementsAs(ctx, &out, false)
	return defaultTags{tags: out}, diags
}

// Unknown before Configure: empty would plan tags the apply then contradicts.
func (m *Meta) defaultTags() defaultTags {
	if m == nil {
		return defaultTags{unknown: true}
	}
	return m.DefaultTags
}

func (d defaultTags) merge(ctx context.Context, tags types.Map) (types.Map, diag.Diagnostics) {
	if d.unknown || !fullyKnown(tags) {
		return types.MapUnknown(types.StringType), nil
	}
	own := map[string]string{}
	var diags diag.Diagnostics
	if !tags.IsNull() {
		diags.Append(tags.ElementsAs(ctx, &own, false)...)
	}
	return types.MapValueFrom(ctx, types.StringType, overlay(d.tags, own))
}

func overlay(base, top map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(top))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range top {
		out[k] = v
	}
	return out
}

func (d defaultTags) attribute(answer, priorTags, priorAll types.Map) (tags, all types.Map) {
	answered := stringElements(answer)
	all = types.MapValueMust(types.StringType, mapElements(answered))
	if answer.IsNull() {
		return answer, all
	}

	written := stringElements(priorTags)
	inherited := inheritedTags(priorTags, priorAll)
	own := map[string]string{}
	for k, v := range answered {
		if _, wrote := written[k]; !wrote && (d.supplies(k, v) || isPair(inherited, k, v)) {
			continue
		}
		own[k] = v
	}
	return types.MapValueMust(types.StringType, mapElements(own)), all
}

func (d defaultTags) supplies(k, v string) bool {
	return !d.unknown && isPair(d.tags, k, v)
}

func isPair(m map[string]string, k, v string) bool {
	got, ok := m[k]
	return ok && got == v
}

func inheritedTags(tags, all types.Map) map[string]string {
	written := stringElements(tags)
	out := map[string]string{}
	for k, v := range stringElements(all) {
		if _, ok := written[k]; !ok {
			out[k] = v
		}
	}
	return out
}

func stringElements(m types.Map) map[string]string {
	out := map[string]string{}
	if m.IsNull() || m.IsUnknown() {
		return out
	}
	for k, v := range m.Elements() {
		if s, ok := v.(types.String); ok && !s.IsNull() && !s.IsUnknown() {
			out[k] = s.ValueString()
		}
	}
	return out
}

type tagAnswer struct {
	present   bool
	onlyToken bool

	tags map[string]string

	unreadable map[string]any
}

func tagAnswerOf[V any](tags *map[string]V) tagAnswer {
	if tags == nil {
		return tagAnswer{}
	}
	a := tagAnswer{present: true, tags: make(map[string]string, len(*tags))}
	_, token := (*tags)[createTokenTag()]
	a.onlyToken = token && len(*tags) == 1
	for k, v := range *tags {
		if k == createTokenTag() {
			continue
		}
		if s, ok := any(v).(string); ok {
			a.tags[k] = s
			continue
		}
		if a.unreadable == nil {
			a.unreadable = map[string]any{}
		}
		a.unreadable[k] = v
	}
	return a
}

func tagAnswerOfRequired[V any](tags map[string]V) tagAnswer {
	return tagAnswerOf(presentMap(tags))
}

func (a tagAnswer) forResource(prior types.Map) (types.Map, diag.Diagnostics) {
	var diags diag.Diagnostics
	if !a.present {
		return types.MapNull(types.StringType), diags
	}
	keys := make([]string, 0, len(a.unreadable))
	for k := range a.unreadable {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		diags.AddWarning(
			"A tag on this resource is not a string",
			fmt.Sprintf("Tag %q holds a %T, which a Terraform map of strings cannot represent. "+
				"It was set through something other than this provider and is left alone.", k, a.unreadable[k]),
		)
	}
	if len(a.tags) == 0 && len(a.unreadable) > 0 && !prior.IsNull() {
		return prior, diags
	}
	return types.MapValueMust(types.StringType, mapElements(a.tags)), diags
}

func (a tagAnswer) forDataSource() types.Map {
	if !a.present || a.onlyToken {
		return types.MapNull(types.StringType)
	}
	return types.MapValueMust(types.StringType, mapElements(a.tags))
}

func (a tagAnswer) forList() types.Map {
	if len(a.tags) == 0 {
		return types.MapNull(types.StringType)
	}
	return types.MapValueMust(types.StringType, mapElements(a.tags))
}

func planTagsAll(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var tags types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root("tags"), &tags)...)
	if resp.Diagnostics.HasError() {
		return
	}
	all, diags := meta.defaultTags().merge(ctx, tags)
	resp.Diagnostics.Append(diags...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tagsAllAttribute), all)...)
}

func planTagsAllAtCreation(ctx context.Context, meta *Meta, noun string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	if req.State.Raw.IsNull() {
		planTagsAll(ctx, meta, req, resp)
		return
	}
	replacing, ok := plannedReplacements(ctx, req, resp)
	if !ok || len(replacing) > 0 {
		planTagsAll(ctx, meta, req, resp)
		return
	}

	_, want, held, ok := holdTagsAll(ctx, meta, req, resp)
	if !ok || held.IsNull() || want.Equal(held) {
		return
	}
	resp.Diagnostics.AddAttributeWarning(path.Root(tagsAllAttribute),
		fmt.Sprintf("This %s keeps the tags it was created with", noun),
		fmt.Sprintf("The provider's %s would give it %s, and it has %s. The API sets a %s's tags only "+
			"when it's created, so a change to the defaults isn't applied to one that exists. "+
			"`terraform apply -replace` recreates it with the new tags.",
			defaultTagsAttribute, describeTags(want), describeTags(held), noun))
}

func holdTagsAll(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (tags, want, held types.Map, ok bool) {
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root("tags"), &tags)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(tagsAllAttribute), &held)...)
	if resp.Diagnostics.HasError() {
		return tags, want, held, false
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tagsAllAttribute), held)...)
	want, diags := meta.defaultTags().merge(ctx, tags)
	resp.Diagnostics.Append(diags...)
	return tags, want, held, !want.IsUnknown()
}

func describeTags(m types.Map) string {
	elems := stringElements(m)
	if len(elems) == 0 {
		return "no tags"
	}
	keys := make([]string, 0, len(elems))
	for k := range elems {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s = %q", escapeControl(k), elems[k]))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func tagsChangeReplaces(stateTags, stateAll, planTags types.Map, defaults defaultTags) bool {
	if stateAll.IsNull() || stateAll.IsUnknown() || !fullyKnown(planTags) {
		return true
	}
	held := stringElements(stateAll)
	planned := stringElements(planTags)
	if sameTagMap(overlay(inheritedTags(stateTags, stateAll), planned), held) {
		return false
	}
	return defaults.unknown || !sameTagMap(overlay(defaults.tags, planned), held)
}

func sameTagMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !isPair(b, k, v) {
			return false
		}
	}
	return true
}

func replaceTagsIfTheyChange(defaults *providerDefaults) planmodifier.Map {
	const why = "Replaces the resource when the tags the platform would hold change, and not when it " +
		"writes out a tag the provider's `" + defaultTagsAttribute + "` already supplies with the same " +
		"value, or leaves one there."
	return mapplanmodifier.RequiresReplaceIf(func(ctx context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
		var stateAll types.Map
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(tagsAllAttribute), &stateAll)...)
		resp.RequiresReplace = tagsChangeReplaces(req.StateValue, stateAll, req.PlanValue, defaults.load())
	}, why, why)
}

type providerDefaults struct {
	mu   sync.Mutex
	set  bool
	tags defaultTags
}

func (c *providerDefaults) store(d defaultTags) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set, c.tags = true, d
}

func (c *providerDefaults) load() defaultTags {
	if c == nil {
		return defaultTags{unknown: true}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.set {
		return defaultTags{unknown: true}
	}
	return c.tags
}

func tagsAllSchemaAttribute(note string) schema.MapAttribute {
	return schema.MapAttribute{
		Computed:    true,
		ElementType: types.StringType,
		MarkdownDescription: "Every tag the platform holds for this resource: the provider's `" +
			defaultTagsAttribute + "` with this resource's own `tags` on top, a resource tag winning over " +
			"a default with the same key. Known at plan whenever both are, so the plan shows the result. " +
			"The provider's create token never appears here." + note,
	}
}

type reservedTagKey struct{ described }

var reservedTags = reservedTagKey{described("The key `" + createTokenTag() + "` is the provider's own.")}

func (reservedTagKey) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, ok := req.ConfigValue.Elements()[createTokenTag()]; ok {
		resp.Diagnostics.AddAttributeError(req.Path, "A tag key the provider reserves",
			fmt.Sprintf("`%s` carries the provider's create token, which it sets on every create and "+
				"takes out of every read. A value written here would never read back. Use another key.",
				createTokenTag()))
	}
}

func mapElements(m map[string]string) map[string]attr.Value {
	out := make(map[string]attr.Value, len(m))
	for k, v := range m {
		out[k] = types.StringValue(v)
	}
	return out
}

func fullyKnown(m types.Map) bool {
	if m.IsUnknown() {
		return false
	}
	for _, v := range m.Elements() {
		if v.IsUnknown() {
			return false
		}
	}
	return true
}

func planTagsAllOwned(ctx context.Context, meta *Meta, noun, attribute, owned string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	value, ok := platformOwner(ctx, attribute, owned, req.State)
	if !ok || req.Plan.Raw.IsNull() {
		planTagsAll(ctx, meta, req, resp)
		return
	}
	var prior types.Map
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("tags"), &prior)...)
	tags, want, held, ok := holdTagsAll(ctx, meta, req, resp)
	// A change to `tags` itself is refused by refusePlatformOwned instead.
	if !ok || !tags.Equal(prior) || maps.Equal(stringElements(want), stringElements(held)) {
		return
	}
	resp.Diagnostics.AddAttributeWarning(path.Root(tagsAllAttribute),
		fmt.Sprintf("The provider's default_tags aren't applied to a %s the platform owns", noun),
		fmt.Sprintf("The provider's `%s` would give this %s %s, and it has %s. `%s` is %q, so the platform "+
			"owns it and refuses any change from this provider. Its tags are left as they are, and "+
			"nothing is sent for it. Nothing needs to change.",
			defaultTagsAttribute, noun, describeTags(want), describeTags(held), attribute, value))
}
