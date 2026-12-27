package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func addLookupError(diags *diag.Diagnostics, kind, id string, l createLookup) {
	diags.AddError(
		fmt.Sprintf("Could not read the %s back after its create", kind),
		redactDiagnosticText(fmt.Sprintf("Reading %q back failed: %s", id, lookupErrorText(l))),
	)
}

func lookupErrorText(l createLookup) string {
	if l.err != nil {
		return l.err.Error()
	}
	err := k0rdent.CheckResponse(l.resp, l.body)
	var apiErr *k0rdent.APIError
	if errors.As(err, &apiErr) {
		return apiErrorDetail(apiErr)
	}
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("the platform answered %s", l.resp.Status) + diagnosticRequestIDs(k0rdent.RequestAttemptFrom(l.resp.Request), k0rdent.RequestIDFromHeader(l.resp.Header))
}

type json201Response[T any] interface {
	k0rdent.HTTPResulter
	GetJSON201() *T
}

func createAnswerFrom[T any](got json201Response[T], err error, identity func(*T) (id, uid string)) createAnswer {
	if err != nil {
		return createAnswer{err: err}
	}
	resp, body := got.HTTPResult()
	a := createAnswer{resp: resp, body: body}
	if named := got.GetJSON201(); named != nil {
		a.id, a.uid = identity(named)
	}
	return a
}

func namedCreateLookup(bodyID, uid string) createLookup {
	return createLookup{bodyID: &bodyID, uid: uid}
}

func lookupCreate[T any](ctx context.Context, read stateRead[T], proof func(*T) createLookup) createLookup {
	found, resp, body, err := read(ctx)
	switch {
	case err != nil:
		return createLookup{err: err}
	case isNotFound(resp, body):
		return createLookup{}
	case found == nil:
		return createLookup{resp: resp, body: body}
	default:
		lookup := proof(found)
		lookup.found = true
		return lookup
	}
}

// lookup is lookupCreate holding what it finds under the UID it names. A
// create adopts only a UID its lookup proved, and heldCreateOf gives only an
// answer for the create's UID, so a lookup that proved nothing seeds nothing.
func (h *heldAnswer[T]) lookup(ctx context.Context, read stateRead[T], proof func(*T) createLookup) createLookup {
	return lookupCreate(ctx, read, func(found *T) createLookup {
		l := proof(found)
		h.answeredWith(found, l.uid, nil)
		return l
	})
}

func timeoutMetadataID(key string) func(*http.Response, []byte) string {
	return func(resp *http.Response, body []byte) string {
		var apiErr *k0rdent.APIError
		if errors.As(k0rdent.CheckResponse(resp, body), &apiErr) {
			for _, d := range apiErr.Details {
				if meta, ok := d["metadata"].(map[string]any); ok {
					if id, ok := meta[key].(string); ok && id != "" {
						return id
					}
				}
			}
		}
		return ""
	}
}

// lookupError is the error of a lookup that failed.
func lookupError(l createLookup) error {
	if l.err != nil {
		return l.err
	}
	return responseError(l.resp, l.body)
}
