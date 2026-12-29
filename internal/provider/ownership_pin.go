package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

var tagsKey = privateKey[tagProof]{"ownership_digests", "the create token and receipt digests"}
var importingKey = privateKey[bool]{"importing", "the explicit import request"}

func pinCreate(ctx context.Context, p privateWriter, uid, token, receipt string, ds *diag.Diagnostics) {
	ds.Append(recordUID(ctx, p, uid)...)
	ds.Append(tagsKey.set(ctx, p, proofFor(token, receipt))...)
}

type objectPin struct {
	target      clusterTarget
	id, uid     string
	importID    string
	proof       tagProof
	learnToken  bool
	updating    bool
	keptFailure bool
	// refusals counts the answers for this object that checkWire refused:
	// another identity, scope or receipt. A create's final read that one
	// refused received another object, which an interrupt mustn't hide.
	refusals atomic.Int32
	// lost is set once a refused answer showed the object replaced, failed or
	// going away, so nothing is left to keep.
	lost atomic.Bool
}

func heldPin(ctx context.Context, p privateState, t clusterTarget, id, uid string) *objectPin {
	if held := heldUID(ctx, p); held != "" {
		uid = held
	}
	proof, ok := tagsKey.get(ctx, p)
	if !ok {
		receipt, _ := ownershipReceiptKey.get(ctx, p)
		proof.Receipt = receiptDigest(receipt)
	}
	return &objectPin{target: t, id: id, uid: uid, proof: proof, learnToken: !ok}
}

// scopedPin falls back to the row's own receipt digest, for a delete planned
// with no private data.
func scopedPin(ctx context.Context, p privateState, t clusterTarget, s scopedFields) *objectPin {
	pin := heldPin(ctx, p, t, s.id, s.uid)
	pin.proof.Receipt = cmp.Or(pin.proof.Receipt, s.receiptDigest)
	return pin
}

// Earlier releases stored only the UID. Bind the first token (including
// absence) for subsequent reads and retries. A new receipt still means a
// transfer, even for an owner that never had a receipt.
func (p *objectPin) matchTags(got tagProof) error {
	if got.Receipt != p.proof.Receipt {
		return errors.New("the create receipt changed. Verify ownership before retrying")
	}
	if p.learnToken {
		p.proof.Token = got.Token
		p.learnToken = false
	}
	if got.Token != p.proof.Token {
		return fmt.Errorf("the create token changed. The object's %q tag no longer holds the value state recorded. "+
			"Something outside this state may have replaced the object's tags, or may own the object now. "+
			"Retrying gives the same error until state records the new value. %s", createTokenTag(), reimportSteps(p.importTarget(), "id"))
	}
	return nil
}

// importTarget is the import ID, with a placeholder where the row has no ID.
func (p *objectPin) importTarget() string {
	format := cmp.Or(p.importID, scopedImportID(p.target)("<id>"))
	return strings.Replace(format, "<id>", cmp.Or(p.id, "<id>"), 1)
}

// claimable reports whether another address could have claimed the object. A
// claim needs the object's create token, so one that never had a token has
// only this owner, and its delete needs no shared store. State from earlier
// releases doesn't say whether there was one, so it counts as claimable.
func (p *objectPin) claimable() bool { return p.learnToken || p.proof != tagProof{} }

func (p *objectPin) match(w wireOwner) error {
	switch {
	case p.id == "" || p.uid == "":
		return errMissingProof
	case w.ID != p.id:
		return errors.New("the returned ID does not match the requested ID")
	case w.UID != p.uid:
		return p.uidFailure(w.UID)
	}
	if err := w.scope(p.target, p.id); err != nil {
		return err
	}
	return p.matchTags(w.proof())
}

type pinUIDError struct{ message string }

func (e pinUIDError) Error() string { return e.message }

