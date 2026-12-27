package provider

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/resource"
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

type scopedResource[M scopedModel, B any] struct{ kind func() scopedOps[M, B] }

func (s scopedResource[M, B]) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(s.kind().states.resource)
}

func (s scopedResource[M, B]) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[s.kind().states.resource].upgraders()
}

func (s scopedResource[M, B]) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = scopedIdentitySchema("id", s.kind().parent)
}

func (s scopedResource[M, B]) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(importingKey.set(ctx, resp.Private, true)...)
	o := s.kind()
	importScoped(ctx, o.meta, importForm{ResourceName(o.states.resource), "id", o.parent, o.example}, req, resp)
	if o.objectReceipt == nil || o.meta == nil || resp.Diagnostics.HasError() {
		return
	}
	var state M
	resp.Diagnostics.Append(resp.State.Get(ctx, &state)...)
	at := state.scoped()
	if resp.Diagnostics.HasError() || !strings.HasPrefix(at.id, generatedIDPrefix) {
		return
	}
	target, ok := resolveScope(o.meta, at.region, at.project, &resp.Diagnostics)
	if !ok {
		return
	}
	current, diags := readObject(ctx, o.states.name, o.reader(target, state))
	resp.Diagnostics.Append(diags...)
	if current != nil {
		recordOwnershipReceipt(ctx, resp.Private, o.objectReceipt(*current), &resp.Diagnostics)
	}
}
