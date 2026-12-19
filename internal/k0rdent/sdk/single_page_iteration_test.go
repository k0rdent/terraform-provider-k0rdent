package sdk_test

import (
	"errors"
	"iter"
	"net/http"
	"slices"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestAllSecurityGroupAttachments(t *testing.T) {
	checkSinglePageList(t, singlePageList[k0rdent.SecurityGroupAttachment]{
		operation: "listSecurityGroupAttachments",
		path:      "/v1/regions/us-texas-1/projects/demo/networking/security-groups/web/attachments",
		body: `{"attachments":[
			{"kind":"vpc","id":"shared","state":"active","uid":"00000000-0000-4000-8000-000000000001"},
			{"kind":"cluster","id":"batch","state":"deleting","uid":"00000000-0000-4000-8000-000000000002"}
		]}`,
		empty: `{"attachments":[]}`,
		want:  []string{"vpc/shared", "cluster/batch"},
		all: func(client *sdk.Client) iter.Seq2[k0rdent.SecurityGroupAttachment, error] {
			return client.AllSecurityGroupAttachments(t.Context(), "us-texas-1", "demo", "web")
		},
		key: func(holder k0rdent.SecurityGroupAttachment) string {
			return string(holder.Kind) + "/" + holder.Id
		},
	})
}

func TestAllWebhookSubscriptions(t *testing.T) {
	const first = "00000000-0000-4000-8000-000000000002"
	const second = "00000000-0000-4000-8000-000000000001"
	checkSinglePageList(t, singlePageList[sdk.WebhookSubscription]{
		operation: "listWebhookSubscriptions",
		path:      "/v1/regions/global/notifications/webhooks",
		body:      `{"subscriptions":[{"id":"` + first + `"},{"id":"` + second + `"}]}`,
		empty:     `{"subscriptions":[]}`,
		want:      []string{first, second},
		all: func(client *sdk.Client) iter.Seq2[sdk.WebhookSubscription, error] {
			return client.AllWebhookSubscriptions(t.Context())
		},
		key: sdk.WebhookSubscription.ID,
	})
}

type singlePageList[T any] struct {
	operation string
	path      string
	body      string
	empty     string
	want      []string
	all       func(*sdk.Client) iter.Seq2[T, error]
	key       func(T) string
}

func checkSinglePageList[T any](t *testing.T, list singlePageList[T]) {
	t.Helper()
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    []string
		wantErr bool
	}{
		{"server order", http.StatusOK, list.body, list.want, false},
		{"empty list", http.StatusOK, list.empty, nil, false},
		{"missing array", http.StatusOK, `{}`, nil, true},
		{"access denied", http.StatusForbidden, `{"error":{"code":403,"message":"access denied"}}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := singlePageClient(t, list.path, tc.status, tc.body, &calls)
			items := list.all(client)
			if calls != 0 {
				t.Fatal("list ran before iteration")
			}
			got, failures := collectPageKeys(items, list.key)
			if calls != 1 || !slices.Equal(got, tc.want) {
				t.Fatalf("%d requests yielded %v, want one request and %v", calls, got, tc.want)
			}
			if tc.wantErr {
				checkSinglePageError(t, failures, list.operation, tc.status)
			} else if len(failures) != 0 {
				t.Fatalf("unexpected list errors %v", failures)
			}
		})
	}
}

func singlePageClient(t *testing.T, path string, status int, body string, calls *int) *sdk.Client {
	t.Helper()
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		(*calls)++
		if *calls != 1 || req.Method != http.MethodGet || req.URL.RequestURI() != path {
			t.Fatalf("request %d was %s %s, want one GET %s", *calls, req.Method, req.URL, path)
		}
		reply := sdkJSONReply(status, body)
		reply.Header.Set("X-Request-Id", "list-request")
		return reply, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func collectPageKeys[T any](items iter.Seq2[T, error], key func(T) string) ([]string, []error) {
	var got []string
	var failures []error
	for item, err := range items {
		if err != nil {
			failures = append(failures, err)
			continue
		}
		got = append(got, key(item))
	}
	return got, failures
}

func checkSinglePageError(t *testing.T, failures []error, operation string, status int) {
	t.Helper()
	var apiErr *k0rdent.APIError
	if len(failures) != 1 || !errors.As(failures[0], &apiErr) {
		t.Fatalf("got %v, want one API error", failures)
	}
	if apiErr.Operation != operation || apiErr.StatusCode != status || apiErr.RequestID != "list-request" {
		t.Fatalf("got operation %q, status %d and request ID %q, want %q, %d and list-request",
			apiErr.Operation, apiErr.StatusCode, apiErr.RequestID, operation, status)
	}
}
