package k0rdent

import (
	"net/http"
	"reflect"
	"strconv"
)

// ResponseDecodeKind classifies an unreadable 2xx response expected to contain JSON.
type ResponseDecodeKind uint8

const (
	// DecodeJSONValue means the destination's decoder rejected the JSON value.
	DecodeJSONValue ResponseDecodeKind = iota
	// DecodeContentType means the response had a missing or non-JSON content type.
	DecodeContentType
	// DecodeJSONSyntax means the response body contained invalid JSON.
	DecodeJSONSyntax
	// DecodeJSONType means a JSON value had the wrong type for its destination.
	DecodeJSONType
	// DecodeJSONNull means the response body was JSON null.
	DecodeJSONNull
)

// ResponseDecodeError is the sanitized cause of an unreadable 2xx response.
// It retains no parser error, JSON values, or server-provided strings.
type ResponseDecodeError struct {
	Kind         ResponseDecodeKind
	Offset       int64        // Zero means the decoder supplied no byte offset.
	ExpectedKind reflect.Kind // Invalid means no expected Go kind is available.
}

// Error returns a description without response contents.
func (e *ResponseDecodeError) Error() string {
	var message string
	switch e.Kind {
	case DecodeContentType:
		return "response did not have a JSON content type"
	case DecodeJSONNull:
		return "response JSON was null"
	case DecodeJSONSyntax:
		message = "response contains invalid JSON"
	case DecodeJSONType:
		message = "response JSON has a type mismatch"
	default:
		message = "response JSON could not be decoded"
	}
	if e.Offset > 0 {
		message += " at byte offset " + strconv.FormatInt(e.Offset, 10)
	}
	if e.ExpectedKind != reflect.Invalid {
		message += " (expected Go kind " + e.ExpectedKind.String() + ")"
	}
	return message
}

// NewAPIErrorForDecode reports a sanitized decode failure from a 2xx response.
func NewAPIErrorForDecode(resp *http.Response, operation string, cause ResponseDecodeError) *APIError {
	failure := NewAPIErrorWithMessage(resp, nil, operation, cause.Error())
	failure.cause = &cause
	return failure
}
