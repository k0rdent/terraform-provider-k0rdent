package provider

import (
	"context"
	"fmt"
	"sync"

	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	openapi_types "github.com/oapi-codegen/runtime/types"
)

var uidKey = privateKey[string]{"uid", "the object's uid"}

func recordUID(ctx context.Context, private privateWriter, uid string) diag.Diagnostics {
	if uid == "" {
		return nil
	}
	return uidKey.set(ctx, private, uid)
}

func heldObject(ctx context.Context, private privateState, uid string) (string, bool) {
	if uid == "" {
		return "", true
	}
	held := heldUID(ctx, private)
	return held, held == "" || held == uid
}

func heldUID(ctx context.Context, private privateState) string {
	held, _ := uidKey.get(ctx, private)
	return held
}

func addAnotherObject(diags *diag.Diagnostics, kind, id, was, now string, importAdvice bool) {
	detail := fmt.Sprintf("This state's %s %q has uid %s. The platform's %s under that id has uid %s, so the one "+
		"this state was for was deleted, and another was created under the same id. It was dropped from "+
		"state rather than adopted, so Terraform won't change or delete it.", kind, id, was, kind, now)
	if importAdvice {
		detail += " To manage it from this configuration, import it."
	}
	diags.AddWarning(fmt.Sprintf("The %s %q is another %s now", kind, id, kind), detail)
}

func addAnotherObjectAtDestroy(diags *diag.Diagnostics, kind, id, was, now string) {
	diags.AddWarning(
		fmt.Sprintf("The %s %q is another %s now", kind, id, kind),
		fmt.Sprintf("This state's %s %q has uid %s. The platform's %s under that id has uid %s, so the one "+
			"this state was for was deleted, and another was created under the same id. The destroy sent "+
			"nothing to it and dropped this state's %s, so the other one is still there.",
			kind, id, was, kind, now, kind),
	)
}

func refreshedOwnObject(ctx context.Context, held privateState, resp *resource.ReadResponse, kind, id, uid string) bool {
	if was, same := heldObject(ctx, held, uid); !same {
		addAnotherObject(&resp.Diagnostics, kind, id, was, uid, true)
		resp.State.RemoveResource(ctx)
		droppedFor.Store(id, uid)
		return false
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, uid)...)
	return true
}

// Process-wide: Terraform runs a resource's refresh and plan in one process.
var droppedFor sync.Map

func wasDropped(id, uid string) bool {
	held, ok := droppedFor.Load(id)
	return ok && held == uid
}

func uidOf(u *openapi_types.UUID) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func uidValue(u *openapi_types.UUID) types.String {
	if u == nil {
		return types.StringNull()
	}
	return types.StringValue(u.String())
}

func uidDescription(kind string) string {
	return fmt.Sprintf("The platform's unique id for this %s, a UUID. Unlike `id`, it's never reused: another "+
		"%s created later under the same `id` gets a different one.", kind, kind)
}

func uidAttribute(kind string) schema.StringAttribute {
	return schema.StringAttribute{
		Computed: true,
		MarkdownDescription: uidDescription(kind) + fmt.Sprintf(" A refresh that finds another uid under `id` "+
			"drops the %s from state with a warning rather than adopting the other one.", kind),
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
	}
}

func uidDataSourceAttribute(kind string) dsschema.StringAttribute {
	return dsschema.StringAttribute{Computed: true, MarkdownDescription: uidDescription(kind)}
}
