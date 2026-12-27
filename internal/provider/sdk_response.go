package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func sdkHTTPResult(answer behavior.Response, err error) (*http.Response, []byte, error) {
	if answer.HTTP != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// The provider uses the complete answer to distinguish service 404s and
		// format diagnostics consistently with its other resources.
		return answer.HTTP, answer.Body, nil
	}
	var requestErr *k0rdent.APIError
	if errors.As(err, &requestErr) && requestErr.StatusCode == 0 && requestErr.Unwrap() != nil {
		// Without an HTTP answer the provider handles the original cause,
		// including a destroy deadline before the platform answered.
		err = requestErr.Unwrap()
	}
	return nil, nil, err
}

func sdkResult[T any](result behavior.Result[T], err error) (*T, *http.Response, []byte, error) {
	resp, body, err := sdkHTTPResult(result.Answer, err)
	if !result.Decoded() {
		return nil, resp, body, err
	}
	return &result.Value, resp, body, err
}

func sdkHTTPReader[T any](read func(context.Context) (*T, behavior.Response, error)) stateRead[T] {
	return func(ctx context.Context) (*T, *http.Response, []byte, error) {
		observed, answer, err := read(ctx)
		response, body, err := sdkHTTPResult(answer, err)
		return observed, response, body, err
	}
}

type sdkHTTPAnswer struct {
	response *http.Response
	body     []byte
	err      error
}

func sdkAnswer(answer behavior.Response, err error) sdkHTTPAnswer {
	response, body, err := sdkHTTPResult(answer, err)
	return sdkHTTPAnswer{response: response, body: body, err: err}
}

func (a sdkHTTPAnswer) result() (*http.Response, []byte, error) {
	return a.response, a.body, a.err
}

func sendSDKUntilSettled[T any](ctx context.Context, busy *busyRetry, send func(context.Context) (T, behavior.Response, error)) (T, sdkHTTPAnswer, error) {
	var value T
	var answer sdkHTTPAnswer
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		updated, exchange, err := send(ctx)
		value, answer = updated, sdkAnswer(exchange, err)
		return answer.result()
	})
	return value, answer, waitErr
}
