package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type tenantMetadata struct {
	DisplayName types.String
	Description types.String
	Tags        types.Map
	TagsAll     types.Map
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

func (m tenantMetadata) create(ctx context.Context) (metadataFields, diag.Diagnostics) {
	tags, diags := optionalStringMap(ctx, m.sent())
	return metadataFields{
		DisplayName: optionalString(m.DisplayName),
		Description: optionalString(m.Description),
		Tags:        tags,
	}, diags
}

func (m tenantMetadata) patch(ctx context.Context, state tenantMetadata) (metadataFields, bool, diag.Diagnostics) {
	changed := !m.DisplayName.Equal(state.DisplayName) ||
		!m.Description.Equal(state.Description) ||
		!sameTags(m.sent(), state.sent())

	out := metadataFields{
		DisplayName: optionalString(m.DisplayName),
		Description: optionalString(m.Description),
	}
	empty := ""
	if removedFromConfig(m.DisplayName, state.DisplayName) {
		out.DisplayName = &empty
	}
	if removedFromConfig(m.Description, state.Description) {
		out.Description = &empty
	}
	if plan, prior := m.sent(), state.sent(); plan.IsNull() && !prior.IsNull() && !prior.IsUnknown() ||
		len(plan.Elements()) == 0 && len(prior.Elements()) > 0 {
		out.Tags = &map[string]string{}
		return out, changed, nil
	}
	tags, diags := optionalStringMap(ctx, m.sent())
	out.Tags = tags
	return out, changed, diags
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
