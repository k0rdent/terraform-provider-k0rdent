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

// nextTokenKey holds the digest of a create token from before the write that
// puts it on the cluster until a read shows it there. An update that stops in
// between, or loses the answer, would otherwise refuse its own token.
var nextTokenKey = privateKey[string]{"next_token_digest", "the create token being written"}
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
	nextToken   string // The digest of a token this state may have written.
	updating    bool
	keptFailure bool
	// canAdoptOnly is set for a cluster, whose adopt_only also refuses an
	// object with another token, even after an import.
	canAdoptOnly bool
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
	pin.recallToken(s.tokenDigest)
	return pin
}

// recallToken takes the token digest from the row when private data has none.
func (p *objectPin) recallToken(digest string) {
	if !p.learnToken || digest == "" {
		return
	}
	p.learnToken = false
	if digest != tokenDigest("") {
		p.proof.Token = digest
	}
}

// Earlier releases stored only the UID. Bind the first token (including
// absence) for subsequent reads and retries. A new receipt still means a
// transfer, even for an owner that never had a receipt.
func (p *objectPin) matchTags(got tagProof) error {
	if got.Receipt != p.proof.Receipt {
		return p.receiptFailure(got.Receipt)
	}
	if p.learnToken {
		p.proof.Token = got.Token
		p.learnToken = false
	}
	if p.nextToken != "" && got.Token == p.nextToken {
		p.proof.Token = got.Token
	}
	if got.Token != p.proof.Token {
		return fmt.Errorf("the create token changed. The object's %q tag no longer holds the value state recorded. "+
			"Something outside this state may have replaced the object's tags. "+
			"Retrying gives the same error until state records the new value. %s", createTokenTag(), p.recoverySteps())
	}
	return nil
}

func (p *objectPin) receiptFailure(got string) error {
	if got == "" {
		return p.missingReceipt()
	}
	return fmt.Errorf("the create receipt changed. The object's %q tag holds another value than state recorded. %s",
		derivedOwnershipTag, p.recoverySteps())
}

func (p *objectPin) missingReceipt() error {
	return fmt.Errorf("%w. The object's %q tag is gone. Something outside this state may have replaced the object's tags. "+
		"Retrying gives the same error until the platform reports the original tag or state records the change. %s",
		errMissingCreateReceipt, derivedOwnershipTag, p.recoverySteps())
}

// recoverySteps follows a statement of what changed. The provider can't see
// whether the row is deposed, so the text covers both.
func (p *objectPin) recoverySteps() string {
	adoptOnly := ""
	if p.canAdoptOnly {
		adoptOnly = "If the configuration sets `adopt_only = true`, remove it before the import. "
	}
	return fmt.Sprintf("Another deployment may own the object now, so check before you import or delete it. "+
		"If one does, leave the object alone and remove it from this state with `terraform state rm <address>`.\n\n"+
		"If Terraform calls the object deposed, that command also removes the row of the object that replaced it. "+
		"When nothing else uses the deposed object, delete it outside Terraform and apply again instead. "+
		"When another deployment owns it, run the command, then import the replacement by its own ID.\n\n"+
		"To keep managing an object that isn't deposed, import it again. %s%s", adoptOnly, reimportSteps(p.importTarget(), "id"))
}

// onlyLostTags reports whether the object merely lost ownership tags, its
// create token among them. A claim needs the live token to match, so nothing
// planned from what was read can take such an object over. With any token still
// on it, a replacement could claim it back from another deployment.
func (p *objectPin) onlyLostTags(got tagProof) bool {
	return got.Token == "" && (got.Receipt == "" || got.Receipt == p.proof.Receipt)
}

func (p *objectPin) warnTagsChanged(ds *diag.Diagnostics, summary string, got tagProof) {
	// A replacement is left out of the promise: the same create token can
	// take the object back.
	const refusal = "An update in place is refused until state records the new tags. " +
		"Don't replace the object until you know who owns it, because a replacement can delete it or take it over. "
	if p.onlyLostTags(got) {
		ds.AddWarning(summary, fmt.Sprintf("%q has the UID state recorded, but its %q tag is gone. "+
			"Something outside this state may have replaced the object's tags. "+
			"The plan shows what the platform reports. %s%s", p.id, createTokenTag(), refusal, p.recoverySteps()))
		return
	}
	ds.AddWarning(summary, fmt.Sprintf("The %q and %q tags on %q no longer hold what state recorded. "+
		"State keeps its earlier values, so this plan doesn't show other changes made to the object. "+
		"To see them, compare `terraform state show <address>` with the object on the platform. %s%s",
		createTokenTag(), derivedOwnershipTag, p.id, refusal, p.recoverySteps()))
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
