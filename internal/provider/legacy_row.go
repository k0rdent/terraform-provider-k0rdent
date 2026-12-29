package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// legacyRows recovers UIDs lost during interrupted v0.1.0 changes. A normal
// v0.1.0 row stores its UID only in private data. If Core omits that data
// during deletion, the provider needs a plan marker to tell whether the UID
// was already missing. This version marks rows created
// without a UID separately.
type legacyRows struct {
	mu     sync.Mutex
	types  map[string]tftypes.Type
	warned map[string]bool
}

var (
	// assumedUIDKey marks a UID inferred from the live object during refresh.
	// Core drops refresh warnings during destroy, so the destroy plan
	// repeats the warning.
	assumedUIDKey = privateKey[bool]{"assumed_uid", "the UID taken for a row from v0.1.0"}
	// noUIDKey passes the missing UID marker from plan to delete for a destroy
	// or replacement of an empty row. The delete for a tainted row doesn't
	// receive the marker.
	noUIDKey = privateKey[bool]{"no_uid", "the plan's word that no UID was recorded"}
	// createdWithoutUIDKey marks a row that a create of this version saved
	// before it knew the UID.
	createdWithoutUIDKey = privateKey[bool]{"created_without_uid", "the create that got no UID"}
)

func (l *legacyRows) typeOf(ctx context.Context, server tfprotov6.ProviderServer, typeName string) (tftypes.Type, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.types == nil {
		got, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
		if err != nil {
			return nil, err
		}
		l.types = make(map[string]tftypes.Type, len(got.ResourceSchemas))
		for name, s := range got.ResourceSchemas {
			l.types[name] = s.ValueType()
		}
	}
	t, ok := l.types[typeName]
	if !ok {
		return nil, fmt.Errorf("no resource type %q", typeName)
	}
	return t, nil
}

func (l *legacyRows) row(ctx context.Context, server tfprotov6.ProviderServer, typeName string, state *tfprotov6.DynamicValue) (legacyRow, bool) {
	suffix, managed := strings.CutPrefix(typeName, ResourcePrefix())
	if _, recovers := legacyFixed[suffix]; !managed || !recovers || state == nil {
		return legacyRow{}, false
	}
	t, err := l.typeOf(ctx, server, typeName)
	if err != nil {
		return legacyRow{}, false
	}
	value, err := state.Unmarshal(t)
	if err != nil || value.IsNull() {
		return legacyRow{}, false
	}
	row := legacyRow{suffix: suffix}
	if value.As(&row.values) != nil {
		return legacyRow{}, false
	}
	return row, true
}

// lost reports a row that v0.1.0 left without its UID.
func (r legacyRow) lost(ctx context.Context, private rawPrivate) bool {
	return r.unidentified(ctx, private) && !r.hasAddedAttributes()
}

// unidentified reports whether a row lacks both a UID and a marker from a
// create or import in this version.
func (r legacyRow) unidentified(ctx context.Context, private rawPrivate) bool {
	if r.text("uid") != "" || heldUID(ctx, private) != "" {
		return false
	}
	created, _ := createdWithoutUIDKey.get(ctx, private)
	return !created && !explicitImport(ctx, private)
}

// hasAddedAttributes reports whether the row holds a value that v0.1.0 had no
// attribute for.
func (r legacyRow) hasAddedAttributes() bool {
	for _, step := range stateHistories[r.suffix].steps {
		for name := range step.addedLater {
			if v, found := r.values[name]; found && !v.IsNull() && !slices.Contains(inFirstRelease, name) {
				return true
			}
		}
	}
	return false
}

// inFirstRelease lists the attributes present in v0.1.0 that stateHistories
// adds in a later step.
var inFirstRelease = []string{nameSSHPublicKeysWO, "on_failed"}

