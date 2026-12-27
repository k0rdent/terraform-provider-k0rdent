package behavior

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// CallPage sends one GET, decodes the page with the given statuses and checks
// that the page carries its collection array. A missing array is reported as an
// *APIError rather than an empty page, so the caller cannot mistake it for the
// end of the collection.
func CallPage[P any](ctx context.Context, policy RetryPolicy, operation, collection string, validCollection func(P) bool, send func(context.Context) (*http.Response, error), statuses ...int) (P, error) {
	var zero P
	response, err := Send(ctx, policy, http.MethodGet, operation, send)
	if err != nil {
		return zero, err
	}
	page, err := Decode[P](response, operation, statuses...)
	if err != nil || validCollection(page) {
		return page, err
	}
	return zero, k0rdent.NewAPIErrorWithMessage(response.HTTP, response.Body, operation,
		"response is missing required array "+collection)
}