func (p *objectPin) uidFailure(got string) error {
	if got == "" {
		return pinUIDError{fmt.Sprintf("The platform returned no uid for %q. The provider can't confirm it's the same object. Run `terraform apply -refresh-only`, then retry", p.id)}
	}
	reason := "The object changed identity"
	if p.updating {
		reason += " before the update"
	}
	return pinUIDError{fmt.Sprintf("%s. Reading %q found another object under that ID (UID %q, recorded UID %q). Run a fresh plan to reconcile state", reason, p.id, got, p.uid)}
}

type pinKey struct{}

func watchPin(ctx context.Context, p *objectPin) context.Context {
	return context.WithValue(ctx, pinKey{}, p)
}
func watchedPin(ctx context.Context) *objectPin {
	p, ok := ctx.Value(pinKey{}).(*objectPin)
	if !ok {
		return nil
	}
	return p
}

func checkedRead[T any](t clusterTarget, id string, read stateRead[T]) stateRead[T] {
	return func(ctx context.Context) (*T, *http.Response, []byte, error) {
		got, resp, raw, err := read(ctx)
		if got != nil && err == nil {
			if err = checkWire(ctx, t, id, raw, resp); err != nil {
				return nil, resp, raw, err
			}
		}
		return got, resp, raw, err
	}
}

func verifyLive[T any](ctx context.Context, p *objectPin, read stateRead[T], allow func(T) error) error {
	if p.uid == "" {
		return errMissingHeldUID(cmp.Or(p.importID, scopedImportID(p.target)("<id>")), "id")
	}
	got, response, raw, err := read(ctx)
	if isNotFound(response, raw) {
		return errDeleteTargetGone
	}
	if err != nil {
		return err
	}
	if got == nil {
		return errors.New("could not confirm the object before writing. Verify ownership and plan again")
	}
	var w wireOwner
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	if err := p.match(w); err != nil {
		return err
	}
	if w.State == "" && w.Status == "" {
		return errors.New("the read returned no lifecycle state. Verify readiness before retrying")
	}
	if w.State == stateDeleting || w.State == deletedState || w.Status == stateDeleting || w.Status == deletedState {
		return fmt.Errorf("%w. Wait for 404 before planning again", errDeleteUnderWay)
	}
	return p.checkLifecycle(ctx, w, func() error { return allow(*got) })
}

func allowDelete[T any](T) error { return nil }

// List runs ImportState and Read without framework private storage.
type listImportKey struct{}

func explicitImport(ctx context.Context, private privateState) bool {
	importing, _ := importingKey.get(ctx, private)
	return importing || ctx.Value(listImportKey{}) == true
}

func (p *objectPin) checkLifecycle(ctx context.Context, w wireOwner, allow func() error) error {
	if ctx.Value(admissionKey{}) == nil {
		if p.keptFailure && w.State == failedState {
			return nil
		}
		return allow()
	}
	err := allow()
	if err != nil && (w.State == creatingState || w.State == updatingState) {
		return errAdmissionBusy
	}
	return err
}

// Check the original JSON too. Some SDK projections omit scope fields.
func checkWire(ctx context.Context, t clusterTarget, id string, raw []byte, response *http.Response) error {
	p := watchedPin(ctx)
	if p == nil || p.id != id {
		return checkWireAgainst(nil, t, id, raw, response)
	}
	err := checkWireAgainst(p, t, id, raw, response)
	if err != nil {
		p.refusals.Add(1)
		var mismatch pinUIDError
		var w wireOwner
		if errors.As(err, &mismatch) || json.Unmarshal(raw, &w) == nil && !keepableState(w.State) {
			p.lost.Store(true)
		}
	}
	return err
}

func checkWireAgainst(p *objectPin, t clusterTarget, id string, raw []byte, response *http.Response) error {
	var w wireOwner
	if err := json.Unmarshal(raw, &w); err != nil {
		return err
	}
	if err := w.scope(t, id); err != nil {
		return err
	}
	if err := w.checkRoute(response); err != nil {
		return err
	}
	if p != nil {
		return p.match(w)
	}
	return nil
}