// find reads the row's object as an import would, and returns its UID only if
// nothing in the answer contradicts the row.
func (l *legacyRows) find(ctx context.Context, server tfprotov6.ProviderServer, row legacyRow, state *tfprotov6.DynamicValue) (string, *tfprotov6.ReadResourceResponse, error) {
	private, err := setPrivateKey(nil, importingKey.name)
	if err != nil {
		return "", nil, err
	}
	seen := &legacyAnswer{id: row.objectID()}
	resp, err := server.ReadResource(context.WithValue(ctx, legacyAnswerKey{}, seen),
		&tfprotov6.ReadResourceRequest{TypeName: row.typeName(), CurrentState: state, Private: private})
	if err != nil || protocolFailed(resp.Diagnostics) {
		return "", resp, err
	}
	live, found := l.row(ctx, server, row.typeName(), resp.NewState)
	if !found {
		return "", resp, nil
	}
	if why := row.contradiction(live, seen); why != nil {
		resp.Diagnostics = []*tfprotov6.Diagnostic{row.refusal(why)}
		return "", resp, nil
	}
	return live.text("uid"), resp, nil
}

func (l *legacyRows) withUID(ctx context.Context, server tfprotov6.ProviderServer, row legacyRow, uid string) (*tfprotov6.DynamicValue, error) {
	t, err := l.typeOf(ctx, server, row.typeName())
	if err != nil {
		return nil, err
	}
	values := maps.Clone(row.values)
	values["uid"] = tftypes.NewValue(tftypes.String, uid)
	state, err := tfprotov6.NewDynamicValue(t, tftypes.NewValue(t, values))
	return &state, err
}

func (l *legacyRows) read(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	ask := *req
	ask.Private = withoutPrivateKeys(req.Private, assumedUIDKey.name)
	row, ok := l.row(ctx, server, req.TypeName, req.CurrentState)
	if !ok || !row.lost(ctx, req.Private) {
		resp, err := server.ReadResource(ctx, &ask)
		if err != nil {
			return nil, err
		}
		return resp, l.keepRecordedUID(ctx, server, req, resp)
	}
	uid, found, err := l.find(ctx, server, row, req.CurrentState)
	if err != nil {
		return nil, err
	}
	if uid == "" {
		l.once(row.warningKey())
		if _, exists := l.row(ctx, server, req.TypeName, found.NewState); exists {
			// The refusal is a warning, and the row stays as it was.
			found.NewState, found.Private = req.CurrentState, req.Private
		}
		return found, nil
	}
	if ask.CurrentState, err = l.withUID(ctx, server, row, uid); err != nil {
		return nil, err
	}
	resp, err := server.ReadResource(ctx, &ask)
	if err != nil || protocolFailed(resp.Diagnostics) {
		return resp, err
	}
	l.warn(&resp.Diagnostics, row, uid)
	resp.Private, err = setPrivateKey(resp.Private, assumedUIDKey.name)
	return resp, err
}

// keepRecordedUID copies the UID from private data into a row that refresh
// left unchanged, for example after cluster replacement. Core omits private
// data when deleting a tainted row, so the provider needs the saved UID to
// distinguish the original cluster from its replacement.
func (l *legacyRows) keepRecordedUID(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ReadResourceRequest, resp *tfprotov6.ReadResourceResponse) error {
	held := heldUID(ctx, rawPrivate(req.Private))
	kept, ok := l.row(ctx, server, req.TypeName, resp.NewState)
	if held == "" || !ok || kept.text("uid") != "" {
		return nil
	}
	state, err := l.withUID(ctx, server, kept, held)
	resp.NewState = state
	return err
}

func (l *legacyRows) plan(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	resp, err := server.PlanResourceChange(ctx, req)
	if err != nil {
		return nil, err
	}
	row, exists := l.row(ctx, server, req.TypeName, req.PriorState)
	next, kept := l.row(ctx, server, req.TypeName, resp.PlannedState)
	if !exists {
		return resp, nil
	}
	if changes := !kept || !next.values["uid"].IsKnown(); changes && row.lost(ctx, req.PriorPrivate) && l.once(row.warningKey()) {
		resp.Diagnostics = append(resp.Diagnostics, row.uncheckedWarning())
	}
	if kept {
		return resp, nil
	}
	if assumed, _ := assumedUIDKey.get(ctx, rawPrivate(req.PriorPrivate)); assumed {
		l.warn(&resp.Diagnostics, row, row.text("uid"))
	}
	if row.unidentified(ctx, req.PriorPrivate) {
		resp.PlannedPrivate, err = setPrivateKey(resp.PlannedPrivate, noUIDKey.name)
	}
	return resp, err
}

