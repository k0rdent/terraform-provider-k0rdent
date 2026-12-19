package k0rdent

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync/atomic"
)

// ClientRequestIDHeader carries the provider's ID. The contract documents
// response IDs but does not promise to accept or record a caller's ID.
const ClientRequestIDHeader = "X-Request-ID"

// RequestAttempt identifies a provider send within one logical API operation.
type RequestAttempt struct {
	ID     string
	Number uint64
}

type requestOperation struct {
	name    string
	id      string
	attempt atomic.Uint64
}

type requestOperationKey struct{}
type requestAttemptKey struct{}

// WithRequestOperation shares an ID across retries of the same operation.
// Related calls such as token mints and confirmation reads get their own IDs.
func WithRequestOperation(ctx context.Context, name string) context.Context {
	if current, ok := ctx.Value(requestOperationKey{}).(*requestOperation); ok && current != nil && current.name == name {
		return ctx
	}
	return context.WithValue(ctx, requestOperationKey{}, &requestOperation{name: name, id: rand.Text()})
}

// NextRequestAttempt stamps a copy for one send and keeps its attempt number
// on the request so response decoding can recover it later. If the caller
// omitted WithRequestOperation, the returned copy starts a new operation.
func NextRequestAttempt(req *http.Request) *http.Request {
	operation, ok := req.Context().Value(requestOperationKey{}).(*requestOperation)
	if !ok || operation == nil {
		operation = &requestOperation{id: rand.Text()}
		req = req.WithContext(context.WithValue(req.Context(), requestOperationKey{}, operation))
	}
	attempt := RequestAttempt{ID: operation.id, Number: operation.attempt.Add(1)}
	out := req.Clone(context.WithValue(req.Context(), requestAttemptKey{}, attempt))
	if out.Header == nil {
		out.Header = make(http.Header)
	}
	out.Header.Set(ClientRequestIDHeader, attempt.ID)
	return out
}

// RequestAttemptFrom returns the attempt sent with req, or the zero value
// when req is nil or has no recorded attempt.
func RequestAttemptFrom(req *http.Request) RequestAttempt {
	if req == nil {
		return RequestAttempt{}
	}
	attempt, ok := req.Context().Value(requestAttemptKey{}).(RequestAttempt)
	if !ok {
		return RequestAttempt{}
	}
	return attempt
}

type requestFailure struct {
	error
	attempt    RequestAttempt
	responseID string
}

// Unwrap returns the underlying error for errors.Is and errors.As.
func (e requestFailure) Unwrap() error { return e.error }

// WithRequestFailure records the last send even when no response survives.
func WithRequestFailure(err error, attempt RequestAttempt, responseID string) error {
	if err == nil || attempt.ID == "" {
		return err
	}
	return requestFailure{error: err, attempt: attempt, responseID: responseID}
}

// RequestFailureIDs returns correlation metadata carried alongside a failure.
// A typed API error can also carry the server's ID from the response body.
func RequestFailureIDs(err error) (RequestAttempt, string) {
	var apiErr *APIError
	hasAnswer := errors.As(err, &apiErr)
	if hasAnswer && apiErr.Attempt.ID != "" {
		return apiErr.Attempt, apiErr.RequestID
	}
	var failure requestFailure
	if errors.As(err, &failure) {
		return failure.attempt, failure.responseID
	}
	if hasAnswer {
		return apiErr.Attempt, apiErr.RequestID
	}
	return RequestAttempt{}, ""
}
