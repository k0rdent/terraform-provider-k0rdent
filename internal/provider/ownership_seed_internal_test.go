package provider

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const (
	ownedToken   = "token-of-this-configuration"
	foreignToken = "token-of-somebody-else"
	foreignUID   = "00000000-0000-4000-8000-0000feed0000"
	// firstReleaseToken has the form of every token that v0.1.0 made up.
	firstReleaseToken = "0123456789abcdef0123456789abcdef"

	markCreatesSlowly = markerPrefix + "creates-slowly"
	markDeletesSlowly = markerPrefix + "deletes-slowly"
	markCreateFails   = markerPrefix + "create-fails " + markerPrefix + "settles-failed"
)

// with is the kind's configuration with the attributes of one case.
func (w *ownedWorld) with(more map[string]any) map[string]any {
	out := maps.Clone(w.kind.config)
	if w.cell.Kind.AdoptsOnly {
		out["on_create_timeout"] = "keep"
	}
	maps.Copy(out, more)
	return out
}

// takesID reports whether the kind has an `id` to configure.
func (w *ownedWorld) takesID() bool {
	return w.cell.Kind.Name != ownership.VPCSecurityGroups && w.cell.Kind.Name != ownership.Webhook
}

// derivingToken is a token of the cell's own, so the ID derived from it is too.
func (w *ownedWorld) derivingToken() string { return fmt.Sprintf("%s-%d", ownedToken, w.n) }

// earlier is the configuration that made the object.
func (w *ownedWorld) earlier() map[string]any {
	out := map[string]any{}
	if w.takesID() {
		out["id"] = w.id
	}
	if w.cell.Live == ownership.Leftover || w.cell.Proof == ownership.Unnamed {
		// v0.1.0 made both up. The ID is one that no token derives.
		out["id"] = fmt.Sprintf("tf-%016x", w.n)
		out[createTokenAttribute] = firstReleaseToken
		return w.with(out)
	}
	switch w.cell.Proof {
	case ownership.TokenProof:
		out[createTokenAttribute] = ownedToken
	case ownership.DerivedProof, ownership.DerivedLostToken, ownership.DerivedOtherToken:
		out[createTokenAttribute] = w.derivingToken()
		delete(out, "id")
	case ownership.OtherToken, ownership.UIDOtherToken:
		out[createTokenAttribute] = foreignToken
	}
	return w.with(out)
}

// current is the configuration the command runs with.
func (w *ownedWorld) current() map[string]any {
	out := map[string]any{}
	if w.takesID() {
		out["id"] = w.id
	}
	switch w.cell.Proof {
	case ownership.TokenProof, ownership.OtherToken, ownership.LostToken:
		out[createTokenAttribute] = ownedToken
	case ownership.DerivedProof, ownership.DerivedLostToken, ownership.DerivedOtherToken:
		out[createTokenAttribute] = w.derivingToken()
		delete(out, "id")
	case ownership.UIDProof, ownership.UIDOwnedByPlatform:
		out[adoptUIDAttribute] = w.uidToAdopt()
	case ownership.UIDOtherToken, ownership.UIDLostToken:
		out[createTokenAttribute] = ownedToken
		out[adoptUIDAttribute] = w.uidToAdopt()
	case ownership.OtherUID:
		out[adoptUIDAttribute] = foreignUID
	case ownership.Unnamed:
		delete(out, "id")
	}
	switch w.cell.Command {
	case ownership.AdoptOnly, ownership.AdoptOnlyDestroy:
		out[adoptOnlyAttribute] = true
	case ownership.KeepFailed:
		out[onFailedAttribute] = failedKept
	}
	return w.with(out)
}

func (w *ownedWorld) uidToAdopt() string {
	if w.uid != "" {
		return w.uid
	}
	return foreignUID
}

// platformProofs are objects that the platform made for a cluster.
var platformProofs = []ownership.Proof{ownership.OwnedByPlatform, ownership.UIDOwnedByPlatform}

