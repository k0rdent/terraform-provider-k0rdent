package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestAllVPCPeeringsStopsAtAMalformedPage(t *testing.T) {
	const resume = "resume/+="
	var cursors []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		cursor := query.Get("pageToken")
		cursors = append(cursors, cursor)
		if query.Get("pageSize") != "2" || req.Header.Get("X-Test-Scope") != "peering" || !strings.HasSuffix(req.URL.Path, "/vpcs/vpc-a/peerings") {
			t.Fatalf("request lost its scope or options: %s, %v", req.URL, req.Header)
		}
		switch cursor {
		case resume:
			return sdkJSONReply(http.StatusOK, `{"peerings":[],"nextPageToken":"opaque two"}`), nil
		case "opaque two":
			return sdkJSONReply(http.StatusOK, `{"peerings":[{"id":"first"}],"nextPageToken":"last"}`), nil
		case "last":
			answer := sdkJSONReply(http.StatusOK, `{"nextPageToken":"ignored"}`)
			answer.Header.Set("X-Request-Id", "peering-page-3")
			return answer, nil
		default:
			t.Fatalf("unexpected peering cursor %q", cursor)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	params := &k0rdent.ListVPCPeeringsParams{PageToken: new(resume), PageSize: new(2)}
	var peerings []string
	var failures []error
	for p, err := range client.AllVPCPeerings(t.Context(), "test", "demo", "vpc-a", params, func(_ context.Context, req *http.Request) error {
		req.Header.Set("X-Test-Scope", "peering")
		return nil
	}) {
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if p.Id == nil {
			t.Fatalf("peering has no ID: %+v", p)
		}
		peerings = append(peerings, *p.Id)
	}
	if !slices.Equal(cursors, []string{resume, "opaque two", "last"}) || *params.PageToken != resume || !slices.Equal(peerings, []string{"first"}) || len(failures) != 1 {
		t.Fatalf("cursors = %v, starting cursor = %q, rows = %v, errors = %v", cursors, *params.PageToken, peerings, failures)
	}
	var failure *k0rdent.APIError
	if !errors.As(failures[0], &failure) || failure.Operation != "listVPCPeerings" || failure.StatusCode != http.StatusOK || failure.RequestID != "peering-page-3" || !strings.Contains(failure.Message, "missing required array peerings") {
		t.Fatalf("malformed page error = %v", failures[0])
	}
}

func TestAllVPCPeeringsFollowsTheDefaultCursor(t *testing.T) {
	const next = "more/+"
	var cursors []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		cursor := req.URL.Query().Get("pageToken")
		cursors = append(cursors, cursor)
		switch {
		case len(cursors) == 1 && cursor == "":
			return sdkJSONReply(http.StatusOK, `{"peerings":[],"nextPageToken":"`+next+`"}`), nil
		case len(cursors) == 2 && cursor == next:
			return sdkJSONReply(http.StatusOK, `{"peerings":[{"id":"second"}]}`), nil
		default:
			t.Fatalf("unexpected peering cursor %q after %v", cursor, cursors)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for peering, err := range client.AllVPCPeerings(t.Context(), "test", "demo", "vpc-a", nil) {
		if err != nil || peering.Id == nil {
			t.Fatalf("iterator returned %+v, %v", peering, err)
		}
		ids = append(ids, *peering.Id)
	}
	if !slices.Equal(ids, []string{"second"}) || !slices.Equal(cursors, []string{"", next}) {
		t.Fatalf("cursors %v yielded peerings %v", cursors, ids)
	}
}
