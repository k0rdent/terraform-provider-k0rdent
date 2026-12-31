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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var importingKey = privateKey[bool]{"importing", "the explicit import request"}

// objectPin identifies the single object bound to a row. Each read and write
// checks the ID, UID, and scope. Once the row has a UID, these checks no
// longer need the create token.
type objectPin struct {
	target      clusterTarget
	id, uid     string
	importID    string
	updating    bool
	keptFailure bool
	// refusals counts responses checkWire rejected for a different identity or
	// scope. An interruption mustn't hide a mismatch on the final create read.
	refusals atomic.Int32
	// lost is set once a refused answer showed the object replaced, failed or
	// going away, so nothing is left to keep.
	lost atomic.Bool
}

func heldPin(ctx context.Context, p privateState, t clusterTarget, id, uid string) *objectPin {
	return &objectPin{target: t, id: id, uid: cmp.Or(heldUID(ctx, p), uid)}
}

// importTarget is the import ID, with a placeholder where the row has no ID.
func (p *objectPin) importTarget() string {
	format := cmp.Or(p.importID, scopedImportID(p.target)("<id>"))
	return strings.Replace(format, "<id>", cmp.Or(p.id, "<id>"), 1)
}

func (p *objectPin) match(w wireOwner) error {
	switch {
	case p.id == "":
		return errMissingProof
	case p.uid == "":
		return errMissingHeldUID(p.importTarget(), "id")
	case w.ID != p.id:
		return errors.New("the returned ID does not match the requested ID")
	case w.UID != p.uid:
		return p.uidFailure(w.UID)
	}
	return w.scope(p.target, p.id)
}

// pinUIDError refuses an answer whose UID isn't the row's. found names the
// object the answer showed instead, and is empty when it had no UID.
type pinUIDError struct {
	message string
	found   anotherObject
}

func (e pinUIDError) Error() string { return e.message }

// replacedObject is the other object a write's last check found under the ID.
func replacedObject(err error, kind string) (anotherObject, bool) {
	var refused pinUIDError
	if !errors.As(err, &refused) || refused.found.now == "" {
		return anotherObject{}, false
	}
	refused.found.kind = kind
	return refused.found, true
}

func (p *objectPin) uidFailure(got string) error {
	if got == "" {
		return pinUIDError{message: fmt.Sprintf("The platform returned no uid for %q. The provider can't confirm it's the same object. Run `terraform apply -refresh-only`, then retry", p.id)}
	}
	reason := "The object changed identity"
	if p.updating {
		reason += " before the update"
	}
	return pinUIDError{
		message: fmt.Sprintf("%s. Reading %q found another object under that ID (UID %q, recorded UID %q). Run a fresh plan to reconcile state", reason, p.id, got, p.uid),
		found:   anotherObject{id: p.id, held: p.uid, now: got},
	}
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
		if answer := k0rdent.CheckResponse(response, raw); outageError(answer) {
			return answer
		}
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
	if answer, ok := ctx.Value(legacyAnswerKey{}).(*legacyAnswer); ok {
		answer.observe(id, raw)
	}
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
