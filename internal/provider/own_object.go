package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	dsschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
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
}

func (e anotherObject) Error() string {
	if e.now == "" {
		return fmt.Sprintf("the platform's %s %q came back without a uid, so it can't be confirmed as the one "+
			"this state holds, uid %s", e.kind, e.id, e.held)
	}
	return fmt.Sprintf("the platform's %s %q has uid %s, not the uid %s this state holds", e.kind, e.id, e.now, e.held)
}

func (e anotherObject) report(diags *diag.Diagnostics) {
	switch {
	case e.now == "":
		e.reportNoUID(diags)
	case e.binding:
		diags.AddWarning(fmt.Sprintf("The %s %q is another %s now", e.kind, e.id, e.kind),
			fmt.Sprintf(replacedObjectDetail+"The destroy left "+
				"the other %s's security groups as they are and dropped this binding from state.",
				e.kind, e.id, e.held, e.kind, e.now, e.kind))
	default:
		addAnotherObjectAtDestroy(diags, e.kind, e.id, e.held, e.now)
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

func addDeleteError(diags *diag.Diagnostics, summary string, err error) (dropped bool) {
	var another anotherObject
	if errors.As(err, &another) {
		another.report(diags)
		return another.now != ""
	}
	addWaitError(diags, summary, err)
	return false
}

func addAnotherObject(diags *diag.Diagnostics, kind, id, was, now string, importAdvice bool) {
	detail := fmt.Sprintf(replacedObjectDetail+"It was dropped from "+
		"state rather than adopted, so Terraform won't change or delete it.", kind, id, was, kind, now)
	if importAdvice {
		detail += " To manage it from this configuration, import it."
	}
	diags.AddWarning(fmt.Sprintf("The %s %q is another %s now", kind, id, kind), detail)
}

func addAnotherObjectAtDestroy(diags *diag.Diagnostics, kind, id, was, now string) {
	diags.AddWarning(
		fmt.Sprintf("The %s %q is another %s now", kind, id, kind),
		fmt.Sprintf(replacedObjectDetail+"The destroy sent "+
			"nothing to it and dropped this state's %s, so the other one is still there.",
			kind, id, was, kind, now, kind),
	)
}

// confirmRead compares what a refresh asked for with what the read named.
// The receiver holds the unconfirmed create's identity. The body supplies named and uid.
func (create unprovenCreateID) confirmRead(ctx context.Context, held privateState, resp *resource.ReadResponse, named, uid string) bool {
	if _, unproven := unprovenCreate(ctx, held); unproven {
		if named != create.id {
			addUnprovenRead(&resp.Diagnostics, create, foundNamed(named),
				"This refresh is what recovers it, and reading it back", "It is not taken over, and state is left as it is.")
			return false
		}
		if uid != "" {
			resp.Diagnostics.Append(unprovenCreateKey.clear(ctx, resp.Private)...)
		}
	}
	if was, same := heldObject(ctx, held, uid); !same {
		addAnotherObject(&resp.Diagnostics, create.kind, create.id, was, uid, true)
		resp.State.RemoveResource(ctx)
		droppedFor.Store(foundInstead{create.id, uid}, was)
		return false
	}
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, uid)...)
	return true
}

// unprovenCreateKey holds the import ID of a create that kept its ID in state
// with no UID, because nothing it read proved which object it made. The next
// refresh, update or delete is that create's recovery, so like the create's read back
// it needs a body that names the ID. An import holds no such record, so its
// refresh binds what it reads, as before.
var unprovenCreateKey = privateKey[string]{"unproven_create", "the unproven create"}

type privateReadWriter interface {
	privateState
	privateWriter
}

func markUnprovenCreate(ctx context.Context, state tfsdk.State, private privateReadWriter, importID func(id string) string) diag.Diagnostics {
	if state.Raw.IsNull() || heldUID(ctx, private) != "" {
		return nil
	}
	var id types.String
	diags := state.GetAttribute(ctx, path.Root("id"), &id)
	if diags.HasError() || id.ValueString() == "" {
		return diags
	}
	return append(diags, unprovenCreateKey.set(ctx, private, importID(id.ValueString()))...)
}

func unprovenCreate(ctx context.Context, held privateState) (string, bool) {
	importID, marked := unprovenCreateKey.get(ctx, held)
	return importID, marked && importID != "" && heldUID(ctx, held) == ""
}

type namedRead func(context.Context) (named, uid string, found bool, diags diag.Diagnostics)

// unprovenCreateID is the generated identity a refresh, update or delete must
// prove, and the import ID its private record keeps for the way out.
type unprovenCreateID struct {
	kind, resource, id, importID string
}

func newUnprovenCreateID(ctx context.Context, held privateState, kind, resource, id string) unprovenCreateID {
	importID, _ := unprovenCreate(ctx, held)
	return unprovenCreateID{kind: kind, resource: resource, id: id, importID: importID}
}

type unprovenSend struct {
	create           unprovenCreateID
	reading, outcome string
}