func (l *legacyRows) apply(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	row, exists := l.row(ctx, server, req.TypeName, req.PriorState)
	if !exists {
		return l.create(ctx, server, req)
	}
	planned, kept := l.row(ctx, server, req.TypeName, req.PlannedState)
	marked, _ := noUIDKey.get(ctx, rawPrivate(req.PlannedPrivate))
	if !kept && !marked && row.unidentified(ctx, req.PlannedPrivate) {
		// Without a new state, Core keeps the row and its private data.
		return &tfprotov6.ApplyResourceChangeResponse{Diagnostics: []*tfprotov6.Diagnostic{row.needsRefresh()}}, nil
	}
	if !row.lost(ctx, req.PlannedPrivate) || kept && planned.values["uid"].IsKnown() {
		return server.ApplyResourceChange(ctx, req)
	}
	uid, found, err := l.find(ctx, server, row, req.PriorState)
	if err != nil {
		return nil, err
	}
	if uid == "" {
		return l.unrecovered(ctx, server, req, found, kept), nil
	}
	ask := *req
	if ask.PriorState, err = l.withUID(ctx, server, row, uid); err != nil {
		return nil, err
	}
	if ask.PlannedPrivate, err = setPrivateValue(req.PlannedPrivate, uidKey.name, uid); err != nil {
		return nil, err
	}
	resp, err := server.ApplyResourceChange(ctx, &ask)
	if err == nil {
		l.warn(&resp.Diagnostics, row, uid)
	}
	return resp, err
}

// unrecovered stops the change if the provider can't match the live object to
// the row. A delete succeeds if the object is already gone.
func (l *legacyRows) unrecovered(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ApplyResourceChangeRequest, found *tfprotov6.ReadResourceResponse, kept bool) *tfprotov6.ApplyResourceChangeResponse {
	_, exists := l.row(ctx, server, req.TypeName, found.NewState)
	resp := &tfprotov6.ApplyResourceChangeResponse{Diagnostics: found.Diagnostics}
	switch {
	case protocolFailed(found.Diagnostics):
	case exists:
		for _, d := range resp.Diagnostics {
			d.Severity = tfprotov6.DiagnosticSeverityError
		}
	case kept:
		resp.Diagnostics = []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: "The object is gone",
			Detail: "The platform has no object under the ID in state. Plan again with a refresh."}}
	default:
		resp.NewState = req.PlannedState
	}
	return resp
}

func (l *legacyRows) create(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	resp, err := server.ApplyResourceChange(ctx, req)
	if err != nil {
		return nil, err
	}
	if made, ok := l.row(ctx, server, req.TypeName, resp.NewState); ok && made.lost(ctx, resp.Private) {
		resp.Private, err = setPrivateKey(resp.Private, createdWithoutUIDKey.name)
	}
	return resp, err
}

// warn reports once per UID that the provider assumed the live object was the
// one recorded in state.
func (l *legacyRows) warn(diags *[]*tfprotov6.Diagnostic, row legacyRow, uid string) {
	if l.once("took " + uid) {
		*diags = append(*diags, row.assumedWarning(uid))
	}
}

// warningKey names a row among all kinds, organizations, projects and parents,
// so that two objects with one ID each get their warning.
func (r legacyRow) warningKey() string {
	return strings.Join([]string{"refused", r.suffix, r.text("region"), r.text("organization_id"), r.text("project"),
		r.text(nameNetwork), r.text("vpc"), r.objectID()}, " ")
}

func (l *legacyRows) once(what string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.warned == nil {
		l.warned = map[string]bool{}
	}
	first := !l.warned[what]
	l.warned[what] = true
	return first
}

