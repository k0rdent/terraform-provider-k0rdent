package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const adoptUIDAttribute = "adopt_uid"

// adoptUIDSchemaAttribute is `adopt_uid`, the proof of last resort: the user
// names the one object that a create may take over.
func adoptUIDSchemaAttribute(kind string, tagged bool) schema.StringAttribute {
	token, unless := "", "."
	if kind != instanceGroupKind {
		unless = ", unless `create_token` shows that it belongs to this configuration."
	}
	if tagged {
		token = " If `create_token` is set and the " + kind + " carries a different token, apply still refuses it."
	}
	return adoptUIDAttributeWith("The `uid` of an existing " + kind + " that this resource takes over instead of creating one. " +
		"Set it when the " + kind + " exists and nothing else shows that it belongs to this configuration, " +
		"for example after a lost state. The plan and the refused apply give the line to add. " +
		"It only counts if an object already has the `id`. Without one, apply creates a new " + kind + ". " +
		"Apply sends no create for that " + kind + ". It sends the changes that are still open and then records it. " +
		"It refuses a " + kind + " whose fixed settings differ, and one with another UID" + unless + token)
}

func adoptUIDAttributeWith(text string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:   true,
		Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
		MarkdownDescription: text + "\n\nOnly a create reads it. Once the object is in state you can remove it, which sends nothing. " +
			"It's never sent to the platform.",
	}
}

func configuredAdoptUID(ctx context.Context, config tfsdk.Config, ds *diag.Diagnostics) types.String {
	var uid types.String
	if config.Schema == nil || config.Schema.GetAttributes()[adoptUIDAttribute] == nil || config.Raw.IsNull() {
		return types.StringNull()
	}
	ds.Append(config.GetAttribute(ctx, path.Root(adoptUIDAttribute), &uid)...)
	return uid
}

// adoptLine is the line that lets the next apply take an object over.
func adoptLine(uid string) string {
	return fmt.Sprintf("    %s = %q", adoptUIDAttribute, uid)
}

// adopts reports whether `adopt_uid` names the object. It doesn't help against
// a create token that says the object is somebody else's.
func (k createKey) adopts(uid, observedToken string) bool {
	return k.adoptUID != "" && uid == k.adoptUID && !k.contradicts(observedToken)
}

// contradicts reports an object with another create token than the configured one.
func (k createKey) contradicts(observedToken string) bool {
	return k.durableToken && k.token != "" && observedToken != "" && observedToken != k.token
}
