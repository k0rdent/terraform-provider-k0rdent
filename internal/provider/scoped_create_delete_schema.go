package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
)

func scopedCreateDeleteSchema(ctx context.Context, version int64, description, idDescription string, attributes map[string]schema.Attribute) schema.Schema {
	attributes[nameRegion] = regionAttribute()
	attributes[nameProject] = projectAttribute()
	attributes["id"] = generatedIDAttribute(idDescription)
	return schema.Schema{
		Version:             version,
		MarkdownDescription: description,
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{Create: true, Delete: true}),
		},
		Attributes: attributes,
	}
}
