package provider

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const tagsAllAttribute = "tags_all"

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

func (m *Meta) createTagsAll(ctx context.Context, tags, planned types.Map, ds *diag.Diagnostics) types.Map {
	if !planned.IsUnknown() {
		return planned
	}
	all, d := m.defaultTags().merge(ctx, tags)
	ds.Append(d...)
	return all
}

func (m *Meta) claimTagsAll(ctx context.Context, plan, live tenantMetadata, ds *diag.Diagnostics) types.Map {
	if plan.Tags.IsNull() && !plan.TagsAll.IsUnknown() && hasExtraTags(stringElements(plan.TagsAll), stringElements(live.sent())) {
		ds.AddAttributeError(path.Root(tagsAllAttribute), "The takeover found tags that the plan could not record",
			"The object has additional tags that the takeover keeps. Nothing was sent to update it. "+
				"Make a new plan with `terraform plan`, then run `terraform apply`.")
	}
	return m.createTagsAll(ctx, plan.Tags, plan.TagsAll, ds)
}

func hasExtraTags(planned, live map[string]string) bool {
	for tag := range live {
		if _, exists := planned[tag]; !exists {
			return true
		}
	}
	return false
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
	resp.Diagnostics.AddAttributeWarning(path.Root(tagsAllAttribute), tagsKeptSummary(noun),
		fmt.Sprintf("The provider's %s would give it %s, and it has %s. The API sets a %s's tags only "+
			"when it's created, so a change to the defaults isn't applied to one that exists. "+
			shellCommands("terraform apply -replace='<address>'")+" recreates it with the new tags.",
			defaultTagsAttribute, describeTags(want), describeTags(held), noun))
}

func tagsKeptSummary(noun string) string {
	return fmt.Sprintf("This %s keeps the tags it was created with", noun)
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
	if maps.Equal(overlay(inheritedTags(stateTags, stateAll), planned), held) {
		return false
	}
	return defaults.unknown || !maps.Equal(overlay(defaults.tags, planned), held)
}

func replaceTagsIfTheyChange(defaults *providerDefaults) planmodifier.Map {
	const why = "Changes to the effective tags replace the resource. You can move an unchanged tag between " +
		"the resource and the provider's `" + defaultTagsAttribute + "` without replacing it."
	return mapplanmodifier.RequiresReplaceIf(func(ctx context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
		var stateAll types.Map
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(tagsAllAttribute), &stateAll)...)
		resp.RequiresReplace = tagsChangeReplaces(req.StateValue, stateAll, req.PlanValue, defaults.load())
	}, why, why)
}

func tagsAllSchemaAttribute(note string) schema.MapAttribute {
	return schema.MapAttribute{
		Computed:    true,
		ElementType: types.StringType,
		MarkdownDescription: "All tags the platform holds for this resource. The provider merges `" +
			defaultTagsAttribute +
			"` with the resource's `tags`. The resource value wins if both set the same key. Known at plan " +
			"whenever both are, so the plan shows the result. The provider's create token never appears " +
			"here." +
			note,
	}
}

type reservedTagKey struct{ described }

var reservedTags = reservedTagKey{described("The provider reserves `" + createTokenTag() + "`.")}

func (reservedTagKey) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, ok := req.ConfigValue.Elements()[createTokenTag()]; ok {
		resp.Diagnostics.AddAttributeError(req.Path, "A tag key the provider reserves",
			fmt.Sprintf("The provider manages `%s` and removes it from the tags shown in Terraform. Use another key.", createTokenTag()))
	}
}

// tagValuesSet refuses a null tag value, which the provider can't send.
type tagValuesSet struct{ described }

func (tagValuesSet) ValidateMap(_ context.Context, req validator.MapRequest, resp *validator.MapResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	refuseNullValues(req, resp, "Null tag value", "Tag")
}

func refuseNullValues(req validator.MapRequest, resp *validator.MapResponse, summary, noun string) {
	values := req.ConfigValue.Elements()
	for _, key := range sortedKeys(values) {
		if values[key].IsNull() {
			resp.Diagnostics.AddAttributeError(req.Path.AtMapKey(key), summary,
				fmt.Sprintf("%s %q is null. Give it a value, `\"\"` for none, or leave the key out.", noun, key))
		}
	}
}

// tagValidators check every `tags` map and the provider's `default_tags`.
func tagValidators() []validator.Map {
	return []validator.Map{reservedTags, tagValuesSet{described("no value is null")}}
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
