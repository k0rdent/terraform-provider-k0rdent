package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestRequestCorrelationSpansTransportAndReadRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mintID string
		var sent []k0rdent.RequestAttempt
		replies := []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusBadRequest, http.StatusOK}
		client := correlationTestClient(t, func(req *http.Request) (*http.Response, error) {
			attempt := checkedRequestAttempt(t, req)
			if strings.HasSuffix(req.URL.Path, "/auth/token") {
				mintID = attempt.ID
				return correlationReply(http.StatusOK, "mint", `{"access_token":"correlation-access-token","token_type":"Bearer","expires_in":3600}`), nil
			}
			sent = append(sent, attempt)
			return correlationReply(replies[len(sent)-1], fmt.Sprintf("platform-%d", len(sent)), `{}`), nil
		})
		var logs bytes.Buffer
		ctx := tflogtest.RootLogger(context.Background(), &logs)
		read := func(ctx context.Context) (*http.Response, error) {
			return client.GetCluster(ctx, "test", "test", "example", nil)
		}
		answer, err := behavior.Exchange(ctx, behavior.RetryPolicy{Retries: 1, AttemptTimeout: time.Second, MaxRetryAfter: time.Second}, http.MethodGet, "getCluster", read)
		if answer.HTTP == nil || answer.HTTP.StatusCode != http.StatusBadRequest || err == nil {
			t.Fatalf("last answer = %+v, error = %v", answer.HTTP, err)
		}
		var diags diag.Diagnostics
		addTypedAPIError(&diags, "read the cluster", err)
		if len(sent) != 3 || mintID == "" || sent[0].ID == mintID {
			t.Fatalf("mint ID %q, reads %+v", mintID, sent)
		}
		id := sent[0].ID
		want := []k0rdent.RequestAttempt{{ID: id, Number: 1}, {ID: id, Number: 2}, {ID: id, Number: 3}}
		if !slices.Equal(sent, want) {
			t.Fatalf("read attempts = %+v, want %+v", sent, want)
		}
		assertCorrelationDetail(t, diags, id, "platform-3", 3)
		assertCorrelationLog(t, logs.String(), id)
		readIndependentRequest(ctx, t, read, id)
	})
}

func readIndependentRequest(ctx context.Context, t *testing.T, read func(context.Context) (*http.Response, error), previous string) {
	t.Helper()
	resp, err := read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := k0rdent.RequestAttemptFrom(resp.Request)
	if got.ID == previous || got.Number != 1 {
		t.Fatalf("independent read got %+v", got)
	}
}

func checkedRequestAttempt(t *testing.T, req *http.Request) k0rdent.RequestAttempt {
	t.Helper()
	id := req.Header.Get("X-Request-ID")
	attempt := k0rdent.RequestAttemptFrom(req)
	if id == "" || attempt.ID != id {
		t.Fatalf("%s carried %q, metadata %+v", req.URL.Path, id, attempt)
	}
	return attempt
}

func TestSubmitFieldDiagnosticsUseExactPaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		attr   string
		field  string
	}{
		{"400 mapped", 400, `{"error":{"code":400,"field":"url","message":"rejected a secret value"}}`, "url", "url"},
		{"422 mapped", 422, `{"error":{"code":422,"details":[{"metadata":{"field":"event_types"}}]}}`, "event_types", "event_types"},
		{"422 unmapped", 422, `{"error":{"code":422,"details":[{"field":"deliveryPolicy"}],"message":"check url"}}`, "", "deliveryPolicy"},
		{"unstructured text", 400, `{"error":{"code":400,"message":"field url is invalid"}}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var id string
			client := correlationTestClient(t, func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/auth/token") {
					return correlationReply(http.StatusOK, "mint", `{"access_token":"correlation-access-token","token_type":"Bearer","expires_in":3600}`), nil
				}
				id = req.Header.Get("X-Request-ID")
				return correlationReply(tc.status, "write-id", tc.body), nil
			})
			meta := &Meta{Client: client}
			receipt, err := meta.webhookScope().Client.CreateWebhookSubscription(context.Background(), k0rdent.CreateWebhookSubscriptionJSONRequestBody{Url: "https://example.test"})
			var diags diag.Diagnostics
			addWebhookWriteError(&diags, "a secret value", "create the webhook subscription", receipt.Answer, err)
			assertCorrelationDetail(t, diags, id, "write-id", 1)
			assertFieldDiagnostic(t, diags[0], tc.attr, tc.field)
		})
	}
}

func TestRequestCorrelationWhenThePlatformDoesNotAnswer(t *testing.T) {
	var id string
	rt := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		id = req.Header.Get("X-Request-ID")
		return nil, errors.New("connection refused")
	}))
	_, err := send(context.Background(), t, rt, http.MethodPost, "https://example.test", "")
	var diags diag.Diagnostics
	addAPIError(&diags, "submit the request", nil, nil, err)
	assertCorrelationDetail(t, diags, id, "unavailable", 1)
}

func correlationTestClient(t *testing.T, base retryTransportFunc) *k0rdent.ClientWithResponses {
	t.Helper()
	retry := noWaitRetry(loggingTransport{base: base})
	retry.retries = 1
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(retry),
		k0rdent.WithCredential(k0rdent.NewAPIKeyCredential("correlation-api-key", nil)))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func correlationReply(status int, id, body string) *http.Response {
	h := http.Header{"Content-Type": {"application/json"}}
	h.Set("X-Kong-Request-Id", id)
	return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func assertCorrelationDetail(t *testing.T, diags diag.Diagnostics, id, platformID string, attempt int) {
	t.Helper()
	if len(diags) != 1 || id == "" {
		t.Fatalf("expected one diagnostic and a sent ID, got %v and %q", diags, id)
	}
	detail := diags[0].Detail()
	want := fmt.Sprintf("\n\nOperation id: %s (attempt %d)\n\nRequest id: %s", id, attempt, platformID)
	if !strings.Contains(detail, want) {
		t.Fatalf("diagnostic did not include correlation metadata in order: %s", detail)
	}
}

func assertCorrelationLog(t *testing.T, output, id string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		var fields map[string]any
		if json.Unmarshal([]byte(line), &fields) == nil && fields["@message"] == "platform response" &&
			fields["operation_id"] == id && fields["attempt"] == float64(3) && fields["request_id"] == "platform-3" &&
			fields["method"] == http.MethodGet && fields["status"] == float64(http.StatusBadRequest) &&
			strings.HasSuffix(fmt.Sprint(fields["path"]), "/clusters/example") {
			return
		}
	}
	t.Fatalf("missing correlated response entry in %s", output)
}

func assertFieldDiagnostic(t *testing.T, d diag.Diagnostic, attr, field string) {
	t.Helper()
	attributed, hasPath := d.(diag.DiagnosticWithPath)
	if attr == "" && hasPath || attr != "" && (!hasPath || !attributed.Path().Equal(path.Root(attr))) {
		t.Errorf("diagnostic %v, want attribute %q", d, attr)
	}
	if field != "" && !strings.Contains(d.Detail(), fmt.Sprintf("The platform rejected the request and reported field %q", field)) {
		t.Errorf("diagnostic omitted field %q: %s", field, d.Detail())
	}
	if strings.Contains(d.Detail(), "a secret value") {
		t.Errorf("diagnostic includes the secret: %s", d.Detail())
	}
}
