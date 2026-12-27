package network

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Response is an HTTP answer and its decoded JSON body with the generated
// client's accessors.
type Response[T any] struct {
	json *T
	http *http.Response
	raw  []byte
}

// HTTPResult returns the HTTP reply and the raw body that was read, either of
// which can be nil or empty.
func (r Response[T]) HTTPResult() (*http.Response, []byte) { return r.http, r.raw }

// GetJSON200 returns the decoded body only for a 200 reply and nil otherwise.
func (r Response[T]) GetJSON200() *T {
	if r.http != nil && r.http.StatusCode == http.StatusOK {
		return r.json
	}
	return nil
}

// GetJSON201 returns the decoded body only for a 201 reply and nil otherwise.
func (r Response[T]) GetJSON201() *T {
	if r.http != nil && r.http.StatusCode == http.StatusCreated {
		return r.json
	}
	return nil
}

func projectNetworkResponse[T any](answer behavior.Response, value T, err error, status int) (Response[T], error) {
	result, answerErr := networkHTTPAnswer[T](answer, err)
	if answerErr != nil || result.http == nil || result.http.StatusCode != status || !strings.Contains(result.http.Header.Get("Content-Type"), "json") {
		return result, answerErr
	}
	if err == nil {
		result.json = &value
	}
	return result, err
}

func networkHTTPAnswer[T any](answer behavior.Response, err error) (Response[T], error) {
	result := Response[T]{http: answer.HTTP, raw: answer.Body}
	if answer.HTTP != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return result, nil
	}
	var requestErr *k0rdent.APIError
	if errors.As(err, &requestErr) && requestErr.StatusCode == 0 && requestErr.Unwrap() != nil {
		err = requestErr.Unwrap()
	}
	return result, err
}