// proven is false when the send must stop before anything goes out. For an
// unproven create it reads the generated ID first. A body that names no ID or
// another one stops it, and so does a failed read, since neither can show the
// object is the one the create made.
func (s unprovenSend) proven(ctx context.Context, held privateReadWriter, read namedRead, diags *diag.Diagnostics) bool {
	_, unproven := unprovenCreate(ctx, held)
	if !unproven {
		return true
	}
	named, uid, found, readDiags := read(ctx)
	diags.Append(readDiags...)
	var finding string
	switch {
	case readDiags.HasError():
		finding = "failed"
	case !found:
		finding = "answered 404"
	case named != s.create.id:
		finding = foundNamed(named)
	case uid == "":
		finding = "found one that names no UID"
	default:
		diags.Append(recordUID(ctx, held, uid)...)
		diags.Append(unprovenCreateKey.clear(ctx, held)...)
		return !diags.HasError()
	}
	addUnprovenRead(diags, s.create, finding, s.reading, s.outcome)
	return false
}

// provenForDelete is false when a delete must stop before sending anything.
// An absent object cannot establish a generated UID.
func provenForDelete(ctx context.Context, held privateReadWriter, create unprovenCreateID, read namedRead, diags *diag.Diagnostics) bool {
	return unprovenSend{create: create,
		reading: "Reading it before the delete", outcome: "The destroy sent nothing to it, and the resource stays in state."}.
		proven(ctx, held, read, diags)
}

// provenForUpdate is false when an update must stop before sending anything.
// `terraform untaint` and an apply with -refresh=false reach it with no
// refresh first. A 404 stops it too, since there's nothing to update.
func provenForUpdate[M any](ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse,
	create unprovenCreateID, read namedRead) bool {
	if resp.Private == nil {
		resp.Private = req.Private
	}
	send := unprovenSend{create: create,
		reading: "Reading it before the update", outcome: "The update sent nothing to it, and state is left as it is."}
	if send.proven(ctx, resp.Private, read, &resp.Diagnostics) {
		return true
	}
	prior := decodeModel[M](ctx, req.State.Get, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
	return false
}

func addUnprovenRead(diags *diag.Diagnostics, create unprovenCreateID, finding, reading, outcome string) {
	diags.AddError(fmt.Sprintf("Could not confirm the %s is the one this configuration created", create.kind),
		redactDiagnosticText(withoutUnprovenID(fmt.Sprintf("An earlier create for %s %q couldn't confirm which object it made, so "+
			"state kept that ID with no UID. %s %s, so it can't show it's the one that create "+
			"made. %s\n\n"+
			"Follow these steps, %s. %s\n\n"+
			"If it isn't, `terraform state rm <address>` alone drops it from state and sends nothing. "+
			"A later create attempt can still fail with an ID conflict.",
			create.kind, create.id, reading, finding, outcome, addressHint(ResourceName(create.resource)), reimportSteps(create.importID, "id")),
			create.id)+" "+unprovenIDWhereabouts))
}

const unprovenIDPlaceholder = "<generated-id>"

const unprovenIDWhereabouts = "This message shows " + unprovenIDPlaceholder + " in place of the ID, since it " +
	"isn't proven yet. `terraform state show <address>` gives it."

const keptUnprovenIDAdvice = "State records the generated ID so that the next run reads it back rather than " +
	"creating another. Terraform marks it tainted: if the next plan finds it and proposes to " +
	"replace it, `terraform untaint` keeps it as it is. " + unprovenIDWhereabouts

func hideUnprovenID(diags diag.Diagnostics, id string) diag.Diagnostics {
	var out diag.Diagnostics
	for _, d := range diags {
		summary, detail := withoutUnprovenID(d.Summary(), id), withoutUnprovenID(d.Detail(), id)
		switch {
		case summary == d.Summary() && detail == d.Detail():
			out.Append(d)
			continue
		case !strings.Contains(detail, unprovenIDWhereabouts):
			detail += "\n\n" + unprovenIDWhereabouts
		}
		var rewritten diag.Diagnostic = diag.NewWarningDiagnostic(summary, detail)
		if d.Severity() == diag.SeverityError {
			rewritten = diag.NewErrorDiagnostic(summary, detail)
		}
		if attributed, ok := d.(diag.DiagnosticWithPath); ok {
			rewritten = diag.WithPath(attributed.Path(), rewritten)
		}
		out.Append(rewritten)
	}
	return out
}

func withoutUnprovenID(text, id string) string {
	if id == "" {
		return text
	}
	return strings.ReplaceAll(text, id, unprovenIDPlaceholder)
}

func foundNamed(named string) string {
	if named == "" {
		return "found one that names no ID"
	}
	return fmt.Sprintf("found one that names another ID, %q", named)
}

// foundInstead is the object a refresh found under a row's ID, when the row held
// another one and was dropped. Two projects can have one ID, so the UID is part
// of it.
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
	return uidAttributeWithRefresh(kind, fmt.Sprintf("drops the %s from state with a warning rather than adopting the other one.", kind))
}

func uidAttributeWithRefresh(kind, refresh string) schema.StringAttribute {
	return schema.StringAttribute{
		Computed:            true,
		MarkdownDescription: uidDescription(kind) + " A refresh that finds another uid under `id` " + refresh,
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

func receiptDigestSchema(kind string) schema.StringAttribute {
	return computedStringUseStateForUnknown(fmt.Sprintf("Digest of the %s's create receipt, null without one. "+
		"The provider checks it before it deletes a tainted %s.", kind, kind))
}

func tokenDigestSchema(kind string) schema.StringAttribute {
	return computedStringUseStateForUnknown(fmt.Sprintf("Digest of the create token recorded for the %s, never the token itself. "+
		"It's null in state from an earlier version until a refresh fills it. "+
		"The provider checks it before it deletes a tainted %s.", kind, kind))
}

func uidDataSourceAttribute(kind string) dsschema.StringAttribute {
	return computedString(uidDescription(kind))
}
