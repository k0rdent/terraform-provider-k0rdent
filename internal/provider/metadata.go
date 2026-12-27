package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type tenantMetadata struct {
	DisplayName types.String
	Description types.String
	Tags        types.Map
	TagsAll     types.Map
}

func metadataStringAttribute(description string, modifiers ...planmodifier.String) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:            true,
		MarkdownDescription: description,
		PlanModifiers:       modifiers,
	}
}

func textMetadata(displayName, description types.String) tenantMetadata {
	return tenantMetadata{DisplayName: displayName, Description: description}
}

func taggedMetadata(displayName, description types.String, tags, tagsAll types.Map) tenantMetadata {
	m := textMetadata(displayName, description)
	m.Tags = tags
	m.TagsAll = tagsAll
	return m
}

func (m tenantMetadata) sent() types.Map {
	if m.TagsAll.IsNull() || m.TagsAll.IsUnknown() || len(m.TagsAll.Elements()) == 0 {
		return m.Tags
	}
	return m.TagsAll
}

type metadataFields struct {
	DisplayName *string
	Description *string
	Tags        *map[string]string
}

type metadataAnswer struct {
	DisplayName *string
	Description *string
	Tags        types.Map
	Defaults    defaultTags
}

func (m tenantMetadata) textFields() metadataFields {
	return metadataFields{
		DisplayName: optionalString(m.DisplayName),
		Description: optionalString(m.Description),
	}
}

func (m tenantMetadata) create(ctx context.Context) (metadataFields, diag.Diagnostics) {
	out := m.textFields()
	tags, diags := optionalStringMap(ctx, m.sent())
	out.Tags = tags
	return out, diags
}

func (m tenantMetadata) patch(ctx context.Context, state tenantMetadata) (metadataFields, bool, diag.Diagnostics) {
	plan, prior := m.sent(), state.sent()
	changed := !m.DisplayName.Equal(state.DisplayName) ||
		!m.Description.Equal(state.Description) ||
		!sameTags(plan, prior)

	out := m.textFields()
	empty := ""
	if removedFromConfig(m.DisplayName, state.DisplayName) {
		out.DisplayName = &empty
	}
	if removedFromConfig(m.Description, state.Description) {
		out.Description = &empty
	}
	if plan.IsNull() && !prior.IsNull() && !prior.IsUnknown() ||
		len(plan.Elements()) == 0 && len(prior.Elements()) > 0 {
		out.Tags = &map[string]string{}
		return out, changed, nil
	}
	tags, diags := optionalStringMap(ctx, plan)
	out.Tags = tags
	return out, changed, diags
}

// takeover is the patch for a live object that a create takes over. A field the
// configuration leaves out isn't sent, because nothing says it should be empty.
// The provider's default tags count as configured: they go out beside the tags
// the object has, and replace the value of one it has under the same key.
func (m tenantMetadata) takeover(ctx context.Context, live tenantMetadata) (metadataFields, bool, diag.Diagnostics) {
	noName, noDescription, noTags := leftOut(m.DisplayName), leftOut(m.Description), leftOut(m.Tags)
	if noName {
		m.DisplayName = live.DisplayName
	}
	if noDescription {
		m.Description = live.Description
	}
	if noTags {
		all := overlay(stringElements(live.sent()), stringElements(m.TagsAll))
		m.Tags, m.TagsAll = live.Tags, types.MapValueMust(types.StringType, mapElements(all))
	}
	out, changed, diags := m.patch(ctx, live)
	if noName {
		out.DisplayName = nil
	}
	if noDescription {
		out.Description = nil
	}
	if noTags && sameTags(m.sent(), live.sent()) {
		out.Tags = nil
	}
	return out, changed, diags
}

func (m tenantMetadata) readTagged(displayName, description *string, answer tagAnswer, defaults defaultTags) (tenantMetadata, diag.Diagnostics) {
	tags, diags := answer.forResource(m.Tags)
	return m.read(metadataAnswer{
		DisplayName: displayName,
		Description: description,
		Tags:        tags,
		Defaults:    defaults,
	}), diags
}

func (m tenantMetadata) read(answer metadataAnswer) tenantMetadata {
	tags, all := answer.Defaults.attribute(answer.Tags, m.Tags, m.TagsAll)
	return tenantMetadata{
		DisplayName: answeredString(answer.DisplayName, m.DisplayName),
		Description: answeredString(answer.Description, m.Description),
		Tags:        answeredTags(tags, m.Tags),
		TagsAll:     all,
	}
}

func removedFromConfig(plan, state types.String) bool {
	return plan.IsNull() && !state.IsNull() && !state.IsUnknown()
}

func sameTags(a, b types.Map) bool {
	if a.IsNull() && b.IsNull() {
		return true
	}
	return a.Equal(b)
}

func answeredString(p *string, prior types.String) types.String {
	empty := p == nil || *p == ""
	switch {
	case empty && prior.IsNull():
		return types.StringNull()
	case empty && !prior.IsUnknown() && prior.ValueString() == "":
		return prior
	}
	return stringOrNull(p)
}

func answeredTags(answer, prior types.Map) types.Map {
	switch {
	case !answer.IsNull() && len(answer.Elements()) > 0:
		return answer
	case !prior.IsNull() && !prior.IsUnknown() && len(prior.Elements()) == 0:
		return prior
	case !answer.IsNull() && !prior.IsNull():
		return answer
	default:
		return types.MapNull(types.StringType)
	}
}
