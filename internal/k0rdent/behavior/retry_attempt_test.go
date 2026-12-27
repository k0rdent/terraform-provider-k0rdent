package behavior_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestRetryReportsOnlyLaterAttemptsOfTheSameOperation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		last k0rdent.RequestAttempt
		want uint64
	}{
		{"later send", k0rdent.RequestAttempt{ID: "read", Number: 4}, 4},
		{"same send", k0rdent.RequestAttempt{ID: "read", Number: 2}, 0},
		{"older send", k0rdent.RequestAttempt{ID: "read", Number: 1}, 0},
		{"different operation", k0rdent.RequestAttempt{ID: "other", Number: 3}, 0},
		{"missing metadata", k0rdent.RequestAttempt{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lost := errors.New("lost connection")
				first := true
				_, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{Retries: 1}, http.MethodGet, "read", func(context.Context) (*http.Response, error) {
					if !first {
						return nil, k0rdent.WithRequestFailure(lost, tc.last, "")
					}
					first = false
					req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.test", nil)
					if reqErr != nil {
						t.Fatal(reqErr)
					}
					req = k0rdent.NextRequestAttempt(k0rdent.NextRequestAttempt(req))
					if tc.last.ID == "read" {
						tc.last.ID = k0rdent.RequestAttemptFrom(req).ID
					}
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Request: req, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})
				var api *k0rdent.APIError
				if !errors.Is(err, lost) || !errors.As(err, &api) || api.StatusCode != 503 || api.Attempt.Number != 2 || api.LastIncompleteAttempt != tc.want {
					t.Fatalf("error %v, retained answer %+v, want later attempt %d", err, api, tc.want)
				}
			})
		})
	}
}
