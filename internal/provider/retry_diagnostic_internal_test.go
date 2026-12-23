package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestRetryKeepsTheAnsweredAttemptSeparate(t *testing.T) {
	t.Parallel()
	var attempts []k0rdent.RequestAttempt
	lost := errors.New("read connection closed")
	send := func(ctx context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/cluster", nil)
		if err != nil {
			t.Fatal(err)
		}
		req = k0rdent.NextRequestAttempt(req)
		a := k0rdent.RequestAttemptFrom(req)
		attempts = append(attempts, a)
		if len(attempts) == 1 {
			resp := correlationReply(http.StatusServiceUnavailable, "first-answer", "{}")
			resp.Request = req
			return resp, nil
		}
		return nil, k0rdent.WithRequestFailure(lost, a, "")
	}
	_, err := behavior.Exchange(t.Context(), behavior.RetryPolicy{Retries: 1, MaxRetryAfter: time.Second}, http.MethodGet, "getCluster", send)
	var answer *k0rdent.APIError
	if len(attempts) != 2 || attempts[0].ID != attempts[1].ID || attempts[1].Number != 2 || !errors.Is(err, lost) || !errors.As(err, &answer) || answer.StatusCode != 503 {
		t.Fatalf("attempts %v, error %v", attempts, err)
	}
	var diags diag.Diagnostics
	addTypedAPIError(&diags, "read the cluster", err)
	assertCorrelationDetail(t, diags, attempts[0].ID, "first-answer", 1)
	if !strings.Contains(diags[0].Detail(), "Attempt 2 failed without a complete response.") {
		t.Fatalf("missing final attempt in %q", diags[0].Detail())
	}
}