// tokenless reports whether the object must carry no create token.
func (w *ownedWorld) tokenless() bool {
	return w.cell.Kind.Tagged && slices.Contains(slices.Concat(platformProofs, []ownership.Proof{
		ownership.LostToken, ownership.NoProof, ownership.UIDProof, ownership.UIDLostToken, ownership.OtherUID, ownership.DerivedLostToken,
	}), w.cell.Proof)
}

// relabel makes reads show the marks that the cell's proof is about.
func (w *ownedWorld) relabel() {
	if w.uid == "" || w.cell.Live == ownership.Leftover {
		return
	}
	switch {
	case w.tokenless():
		w.p.showAs(w.uid, func(o map[string]any) { delete(o, "tags") })
	case w.cell.Proof == ownership.DerivedOtherToken:
		w.p.showAs(w.uid, func(o map[string]any) { o["tags"] = map[string]any{createTokenTag(): foreignToken} })
	}
	if !slices.Contains(platformProofs, w.cell.Proof) {
		return
	}
	w.p.showAs(w.uid, w.platformMade)
}

// platformMade is how a read shows an object that the platform made.
func (w *ownedWorld) platformMade(o map[string]any) {
	if w.cell.Kind.Name == ownership.SecurityGroup {
		o["ownerKind"] = string(k0rdent.SecurityGroupOwnerKindVpc)
		return
	}
	o["clusterId"] = foreignUID
}

// seed brings the platform and the row to the cell's start.
func (w *ownedWorld) seed() {
	w.t.Helper()
	if w.cell.Row == ownership.EmptyRow {
		w.config = w.with(map[string]any{"id": w.id, createTokenAttribute: ownedToken, adoptOnlyAttribute: true})
		empty := w.core().apply(w.t.Context(), nil)
		if empty.failed() || empty.row == nil {
			w.t.Fatalf("setup: `adopt_only` saved no empty row: %v %v", empty.planErrs, empty.applyErrs)
		}
		w.row = empty.row
	}
	if !w.cell.Kind.Creates {
		w.seedBinding()
	} else {
		w.seedObject()
	}
	w.config = w.current()
	w.p.forget()
	switch w.cell.Live {
	case ownership.Unreadable:
		w.p.refuseReadsOf(w.readPath())
	case ownership.FailingCreate:
		w.window = time.Hour
	}
}

// readPath is what a read of the object asks for.
func (w *ownedWorld) readPath() string {
	if w.cell.Kind.Name == ownership.Webhook {
		return w.kind.collection
	}
	return w.path()
}

func (w *ownedWorld) seedObject() {
	w.t.Helper()
	rowless := w.cell.Row == ownership.NoRow || w.cell.Row == ownership.EmptyRow
	if rowless && w.cell.Live == ownership.Absent {
		return
	}
	made := w.create()
	w.uid = w.liveUID()
	switch w.cell.Row {
	case ownership.NoRow, ownership.EmptyRow:
	case ownership.TaintedRow:
		w.row = &coreRow{value: made.value, private: made.private, tainted: true}
	case ownership.UnboundRow:
		w.row = &coreRow{value: fromFirstRelease(w.t, w.kind.suffix, withoutUID(w.t, made.value))}
	default:
		w.row = &coreRow{value: made.value, private: made.private}
	}
	w.arrive()
	w.relabel()
}

// failsAtOnce reports whether the create itself failed.
func (w *ownedWorld) failsAtOnce() bool {
	return slices.Contains([]ownership.Live{ownership.FailedCreate, ownership.FailingCreate, ownership.FailedUnknown}, w.cell.Live)
}

