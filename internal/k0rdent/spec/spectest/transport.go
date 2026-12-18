package spectest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec"
)

// CheckedTransport validates the SDK exchanges exercised by a test against
// the pinned OpenAPI document. Adjust is optional and changes only this test's
// copy of the document.
func CheckedTransport(t testing.TB, endpoint string, roundTrip func(*http.Request) (*http.Response, error), adjust func(*openapi3.T)) http.RoundTripper {
	t.Helper()
	doc, err := spec.LoadForValidation()
	if err != nil {
		t.Fatal(err)
	}
	doc.Servers = openapi3.Servers{&openapi3.Server{URL: endpoint}}
	if adjust != nil {
		adjust(doc)
	}
	router, err := legacy.NewRouter(doc)
	if err != nil {
		t.Fatal(err)
	}
	options := &openapi3filter.Options{
		AuthenticationFunc:    openapi3filter.NoopAuthenticationFunc,
		IncludeResponseStatus: true,
		SkipSettingDefaults:   true,
	}
	return transportFunc(func(req *http.Request) (*http.Response, error) {
		ctx := req.Context()
		route, params, err := router.FindRoute(req)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("finding contract operation for %s %s: %w", req.Method, req.URL.Path, err), closeRequestBody(req))
		}
		probe := req.Clone(ctx)
		if req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				return nil, errors.Join(fmt.Errorf("validating %s requires a replayable request body", route.Operation.OperationID), closeRequestBody(req))
			}
			probe.Body, err = req.GetBody()
			if err != nil {
				return nil, errors.Join(err, closeRequestBody(req))
			}
			defer func(body io.ReadCloser) {
				if closeErr := body.Close(); closeErr != nil {
					t.Errorf("closing contract validation request: %v", closeErr)
				}
			}(probe.Body)
		}
		input := &openapi3filter.RequestValidationInput{Request: probe, PathParams: params, Route: route, Options: options}
		if validationErr := openapi3filter.ValidateRequest(ctx, input); validationErr != nil {
			t.Errorf("%s request violates the API contract: %v", route.Operation.OperationID, validationErr)
			return nil, errors.Join(fmt.Errorf("validating %s request: %w", route.Operation.OperationID, validationErr), closeRequestBody(req))
		}
		response, err := roundTrip(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(response.Body)
		if err := errors.Join(readErr, response.Body.Close()); err != nil {
			return nil, err
		}
		output := &openapi3filter.ResponseValidationInput{
			RequestValidationInput: input,
			Status:                 response.StatusCode,
			Header:                 response.Header,
			Options:                options,
		}
		if err := openapi3filter.ValidateResponse(ctx, output.SetBodyBytes(body)); err != nil {
			t.Errorf("%s fake response violates the API contract: %v", route.Operation.OperationID, err)
			return nil, fmt.Errorf("validating %s response: %w", route.Operation.OperationID, err)
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		return response, nil
	})
}

func closeRequestBody(req *http.Request) error {
	if req.Body == nil {
		return nil
	}
	return req.Body.Close()
}

type transportFunc func(*http.Request) (*http.Response, error)

// RoundTrip calls the wrapped function, which lets a plain function stand in for
// an HTTP transport in a test.
func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
