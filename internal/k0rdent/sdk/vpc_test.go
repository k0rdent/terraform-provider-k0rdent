package sdk_test

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestSDKVPCBindingWaitReturnsTheLastObservation(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/networking/vpcs/fabric"
	for _, tc := range []struct {
		state string
		err   bool
	}{
		{"active", false},
		{"failed", true},
		{"deleting", true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				responses := []waitReply{
					{http.StatusOK, `{"id":"fabric","state":"updating","securityGroups":["first","second"]}`},
					{http.StatusOK, `{"id":"fabric","state":"new-server-state","securityGroups":["first","second"]}`},
					{http.StatusOK, `{"id":"fabric","state":"` + tc.state + `","stateMessage":"the bundle could not be rendered","securityGroups":["first","second"]}`},
				}
				client, requests := waiterClient(t, path, responses)
				started := time.Now()
				const interval = 3 * time.Second
				vpc, err := client.WaitForVPCBinding(t.Context(), "us-texas-1", "demo", "fabric", interval)
				if (err != nil) != tc.err || *requests != len(responses) || time.Since(started) != 2*interval {
					t.Fatalf("wait returned %v after %d reads in %s", err, *requests, time.Since(started))
				}
				if tc.err && !strings.Contains(err.Error(), tc.state) {
					t.Fatalf("terminal state %s missing from error %v", tc.state, err)
				}
				if tc.state == "failed" && !strings.Contains(err.Error(), "the bundle could not be rendered") {
					t.Fatalf("the render failure detail is missing from %v", err)
				}
				if vpc.Id != "fabric" || vpc.State == nil || string(*vpc.State) != tc.state ||
					!slices.Equal(vpc.SecurityGroups, []string{"first", "second"}) {
					t.Fatalf("final VPC differs from the service reply: %+v", vpc)
				}
			})
		})
	}
}

func TestSDKVPCBindingWaitKeepsTheFirstObservedUID(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/networking/vpcs/fabric"
	const original = "00000000-0000-4000-8000-000000000001"
	const another = "00000000-0000-4000-8000-000000000002"
	for _, tc := range []struct{ name, uidField string }{
		{"replacement", `,"uid":"` + another + `"`},
		{"missing UID", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, requests := waiterClient(t, path, []waitReply{
					{http.StatusOK, `{"id":"fabric","state":"updating","uid":"` + original + `","securityGroups":["g"]}`},
					{http.StatusOK, `{"id":"fabric","state":"active","securityGroups":["different"]` + tc.uidField + `}`},
				})
				got, err := client.WaitForVPCBinding(t.Context(), "us-texas-1", "demo", "fabric", time.Second)
				var failure *k0rdent.APIError
				if !errors.As(err, &failure) || failure.Operation != "getVPC" || failure.StatusCode != http.StatusOK || *requests != 2 {
					t.Fatalf("wait returned %v after %d requests", err, *requests)
				}
				if got.Uid == nil || got.Uid.String() != original || !slices.Equal(got.SecurityGroups, []string{"g"}) {
					t.Errorf("last confirmed binding = %+v", got)
				}
			})
		})
	}
}

