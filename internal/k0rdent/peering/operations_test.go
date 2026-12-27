package peering_test

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/peering"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

type peeringHTTPDoer func(*http.Request) (*http.Response, error)

func (f peeringHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPeeringListHonorsPageBudget(t *testing.T) {
	for _, tc := range []struct {
		name            string
		maxPages, calls int
		wantErr         error
	}{
		{name: "complete within explicit budget", maxPages: 1500, calls: 1200},
		{name: "maximum int", maxPages: math.MaxInt, calls: 1200},
		{name: "explicit budget exhausted", maxPages: 10, calls: 10, wantErr: peering.ErrPageLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			wire, err := k0rdent.NewClient("https://api.example.test", k0rdent.WithHTTPClient(peeringHTTPDoer(
				func(*http.Request) (*http.Response, error) {
					calls++
					body := fmt.Sprintf(`{"peerings":[],"nextPageToken":"c%d"}`, calls)
					if calls == 1200 {
						body = `{"peerings":[]}`
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			client := peering.FromClient(wire, behavior.RetryPolicy{})
			_, _, err = client.ListVPCPeerings(t.Context(), vpcref.Reference{Region: "r", Project: "p", ID: "v"}, 10, tc.maxPages)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want %v", err, tc.wantErr)
			}
			if calls != tc.calls {
				t.Errorf("calls = %d, want %d", calls, tc.calls)
			}
		})
	}
}

func TestPeeringWriteAnswer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, method, operation, body string
		status                        int
		keepAnswer                    bool
	}{
		{"unreadable receipt", http.MethodPost, "createVPCPeering", "{", http.StatusCreated, false},
		{"wrong local VPC", http.MethodPost, "createVPCPeering", `{"id":"peer","localVpc":"other"}`, http.StatusCreated, false},
		{"wrong remote VPC", http.MethodPost, "createVPCPeering", `{"id":"peer","localVpc":"local","remoteVpc":"other"}`, http.StatusCreated, false},
		{"received create failure", http.MethodPost, "createVPCPeering", "{", http.StatusServiceUnavailable, true},
		{"received delete failure", http.MethodDelete, "deleteVPCPeering", "{", http.StatusServiceUnavailable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			wire, err := k0rdent.NewClient("https://api.example.test", k0rdent.WithHTTPClient(peeringHTTPDoer(
				func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != tc.method {
						t.Errorf("method = %q, want %q", req.Method, tc.method)
					}
					return &http.Response{
						StatusCode: tc.status,
						Status:     http.StatusText(tc.status),
						Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"write-reply"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			client := peering.FromClient(wire, behavior.DefaultRetryPolicy())
			var answer behavior.Response
			if tc.method == http.MethodPost {
				var receipt peering.CreateReceipt
				receipt, err = client.CreateVPCPeering(t.Context(), "r", "p", "local", k0rdent.VPCPeeringCreateRequest{RemoteVpc: "remote"})
				if receipt.ID != "" || receipt.UID != nil {
					t.Errorf("unexpected create identity in %+v", receipt)
				}
				answer = receipt.Answer
			} else {
				answer, err = client.DeleteVPCPeering(t.Context(), "r", "p", "local", "peer")
			}

			var failure *k0rdent.APIError
			if !errors.As(err, &failure) || failure.StatusCode != tc.status ||
				failure.Operation != tc.operation || failure.RequestID != "write-reply" {
				t.Errorf("unexpected write error %v", err)
			}
			if calls != 1 || (answer.HTTP != nil) != tc.keepAnswer {
				t.Errorf("calls = %d, complete answer = %v, want one call and answer = %v", calls, answer.HTTP != nil, tc.keepAnswer)
			}
		})
	}
}

func TestPeeringUsesJSONMediaType(t *testing.T) {
	for _, tc := range []struct {
		mediaType, wantID string
	}{
		{"Application/JSON; charset=utf-8", "peer"},
		{"application/vnd.k0rdent+json", "peer"},
		{"text/json", ""},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			const body = `{"id":"peer","localVpc":"local","remoteVpc":"remote"}`
			wire, err := k0rdent.NewClient("https://api.example.test", k0rdent.WithHTTPClient(peeringHTTPDoer(
				func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusCreated,
						Header:     http.Header{"Content-Type": {tc.mediaType}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			client := peering.FromClient(wire, behavior.RetryPolicy{})
			got, err := client.CreateVPCPeering(t.Context(), "r", "p", "local", k0rdent.VPCPeeringCreateRequest{RemoteVpc: "remote"})
			if err != nil || got.ID != tc.wantID || string(got.Answer.Body) != body {
				t.Fatalf("receipt = %+v, error = %v, want ID %q and the original answer", got, err, tc.wantID)
			}
		})
	}
}
