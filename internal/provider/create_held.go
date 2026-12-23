package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// heldAnswer is the last answer that proved a create's object: the create's
// own response while it names a UID, the lookup that proved a create whose
// response didn't, then each read of the create's wait that answered. Those
// reads are pinned to the create's UID. A create whose wait stops decides and
// records from this answer, since nothing is read after a stop.
type heldAnswer[T any] struct {
	last *T
	// uid is the UID last names when it came before the wait. A read of the
	// wait holds "", since its pin already ties it to the create's UID.
	uid string
}

// answeredWith holds a create's answer, or a lookup's, when it names a UID and
// was read without error.
func (h *heldAnswer[T]) answeredWith(body *T, uid string, err error) {
	if body != nil && err == nil && uid != "" {
		h.last, h.uid = body, uid
	}
}

// through is read, holding each answer it gives.
func (h *heldAnswer[T]) through(read stateRead[T]) stateRead[T] {
	if h == nil {
		return read
	}
	return func(ctx context.Context) (*T, *http.Response, []byte, error) {
		body, resp, raw, err := read(ctx)
		if body != nil && err == nil {
			h.last, h.uid = body, ""
		}
		return body, resp, raw, err
	}
}

// heldCreate is what a create's held answer gives its finish, for the object
// with a UID: the failure the answer showed, and what a refresh would project
// from that answer, read again without a request. shown comes from any answer
// for that UID. ok reports that projected is that answer's projection, and is
// false without one.
type heldCreate[M any] func(ctx context.Context, uid string) (projected M, shown answerFailure, ok bool)

// heldCreateOf projects h's answer with project, which sends no request. The
// failure the answer shows counts even when the projection can't be made.
func heldCreateOf[T any, M scopedModel](h *heldAnswer[T], states stateKind[T],
	project func(context.Context, T) (M, diag.Diagnostics)) heldCreate[M] {
	return func(ctx context.Context, uid string) (M, answerFailure, bool) {
		var none M
		if h.last == nil || uid == "" || h.uid != "" && h.uid != uid {
			return none, answerFailure{}, false
		}
		shown := states.failureIn(*h.last)
		m, diags := project(ctx, *h.last)
		if diags.HasError() || m.scoped().uid != uid {
			return none, shown, false
		}
		return m, shown, true
	}
}