func TestSDKRecognizesTheDefaultVPCBinding(t *testing.T) {
	const vpcID = "00000000-0000-4000-8000-000000000001"
	const otherID = "00000000-0000-4000-8000-000000000002"
	for _, tc := range []struct {
		name   string
		groups []string
		body   string
		status int
		want   bool
	}{
		{"empty binding", []string{}, "", 0, true},
		{"several groups", []string{"default", "additional"}, "", 0, false},
		{"own default", []string{"default"}, `{"ownerKind":"vpc","ownerId":"` + vpcID + `"}`, http.StatusOK, true},
		{"different group", []string{"default"}, `{"id":"other","ownerKind":"vpc","ownerId":"` + vpcID + `"}`, http.StatusOK, false},
		{"legacy owner", []string{"default"}, `{"ownerKind":"vpc"}`, http.StatusOK, true},
		{"another VPC", []string{"default"}, `{"ownerKind":"vpc","ownerId":"` + otherID + `"}`, http.StatusOK, false},
		{"tenant group", []string{"default"}, `{"ownerKind":"project","ownerId":"` + vpcID + `"}`, http.StatusOK, false},
		{"deleted group", []string{"default"}, `{"error":{"code":404,"message":"group absent"}}`, http.StatusNotFound, false},
		{"unavailable group", []string{"default"}, `{"error":{"code":503,"message":"unavailable"}}`, http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second},
				k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					if tc.status == 0 || req.Method != http.MethodGet ||
						req.URL.Path != "/v1/regions/us-texas-1/projects/demo/networking/security-groups/default" {
						t.Fatalf("unexpected group read %s %s", req.Method, req.URL.Path)
					}
					reply := sdkJSONReply(tc.status, tc.body)
					reply.Header.Set("X-Request-Id", "binding-group")
					return reply, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			vpc := k0rdent.VPC{Uid: new(uuid.MustParse(vpcID)), SecurityGroups: tc.groups}
			got, err := client.UsesDefaultVPCBinding(t.Context(), "us-texas-1", "demo", vpc)
			wantRequests := 0
			if tc.status != 0 {
				wantRequests = 1
			}
			var failure *k0rdent.APIError
			switch {
			case tc.name == "different group":
				if !errors.As(err, &failure) || failure.StatusCode != http.StatusOK || failure.Operation != "getSecurityGroup" ||
					!strings.Contains(failure.Message, "different security group") || failure.RequestID != "binding-group" {
					t.Fatalf("binding check returned %v, want the group identity error", err)
				}
			case tc.status == http.StatusServiceUnavailable:
				if !errors.As(err, &failure) || failure.StatusCode != tc.status || failure.RequestID != "binding-group" {
					t.Fatalf("binding check returned %v, want %d", err, tc.status)
				}
			case err != nil:
				t.Fatal(err)
			}
			if got != tc.want || requests != wantRequests {
				t.Fatalf("uses default = %v after %d reads, want %v after %d", got, requests, tc.want, wantRequests)
			}
		})
	}
}

func TestSDKFindsTheVPCDefaultGroupWithoutReadingLaterPages(t *testing.T) {
	const vpcID = "00000000-0000-4000-8000-000000000001"
	const otherID = "00000000-0000-4000-8000-000000000002"
	const path = "/v1/regions/us-texas-1/projects/demo/networking/security-groups"
	const wrongOwner = `{"offset":0,"limit":1,"totalCount":3,"securityGroups":[{"id":"another","ownerKind":"vpc","ownerId":"` + otherID + `"}]}`
	const rightOwner = `{"offset":1,"limit":1,"totalCount":3,"securityGroups":[{"id":"default","ownerKind":"vpc","ownerId":"` + vpcID + `"}]}`
	const absent = `{"offset":0,"limit":1,"totalCount":0,"securityGroups":[]}`
	const repeatedOwner = `{"offset":1,"limit":1,"totalCount":3,"securityGroups":[{"id":"another","ownerKind":"vpc","ownerId":"` + otherID + `"}]}`
	const wideCount = `{"offset":0,"limit":1,"totalCount":1,"securityGroups":[{"id":"default","ownerKind":"vpc","ownerId":"` + vpcID + `","ruleCount":4294967297}]}`
	const unknownGroup = `{"id":"another","ownerKind":"vpc"}`
	const unknownOwner = `{"offset":0,"limit":1,"totalCount":3,"securityGroups":[` + unknownGroup + `]}`
	const unknownOwnerWithoutTotal = `{"offset":0,"limit":1,"securityGroups":[` + unknownGroup + `]}`
	const catalogEnd = `{"offset":1,"limit":1,"securityGroups":[]}`
	for _, tc := range []struct {
		name        string
		replies     []waitReply
		noUID       bool
		found       bool
		wantCode    int
		wantProblem string
	}{
		{"owner on the second of three pages", []waitReply{{http.StatusOK, wrongOwner}, {http.StatusOK, rightOwner}}, false, true, 0, ""},
		{"empty catalog", []waitReply{{http.StatusOK, absent}}, false, false, 0, ""},
		{"empty catalog with no paging metadata", []waitReply{{http.StatusOK, `{"securityGroups":[]}`}}, false, false, 0, ""},
		{"one row with no paging metadata", []waitReply{{http.StatusOK, `{"securityGroups":[{"id":"default","ownerKind":"vpc","ownerId":"` + vpcID + `"}]}`}}, false, false, 0, "no offset paging metadata"},
		{"nonpositive catalog limit", []waitReply{{http.StatusOK, `{"securityGroups":[],"limit":0}`}}, false, false, 0, "nonpositive page limit"},
		{"failed continuation", []waitReply{{http.StatusOK, wrongOwner}, {http.StatusServiceUnavailable, `{"error":{"code":503,"message":"unavailable"}}`}}, false, false, http.StatusServiceUnavailable, ""},
		{"unknown VPC UID", nil, true, false, 0, ""},
		{"repeated group ID", []waitReply{{http.StatusOK, wrongOwner}, {http.StatusOK, repeatedOwner}}, false, false, 0, "repeated group"},
		{"unneeded wide rule count", []waitReply{{http.StatusOK, wideCount}}, false, true, 0, ""},
		{"verified owner after unknown owner", []waitReply{{http.StatusOK, unknownOwner}, {http.StatusOK, rightOwner}}, false, true, 0, ""},
		{"unknown owner prevents absence", []waitReply{{http.StatusOK, unknownOwnerWithoutTotal}, {http.StatusOK, catalogEnd}}, false, false, 0, "missing a VPC owner UID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{AttemptTimeout: time.Second},
				k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
					if requests >= len(tc.replies) || req.Method != http.MethodGet ||
						req.URL.Path != path || req.URL.Query().Get("offset") != strconv.Itoa(requests) {
						t.Fatalf("unexpected catalog request %d: %s %s", requests, req.Method, req.URL)
					}
					reply := tc.replies[requests]
					requests++
					return sdkJSONReply(reply.status, reply.body), nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			observed := k0rdent.VPC{Uid: new(uuid.MustParse(vpcID)), SecurityGroups: []string{"tenant-configured"}}
			if tc.noUID {
				observed.Uid = nil
			}
			found, err := client.HasVPCDefaultSecurityGroup(t.Context(), "us-texas-1", "demo", observed)
			if tc.wantProblem != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantProblem) {
					t.Fatalf("catalog read returned %v, want an error mentioning %q", err, tc.wantProblem)
				}
			} else if tc.noUID || tc.wantCode != 0 {
				var failure *k0rdent.APIError
				if !errors.As(err, &failure) || failure.StatusCode != tc.wantCode || failure.Operation != "listSecurityGroups" {
					t.Fatalf("catalog read returned %v, want listSecurityGroups error with status %d", err, tc.wantCode)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if found != tc.found || requests != len(tc.replies) {
				t.Fatalf("found = %v after %d reads, want %v after %d", found, requests, tc.found, len(tc.replies))
			}
		})
	}
}