// create makes the object through the provider, as an earlier run did. A
// create that must not have finished is stopped at the first read after it.
func (w *ownedWorld) create() *coreRow {
	w.t.Helper()
	w.config = w.earlier()
	switch {
	case w.cell.Kind.Name == ownership.Webhook:
		// The fake answers it at once, and it has no display name to mark.
	case w.cell.Live == ownership.Creating, w.cell.Live == ownership.CancelledCreate:
		w.p.marker = markCreatesSlowly
	case w.cell.Live == ownership.Deleting:
		w.p.marker = markDeletesSlowly
	case w.failsAtOnce():
		w.p.marker = markCreateFails
	}
	ctx, stop := context.WithCancel(w.t.Context())
	defer stop()
	unfinished := w.cell.Row == ownership.UnfinishedRow || w.cell.Live == ownership.Creating ||
		w.p.marker == markCreatesSlowly || w.p.marker == markCreateFails
	if unfinished {
		w.p.interruptAfterCreate(stop)
	}
	made := w.core().apply(ctx, nil)
	if made.row == nil {
		w.t.Fatalf("setup: the earlier create left no row: %v %v", made.planErrs, made.applyErrs)
	}
	if !unfinished && made.failed() {
		w.t.Fatalf("setup: the earlier create failed: %v %v", made.planErrs, made.applyErrs)
	}
	w.p.marker = ""
	w.at = rowText(w.t, made.row, "id")
	return made.row
}

// arrive moves the object to the cell's live state.
func (w *ownedWorld) arrive() {
	w.t.Helper()
	switch {
	case w.cell.Live == ownership.Creating:
		if w.cell.Kind.Name == ownership.Webhook {
			// Its create is accepted, and no list has it yet.
			w.p.unlisted = w.uid
		}
		return
	case w.cell.Live == ownership.CancelledCreate:
		w.cancelCreate()
		return
	case w.failsAtOnce():
		w.p.await(w.path(), failedState)
		if w.cell.Live == ownership.FailedUnknown {
			w.p.showAs(w.uid, func(o map[string]any) { delete(o, "operation") })
		}
		return
	}
	settles := w.cell.Kind.Settles
	if settles {
		w.p.await(w.path(), settledState)
	}
	switch w.cell.Live {
	case ownership.FailedLater:
		w.failChange()
	case ownership.Deleting:
		w.p.must(http.MethodDelete, w.path(), nil)
	case ownership.Absent, ownership.Another:
		w.p.must(http.MethodDelete, w.path(), nil)
		if w.cell.Kind.Name != ownership.Webhook {
			w.p.await(w.path(), "")
		} else if w.cell.Row == ownership.UnfinishedRow {
			w.unlistedForLong()
		}
	}
	if w.cell.Live != ownership.Another {
		return
	}
	w.p.must(http.MethodPost, w.p.posted.path, w.p.posted.body)
	if settles {
		w.p.await(w.path(), settledState)
	}
	w.uid = w.liveUID()
}

func (w *ownedWorld) cancelCreate() {
	w.t.Helper()
	op, running := w.p.must(http.MethodGet, w.path()+"?includeStages=true", nil)["operation"].(map[string]any)
	if !running {
		w.t.Fatalf("%s has no operation to cancel", w.path())
	}
	w.p.must(http.MethodPost, w.path()+"/cancel", map[string]any{"executionId": op["executionId"]})
	w.p.await(w.path(), failedState)
}

// failChange fails a change of the object after it was ready.
func (w *ownedWorld) failChange() {
	w.t.Helper()
	const failsOnce = "fake-render-fails-once"
	if w.cell.Kind.Name == ownership.Cluster {
		w.securityGroup(failsOnce)
		w.p.must(http.MethodPatch, w.path(), map[string]any{"securityGroups": []any{failsOnce}})
		w.p.await(w.path(), failedState)
		return
	}
	w.p.showAs(w.uid, func(o map[string]any) {
		if o["state"] != settledState {
			return
		}
		o["state"], o["stateReason"], o["stateMessage"] = failedState, "INTERNAL", "the platform lost it"
		if w.cell.Kind.Name == ownership.InstanceGroup {
			o["executionId"] = "a-later-execution"
		}
	})
}

