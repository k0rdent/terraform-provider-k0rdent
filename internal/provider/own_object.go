package provider

import (
	"context"
	"errors"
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

const replacedObjectDetail = "This state's %s %q has uid %s. The platform's %s under that id has uid %s, so the one " +
	"this state was for was deleted, and another was created under the same id. "

const deleteCommandAdvice = "Next: run the command that asked for this delete again: `terraform apply` if it came from removing or replacing the resource, otherwise `terraform destroy`. If that command applied a saved plan, make a new plan and apply it."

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

type deleteIdentity struct {
	id, uid string
	binding bool
	// at is the object's place, as placeOf names it. Only a delete that a create
	// can meet has one.
	at string
	// deposedAdvice replaces the advice for a move that stopped at the old copy of
	// a create_before_destroy replacement, if the kind has its own.
	deposedAdvice string
}

func (d deleteIdentity) identifies(id, uid string) bool {
	return id == d.id && uid == d.uid
}

func (d deleteIdentity) check(kind, observed string) error {
	if d.uid == "" || observed == d.uid {
		return nil
	}
	return anotherObject{kind: kind, id: d.id, held: d.uid, now: observed, binding: d.binding}
}

type anotherObject struct {
	kind, id, held, now string
	binding             bool
	afterDelete         bool
	// deleting reports that the platform is deleting the other object.
	deleting bool
}

func (e anotherObject) Error() string {
	if e.now == "" {
		return fmt.Sprintf("the platform's %s %q came back without a uid, so it can't be confirmed as the one "+
			"this state holds, uid %s", e.kind, e.id, e.held)
	}
	return fmt.Sprintf("the platform's %s %q has uid %s, not the uid %s this state holds", e.kind, e.id, e.now, e.held)
}

func (e anotherObject) report(ctx context.Context, diags *diag.Diagnostics) {
	switch {
	case e.now == "":
		e.reportNoUID(diags)
	case e.binding:
		diags.AddWarning(fmt.Sprintf("The %s %q is another %s now", e.kind, e.id, e.kind),
			fmt.Sprintf(replacedObjectDetail+"The destroy left "+
				"the other %s's security groups as they are and dropped this binding from state.",
				e.kind, e.id, e.held, e.kind, e.now, e.kind))
	default:
		e.reportAtDestroy(diags, deleteReachOf(ctx))
	}
}

func (e anotherObject) reportNoUID(diags *diag.Diagnostics) {
	action, undo := "deleting it", "delete it there"
	if e.binding {
		action, undo = "returning it to its default security group", "set its security groups to [] there"
	}
	if e.afterDelete {
		diags.AddError(fmt.Sprintf("Could not confirm the %s %q while waiting for deletion", e.kind, e.id),
			fmt.Sprintf("The platform's %s under %q came back without a uid while waiting for deletion, so the destroy could not confirm "+
				"it's the one this state holds, uid %s. The resource stays in state while its UID is unresolved.\n\n"+
				deleteCommandAdvice+" If the platform keeps leaving the uid out, check in the console or the CLI whether the %s under %q is the one this "+
				"configuration made. If it is, %s. Either way, then run `terraform state rm` on this resource, "+
				"which removes it from state and sends nothing.", e.kind, e.id, e.held, e.kind, e.id, undo))
		return
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s %q before %s", e.kind, e.id, action),
		fmt.Sprintf("The platform's %s under %q came back without a uid, so the destroy could not confirm "+
			"it's the one this state holds, uid %s. The destroy stopped there, and the resource stays in state.\n\n"+
			"Next: run `terraform destroy` again, in case the platform left the uid out only this once. If it "+
			"keeps happening, check in the console or the CLI whether the %s under %q is the one this "+
			"configuration made. If it is, %s. Either way, then run `terraform state rm` on this resource, "+
			"which removes it from state and sends nothing.", e.kind, e.id, e.held, e.kind, e.id, undo))
}

func addDeleteError(ctx context.Context, diags *diag.Diagnostics, summary string, err error) (dropped bool) {
	var another anotherObject
	if errors.As(err, &another) {
		another.report(ctx, diags)
		return another.now != ""
	}
	addWaitError(diags, summary, err)
	return false
}

// addAnotherObject reports that refresh dropped the row because a different
// object now has the same name.
func addAnotherObject(diags *diag.Diagnostics, kind, id, was, now string) {
	diags.AddWarning(fmt.Sprintf("The %s %q is another %s now", kind, id, kind),
		fmt.Sprintf(replacedObjectDetail+"The old row was dropped from state, and nothing was sent to the other one. "+
			"If the configuration still has this %s, its plan says what a create under this id needs.",
			kind, id, was, kind, now, kind))
}

// reportAtDestroy says what this destroy did to the other object. The platform
// deletes by ID, so a delete sent while the object was being replaced can reach
// the other one.
func (e anotherObject) reportAtDestroy(diags *diag.Diagnostics, reach deleteReach) {
	found := fmt.Sprintf(replacedObjectDetail, e.kind, e.id, e.held, e.kind, e.now)
	if reach == deleteMayHaveRun && e.deleting {
		diags.AddError(fmt.Sprintf("The destroy may have deleted another %s under %q", e.kind, e.id),
			found+fmt.Sprintf("The other one is being deleted now. This destroy sent a delete, and the platform deletes by ID, "+
				"so that delete probably reached the other one. The resource stays in state.\n\n"+
				"Check in the console or the CLI what the %s with uid %s was for, and whether it has to be created again. "+
				deleteCommandAdvice+" It finds that this state's %s is gone and sends no delete to the other one.",
				e.kind, e.now, e.kind))
		return
	}
	var did string
	switch {
	case reach == deleteUnsent:
		did = "The destroy sent nothing to it and dropped this state's %s, so the other one is still there."
	case e.deleting:
		did = "The platform refused the delete this destroy sent, so something else is deleting the other one. " +
			"The destroy dropped this state's %s."
	default:
		did = "The destroy had already sent a delete when it found the other one. The last read didn't show the other one " +
			"being deleted. The destroy dropped this state's %s and sent nothing more."
	}
	diags.AddWarning(fmt.Sprintf("The %s %q is another %s now", e.kind, e.id, e.kind), found+fmt.Sprintf(did, e.kind))
}

type privateReadWriter interface {
	privateState
	privateWriter
}

// confirmRead binds the row to the object read during refresh. If another
// object has the same ID, the provider drops the row without sending a write.
func confirmRead(ctx context.Context, held privateState, resp *resource.ReadResponse, kind, id, uid string) bool {
	if was, same := heldObject(ctx, held, uid); !same {
		addAnotherObject(&resp.Diagnostics, kind, id, was, uid)
		resp.State.RemoveResource(ctx)
		droppedFor.Store(foundInstead{id, uid}, was)
		return false
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, uid)...)
	return true
}