func (r legacyRow) needsRefresh() *tfprotov6.Diagnostic {
	return &tfprotov6.Diagnostic{
		Severity: tfprotov6.DiagnosticSeverityError,
		Summary:  "This resource needs a refresh before it's replaced",
		Detail: fmt.Sprintf("Its row has no UID for %q, and Terraform doesn't give the provider the rest of what state recorded when it replaces a resource. "+
			"Nothing was changed or deleted. Run the command again without `-refresh=false`. "+
			"If a run with a refresh ends the same way, run `terraform state rm <address>`, and import the object if it's yours.", r.objectID()),
	}
}

func (r legacyRow) uncheckedWarning() *tfprotov6.Diagnostic {
	return &tfprotov6.Diagnostic{
		Severity: tfprotov6.DiagnosticSeverityWarning,
		Summary:  "The apply has to find out whether the object is this one",
		Detail: fmt.Sprintf("Provider v0.1.0 was stopped during a change and left %q in state without its UID. This plan made no refresh. "+
			"The apply compares the object under that ID with state before it changes or deletes it. It can't tell your object from another "+
			"with the same ID and settings. To see the result first, plan with a refresh.", r.objectID()),
	}
}

func (r legacyRow) refusal(why error) *tfprotov6.Diagnostic {
	return &tfprotov6.Diagnostic{
		Severity: tfprotov6.DiagnosticSeverityWarning,
		Summary:  "Could not recover a row from v0.1.0",
		Detail: fmt.Sprintf("Provider v0.1.0 was stopped during a change and left %q in state without its UID. "+
			"The object under that ID can't be taken for it: %s.\n\nThe provider won't change or delete the object. "+
			"The next refresh tries again. If the object is yours, run `terraform state rm <address>` and import it. If it isn't, only run `terraform state rm <address>`.",
			r.objectID(), why),
	}
}

func (r legacyRow) assumedWarning(uid string) *tfprotov6.Diagnostic {
	return &tfprotov6.Diagnostic{
		Severity: tfprotov6.DiagnosticSeverityWarning,
		Summary:  "Took the object under this ID for the one in state",
		Detail: fmt.Sprintf("Provider v0.1.0 was stopped during a change and left %q in state without its UID. "+
			"The object under that ID matches everything state recorded that can't change in place, so the "+
			"provider takes it for the same one and records its UID, %s. If someone deleted the original since then and "+
			"made another with the same ID and settings, this is theirs. In that case, don't apply. "+
			"Run `terraform state rm <address>` instead.", r.objectID(), uid),
	}
}

func protocolFailed(diags []*tfprotov6.Diagnostic) bool {
	for _, d := range diags {
		if d != nil && d.Severity == tfprotov6.DiagnosticSeverityError {
			return true
		}
	}
	return false
}

// rawPrivate reads the private data of a protocol request, which the framework
// keeps as a JSON object of byte strings.
type rawPrivate []byte

func (p rawPrivate) decode() (map[string][]byte, error) {
	keys := map[string][]byte{}
	if len(p) == 0 {
		return keys, nil
	}
	if err := json.Unmarshal(p, &keys); err != nil {
		return nil, errors.New("the private data isn't a JSON object")
	}
	return keys, nil
}

// GetKey implements privateState.
func (p rawPrivate) GetKey(_ context.Context, key string) ([]byte, diag.Diagnostics) {
	keys, err := p.decode()
	if err != nil {
		return nil, diag.Diagnostics{diag.NewErrorDiagnostic("Could not read private data", err.Error())}
	}
	return keys[key], nil
}

func setPrivateKey(private []byte, name string) ([]byte, error) {
	return setPrivateValue(private, name, true)
}

func setPrivateValue(private []byte, name string, value any) ([]byte, error) {
	keys, err := rawPrivate(private).decode()
	if err != nil {
		return nil, err
	}
	if keys[name], err = json.Marshal(value); err != nil {
		return nil, err
	}
	return json.Marshal(keys)
}

func withoutPrivateKeys(private []byte, names ...string) []byte {
	keys, err := rawPrivate(private).decode()
	if err != nil || !slices.ContainsFunc(names, func(name string) bool { return keys[name] != nil }) {
		return private
	}
	maps.DeleteFunc(keys, func(name string, _ []byte) bool { return slices.Contains(names, name) })
	out, err := json.Marshal(keys)
	if err != nil {
		return private
	}
	return out
}
