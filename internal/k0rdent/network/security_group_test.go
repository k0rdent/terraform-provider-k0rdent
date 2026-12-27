package network

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

type securityGroupDoer func(*http.Request) (*http.Response, error)

func (f securityGroupDoer) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSecurityGroupChecksTheResponseIdentity(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, method, operation, body string
		wantFailure                   bool
	}{
		{"read another group", http.MethodGet, "getSecurityGroup", `{"id":"other"}`, true},
		{"update another group", http.MethodPatch, "updateSecurityGroup", `{"id":"other"}`, true},
		{"read matching group", http.MethodGet, "getSecurityGroup", `{"id":"wanted"}`, false},
		{"read without an ID", http.MethodGet, "getSecurityGroup", `{"state":"active"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := securityGroupTestClient(t, tc.method, http.StatusOK, "application/json", tc.body)
			var got Response[securitygroup.Group]
			var err error
			if tc.method == http.MethodGet {
				got, err = client.GetSecurityGroup(t.Context(), "region", "project", "wanted")
			} else {
				got, err = client.UpdateSecurityGroup(t.Context(), "region", "project", "wanted", securitygroup.UpdateRequest{})
			}
			if !tc.wantFailure {
				if err != nil || got.GetJSON200() == nil {
					t.Fatalf("response = %+v, error = %v", got.GetJSON200(), err)
				}
				return
			}
			var failure *k0rdent.APIError
			if got.GetJSON200() != nil || !errors.As(err, &failure) || failure.StatusCode != http.StatusOK ||
				failure.RequestID != "group-reply" || failure.Operation != tc.operation {
				t.Fatalf("response = %+v, error = %v", got.GetJSON200(), err)
			}
		})
	}
}

func TestSecurityGroupWritesPreserveAnUnreadableRefusal(t *testing.T) {
	t.Parallel()

	create := securityGroupTestClient(t, http.MethodPost, http.StatusConflict, "application/json", "{")
	created, err := create.CreateSecurityGroup(t.Context(), "region", "project", securitygroup.CreateRequest{})
	if err != nil || created.GetJSON201() != nil {
		t.Fatalf("create result = %+v, error = %v", created.GetJSON201(), err)
	}
	response, body := created.HTTPResult()
	checkGroupRefusal(t, response, body)

	remove := securityGroupTestClient(t, http.MethodDelete, http.StatusConflict, "application/json", "{")
	deleted, err := remove.DeleteSecurityGroup(t.Context(), "region", "project", "wanted")
	if err != nil {
		t.Fatal(err)
	}
	response, body = deleted.HTTPResult()
	checkGroupRefusal(t, response, body)
}

func TestGroupUsesJSONMediaType(t *testing.T) {
	const body = `{"id":"wanted"}`
	for _, tc := range []struct {
		mediaType string
		wantJSON  bool
	}{
		{"Application/JSON; charset=utf-8", true},
		{"application/vnd.k0rdent+json", true},
		{"text/json", false},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			client := securityGroupTestClient(t, http.MethodGet, http.StatusOK, tc.mediaType, body)
			got, err := client.GetSecurityGroup(t.Context(), "region", "project", "wanted")
			response, raw := got.HTTPResult()
			if err != nil || (got.GetJSON200() != nil) != tc.wantJSON || response == nil || string(raw) != body {
				t.Fatalf("decoded=%v, raw=%q, error=%v, want decoded=%t and the original answer", got.GetJSON200(), raw, err, tc.wantJSON)
			}
		})
	}
}

func checkGroupRefusal(t *testing.T, response *http.Response, body []byte) {
	t.Helper()
	if response == nil || response.StatusCode != http.StatusConflict ||
		k0rdent.RequestIDFromHeader(response.Header) != "group-reply" || string(body) != "{" {
		t.Fatalf("lost refusal metadata: response = %+v, body = %q", response, body)
	}
}

func securityGroupTestClient(t *testing.T, method string, status int, mediaType, body string) Client {
	t.Helper()
	wire, err := k0rdent.NewClient("https://api.example.test", k0rdent.WithHTTPClient(securityGroupDoer(
		func(req *http.Request) (*http.Response, error) {
			if req.Method != method {
				t.Errorf("request = %s, want %s", req.Method, method)
			}
			return &http.Response{
				StatusCode: status,
				Status:     http.StatusText(status),
				Header:     http.Header{"Content-Type": {mediaType}, "X-Request-Id": {"group-reply"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})))
	if err != nil {
		t.Fatal(err)
	}
	return FromClient(wire, behavior.DefaultRetryPolicy())
}