type namedRead func(context.Context) (named, uid string, found bool, diags diag.Diagnostics)

// foundInstead identifies the object found during refresh when its UID differs
// from the recorded UID and the old row is dropped. The UID distinguishes
// objects with the same ID in different projects.
type foundInstead struct{ id, uid string }

// Process-wide: Terraform runs a resource's refresh and plan in one process.
var droppedFor sync.Map

func wasDropped(id, uid string) bool {
	_, dropped := heldBefore(id, uid)
	return dropped
}

// heldBefore is the UID of the row that was dropped for this object.
func heldBefore(id, uid string) (string, bool) {
	held, _ := droppedFor.Load(foundInstead{id, uid})
	was, dropped := held.(string)
	return was, dropped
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
		Computed:            true,
		MarkdownDescription: uidDescription(kind) + fmt.Sprintf(" A refresh that finds another uid under `id` drops the %s from state with a warning rather than adopting the other one.", kind),
		PlanModifiers:       []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
	}
}

func vpcUIDAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Computed: true,
		MarkdownDescription: "The bound VPC's UID. The provider checks it before it changes or clears the binding, " +
			"so a VPC that reuses the ID is left alone.",
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
	}
}

func tokenDigestSchema(kind string) schema.StringAttribute {
	return computedStringUseStateForUnknown(fmt.Sprintf("Digest of the create token the %s carries, never the token itself. "+
		"A plan compares it with `create_token` to see whether the token has to be written. "+
		"It's null in state from an earlier version until a refresh fills it.", kind))
}

func uidDataSourceAttribute(kind string) dsschema.StringAttribute {
	return computedString(uidDescription(kind))
}