// unlistedForLong ends the time in which a new subscription may be missing
// from the list.
func (w *ownedWorld) unlistedForLong() {
	w.t.Helper()
	private, err := setPrivateValue(w.row.private, webhookPendingUntilKey.name, time.Now().Add(-time.Minute))
	if err != nil {
		w.t.Fatal(err)
	}
	w.row.private = private
}

// seedBinding makes the cell of the security groups on a VPC. The VPC goes
// and comes back with the cluster that owns it.
func (w *ownedWorld) seedBinding() {
	w.t.Helper()
	w.uid = w.liveUID()
	if w.cell.Row != ownership.NoRow {
		w.bindEarlier()
	}
	switch w.cell.Live {
	case ownership.Creating:
		if w.cell.Row != ownership.UnfinishedRow {
			w.p.must(http.MethodPost, w.path(), map[string]any{"securityGroups": []any{"guard"}})
		}
	case ownership.FailedLater:
		w.failChange()
	case ownership.Deleting:
		w.p.await(w.path(), settledState)
		w.p.showAs(w.uid, func(o map[string]any) { o["state"] = stateDeleting })
		const readsBeforeItIsGone = 5
		w.p.goesAway(w.path(), readsBeforeItIsGone)
	case ownership.Absent:
		w.p.await(w.path(), settledState)
		w.dropOwner()
	case ownership.Another:
		w.p.await(w.path(), settledState)
		w.replaceVPC()
	}
}

func (w *ownedWorld) bindEarlier() {
	w.t.Helper()
	w.config = w.current()
	ctx, stop := context.WithCancel(w.t.Context())
	defer stop()
	if w.cell.Row == ownership.UnfinishedRow {
		w.p.interruptAfterCreate(stop)
	}
	made := w.core().apply(ctx, nil)
	if made.row == nil {
		w.t.Fatalf("setup: the earlier binding left no row: %v %v", made.planErrs, made.applyErrs)
	}
	w.row = &coreRow{value: made.row.value, private: made.row.private, tainted: w.cell.Row == ownership.TaintedRow}
}

func (w *ownedWorld) dropOwner() {
	w.t.Helper()
	owner := w.scope() + "/compute/clusters/owner"
	w.p.must(http.MethodDelete, owner, nil)
	w.p.await(owner, "")
}

// replaceVPC puts another VPC under the name, with other groups on it.
func (w *ownedWorld) replaceVPC() {
	w.t.Helper()
	w.dropOwner()
	w.p.must(http.MethodPost, w.scope()+"/compute/clusters", map[string]any{
		"id": "owner", "clusterType": ownedRegionPath + "/compute/cluster-types/gpu-training",
	})
	w.p.await(w.scope()+"/compute/clusters/owner", settledState)
	w.p.must(http.MethodPost, w.path(), map[string]any{"securityGroups": []any{othersGroup}})
	w.p.await(w.path(), settledState)
	w.uid = w.liveUID()
}

func (w *ownedWorld) scope() string {
	return ownedRegionPath + "/projects/" + fmt.Sprint(w.kind.config[nameProject])
}

// fromFirstRelease is a row without the values v0.1.0 had no attribute for.
func fromFirstRelease(t interface{ Fatal(args ...any) }, suffix string, row tftypes.Value) tftypes.Value {
	var values map[string]tftypes.Value
	if err := row.As(&values); err != nil {
		t.Fatal(err)
	}
	for _, step := range stateHistories[suffix].steps {
		for name := range step.addedLater {
			if v, found := values[name]; found && !slices.Contains(inFirstRelease, name) {
				values[name] = tftypes.NewValue(v.Type(), nil)
			}
		}
	}
	return tftypes.NewValue(row.Type(), values)
}

// withoutUID is a row as v0.1.0 could leave it.
func withoutUID(t interface{ Fatal(args ...any) }, row tftypes.Value) tftypes.Value {
	uid := tftypes.NewAttributePath().WithAttributeName("uid")
	out, err := tftypes.Transform(row, func(at *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if at.Equal(uid) {
			return tftypes.NewValue(v.Type(), nil), nil
		}
		return v, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