func TestVPCDefaultGroupRejectsConflictingSelfLinks(t *testing.T) {
	const uid = "00000000-0000-4000-8000-000000000001"
	for _, link := range []string{
		"/v1/regions/other/projects/demo/networking/security-groups/default",
		"/v1/regions/west/projects/other/networking/security-groups/default",
		"/v1/regions/west/projects/demo/networking/security-groups/another",
	} {
		t.Run(link, func(t *testing.T) {
			row := `{"id":"default","ownerKind":"vpc","ownerId":"` + uid + `","selfLink":"` + link + `"}`
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				body := row
				if strings.HasSuffix(req.URL.Path, "/security-groups") {
					body = `{"securityGroups":[` + row + `],"offset":0,"limit":1,"totalCount":1}`
				}
				reply := sdkJSONReply(http.StatusOK, body)
				reply.Header.Set("X-Request-Id", "default-link")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			vpc := k0rdent.VPC{Uid: new(uuid.MustParse(uid)), SecurityGroups: []string{"default"}}
			found, err := client.UsesDefaultVPCBinding(t.Context(), "west", "demo", vpc)
			assertRejectedDefaultGroup(t, found, err, "getSecurityGroup")
			found, err = client.HasVPCDefaultSecurityGroup(t.Context(), "west", "demo", vpc)
			assertRejectedDefaultGroup(t, found, err, "listSecurityGroups")
			if calls != 2 {
				t.Errorf("default-group checks issued %d requests, want two", calls)
			}
		})
	}
}

func assertRejectedDefaultGroup(t *testing.T, found bool, err error, operation string) {
	t.Helper()
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if found || !ok || failure.Operation != operation || failure.StatusCode != http.StatusOK || failure.RequestID != "default-link" {
		t.Errorf("%s confirmed default group = %v, error = %v", operation, found, err)
	}
}
