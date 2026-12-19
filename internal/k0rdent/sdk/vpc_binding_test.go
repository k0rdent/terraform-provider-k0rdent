package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

func TestVPCBindingExchangeDistinguishesAcceptanceFromRefusal(t *testing.T) {
	const body = `{"id":"test-vpc","securityGroups":[]}`
	for _, status := range []int{http.StatusAccepted, http.StatusOK, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
				reply := sdkJSONReply(status, body)
				reply.Header.Set("X-Request-Id", "binding-status")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			client := vpc.BindingClient{Wire: wire.ClientInterface}
			write, answer, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", nil, nil)
			accepted := status == http.StatusAccepted
			if write.Accepted != accepted || answer.HTTP == nil || answer.HTTP.StatusCode != status ||
				k0rdent.RequestIDFromHeader(answer.HTTP.Header) != "binding-status" {
				t.Fatalf("binding write = %+v, HTTP response = %v, error = %v", write, answer.HTTP, err)
			}
			if accepted {
				if err != nil || write.Receipt.Id != "test-vpc" || write.Receipt.SecurityGroups == nil {
					t.Fatalf("accepted binding = %+v, %v", write, err)
				}
			} else if failure, ok := errors.AsType[*k0rdent.APIError](err); !ok ||
				failure.StatusCode != status || failure.Operation != "setVPCSecurityGroups" || write.Receipt.Id != "" {
				t.Fatalf("unaccepted binding = %+v, %v", write, err)
			}
		})
	}
}

func TestVPCBindingRetainsIdentityFromAnIncompleteReceipt(t *testing.T) {
	const uid = "00000000-0000-4000-8000-000000000001"
	wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/regions/test/projects/demo/networking/vpcs/test-vpc" {
			t.Fatalf("binding watch sent %s %s", req.Method, req.URL.Path)
		}
		answer := sdkJSONReply(http.StatusAccepted, `{"id":"test-vpc","uid":"`+uid+`"}`)
		answer.Header.Set("X-Request-Id", "incomplete-binding")
		return answer, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	client := vpc.BindingClient{Wire: wire.ClientInterface}
	watch := client.WatchBinding("test", "demo", "test-vpc", nil)
	write, _, err := watch.SetVPCSecurityGroups(t.Context(), []string{"requested"})
	if !write.Accepted || write.UID == nil || write.UID.String() != uid || write.ReceiptConflict != nil {
		t.Fatalf("write = %+v, error = %v", write, err)
	}
	checkMissingVPCBinding(t, write.Receipt, err, "setVPCSecurityGroups", http.StatusAccepted, "incomplete-binding")
	if watch.UID() == nil || watch.UID().String() != uid {
		t.Fatalf("watch lost the UID in the accepted receipt: %v", watch.UID())
	}
}

func TestVPCBindingReceiptChecksTheExpectedUID(t *testing.T) {
	want := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	for _, test := range []struct {
		name, body, problem string
		conflict            bool
		groups              []string
	}{
		{"omitted UID", `{"id":"test-vpc","securityGroups":["requested"]}`, "", false, []string{"requested"}},
		{"conflicting UID", `{"id":"test-vpc","uid":"00000000-0000-4000-8000-000000000002"}`, "different VPC UID", true, nil},
		{"conflicting ID", `{"id":"other"}`, "different VPC", true, nil},
		{"conflicting scope", `{"id":"test-vpc","projectId":"other"}`, "another region or project", true, nil},
		{"conflicting self link", `{"selfLink":"/v1/regions/test/projects/other/networking/vpcs/test-vpc"}`, "another region or project", true, nil},
		{"missing groups", `{"id":"test-vpc"}`, "", false, nil},
		{"null groups", `{"id":"test-vpc","securityGroups":null}`, "", false, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
				reply := sdkJSONReply(http.StatusAccepted, test.body)
				reply.Header.Set("X-Request-Id", "binding-receipt")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			client := vpc.BindingClient{Wire: wire.ClientInterface}
			write, _, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", nil, &want)
			if !write.Accepted || (write.ReceiptConflict != nil) != test.conflict {
				t.Fatalf("binding acceptance or receipt conflict = %+v, %v", write, err)
			}
			got := write.Receipt
			if test.problem == "" {
				if err != nil || got.Uid == nil || *got.Uid != want || got.SecurityGroups == nil || !slices.Equal(got.SecurityGroups, test.groups) {
					t.Fatalf("receipt = %+v, %v", got, err)
				}
				if test.groups == nil && write.Groups() != nil {
					t.Fatalf("omitted groups supplied binding ownership evidence: %v", write.Groups())
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "setVPCSecurityGroups" || failure.StatusCode != http.StatusAccepted ||
				failure.RequestID != "binding-receipt" || !strings.Contains(failure.Message, test.problem) ||
				got.SecurityGroups != nil || got.Uid != nil {
				t.Fatalf("rejected receipt = %+v, %v", got, err)
			}
		})
	}
}

func TestSDKVPCBindingWritesAnArray(t *testing.T) {
	for _, tt := range []struct {
		name   string
		groups []string
		wire   string
		bound  []string
	}{
		{"nil clears", nil, `{"securityGroups":[]}`, []string{"default"}},
		{"empty clears", []string{}, `{"securityGroups":[]}`, []string{"default"}},
		{"replace in order", []string{"second", "first"}, `{"securityGroups":["second","first"]}`, []string{"second", "first"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var posts int
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				posts++
				body, err := io.ReadAll(req.Body)
				if err != nil || string(body) != tt.wire || req.Method != http.MethodPost ||
					!strings.HasSuffix(req.URL.Path, "/vpcs/test-vpc") {
					t.Fatalf("request = %s %s %s, read error %v", req.Method, req.URL, body, err)
				}
				return sdkJSONReply(http.StatusAccepted, `{"id":"test-vpc","securityGroups":["`+strings.Join(tt.bound, `","`)+`"]}`), nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			request := k0rdent.VPCSecurityGroupsRequest{SecurityGroups: tt.groups}
			bound, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", request)
			if err != nil || !slices.Equal(bound.SecurityGroups, tt.bound) || posts != 1 || (request.SecurityGroups == nil) != (tt.groups == nil) {
				t.Fatalf("binding = %v, writes = %d, original request = %v, error = %v", bound.SecurityGroups, posts, request.SecurityGroups, err)
			}
		})
	}
}

func TestSDKVPCBindingRejectsAReceiptForDifferentGroups(t *testing.T) {
	for _, echoed := range []string{`["first","other"]`, `["second","first"]`, `[]`} {
		t.Run(echoed, func(t *testing.T) {
			writes := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				}
				writes++
				answer := sdkJSONReply(http.StatusAccepted, `{"id":"test-vpc","securityGroups":`+echoed+`}`)
				answer.Header.Set("X-Request-ID", "binding-groups")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			request := k0rdent.VPCSecurityGroupsRequest{SecurityGroups: []string{"first", "second"}}
			got, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", request)
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.StatusCode != http.StatusAccepted || failure.Operation != "setVPCSecurityGroups" ||
				failure.RequestID != "binding-groups" || !strings.Contains(failure.Message, "requested security groups in order") ||
				got.Id != "" || got.SecurityGroups != nil || writes != 1 {
				t.Fatalf("receipt = %+v, error = %v, writes = %d", got, err, writes)
			}
		})
	}
}

func TestSDKVPCBindingReadsOmittedOrNullGroupsAsEmpty(t *testing.T) {
	for _, body := range []string{`{"id":"test-vpc"}`, `{"id":"test-vpc","securityGroups":null}`, `{"id":"test-vpc","securityGroups":[]}`} {
		t.Run(body, func(t *testing.T) {
			var calls int
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				status := http.StatusOK
				if req.Method == http.MethodPost {
					status = http.StatusAccepted
				}
				answer := sdkJSONReply(status, body)
				answer.Header.Set("X-Request-ID", "binding-observation")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}

			got, readErr := client.GetVPC(t.Context(), "test", "demo", "test-vpc")
			set, writeErr := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", k0rdent.VPCSecurityGroupsRequest{})
			usesDefault, defaultErr := client.UsesDefaultVPCBinding(t.Context(), "test", "demo", got)
			if calls != 2 {
				t.Fatalf("wire calls = %d, want one read and one write", calls)
			}
			if readErr != nil || writeErr != nil || defaultErr != nil || !usesDefault ||
				got.Id != "test-vpc" || set.Id != "test-vpc" || got.SecurityGroups == nil ||
				set.SecurityGroups == nil || len(got.SecurityGroups) != 0 || len(set.SecurityGroups) != 0 {
				t.Fatalf("empty binding read = %+v, %v; write = %+v, %v; uses default = %t, %v",
					got, readErr, set, writeErr, usesDefault, defaultErr)
			}
		})
	}
}

func checkMissingVPCBinding(t *testing.T, observed k0rdent.VPC, err error, operation string, status int, requestID string) {
	t.Helper()
	var failure *k0rdent.APIError
	if observed.Id != "" || observed.SecurityGroups != nil || !errors.As(err, &failure) || failure.Operation != operation ||
		failure.StatusCode != status || failure.RequestID != requestID || !strings.Contains(failure.Message, "securityGroups") {
		t.Fatalf("%s returned %+v, %v", operation, observed, err)
	}
}

func TestSDKVPCBindingRefusesAReplyForAnotherVPC(t *testing.T) {
	var methods []string
	client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{Retries: 2, AttemptTimeout: time.Second},
		k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			methods = append(methods, req.Method)
			status := http.StatusOK
			if req.Method == http.MethodPost {
				status = http.StatusAccepted
			}
			answer := sdkJSONReply(status, `{"id":"other-vpc","securityGroups":["group"]}`)
			answer.Header.Set("X-Request-ID", "wrong-vpc")
			return answer, nil
		})))
	if err != nil {
		t.Fatal(err)
	}
	check := func(got k0rdent.VPC, err error, operation string, status int) {
		t.Helper()
		var failure *k0rdent.APIError
		if got.Id != "" || got.SecurityGroups != nil || !errors.As(err, &failure) || failure.Operation != operation ||
			failure.StatusCode != status || failure.RequestID != "wrong-vpc" || !strings.Contains(failure.Message, "different VPC") {
			t.Errorf("%s returned %+v, %v", operation, got, err)
		}
	}
	got, err := client.GetVPC(t.Context(), "test", "demo", "test-vpc")
	check(got, err, "getVPC", http.StatusOK)
	got, err = client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", k0rdent.VPCSecurityGroupsRequest{})
	check(got, err, "setVPCSecurityGroups", http.StatusAccepted)
	if !slices.Equal(methods, []string{http.MethodGet, http.MethodPost}) {
		t.Fatalf("requests = %v, want one read and one write", methods)
	}
}

func TestSDKVPCBindingRefusesAReplyFromAnotherScope(t *testing.T) {
	for _, body := range []string{
		`{"id":"test-vpc","region":"other","securityGroups":["foreign"]}`,
		`{"id":"test-vpc","projectId":"other","securityGroups":["foreign"]}`,
		`{"id":"test-vpc","selfLink":"/v1/regions/test/projects/other/networking/vpcs/test-vpc","securityGroups":["foreign"]}`,
		`{"id":"test-vpc","selfLink":"/v1/regions/test/projects/demo/networking/vpcs/other-vpc","securityGroups":["foreign"]}`,
		`{"selfLink":"/v1/regions/test/projects/demo/networking/vpcs/other-vpc","securityGroups":["foreign"]}`,
	} {
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
			status := http.StatusOK
			if req.Method == http.MethodPost {
				status = http.StatusAccepted
			}
			reply := sdkJSONReply(status, body)
			reply.Header.Set("X-Request-Id", "binding-scope")
			return reply, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		read, err := client.GetVPC(t.Context(), "test", "demo", "test-vpc")
		assertVPCScopeError(t, read, err, "getVPC", http.StatusOK)
		write, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", k0rdent.VPCSecurityGroupsRequest{})
		assertVPCScopeError(t, write, err, "setVPCSecurityGroups", http.StatusAccepted)
	}
}

func assertVPCScopeError(t *testing.T, observed k0rdent.VPC, err error, operation string, status int) {
	t.Helper()
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.Operation != operation || failure.StatusCode != status ||
		failure.RequestID != "binding-scope" || observed.Id != "" || observed.SecurityGroups != nil {
		t.Fatalf("%s returned %+v, %v", operation, observed, err)
	}
}

func TestVPCListPagingMetadata(t *testing.T) {
	for _, test := range []struct {
		name, body, message string
		params              *k0rdent.ListVPCsParams
	}{
		{"cursor on an offset reply", `{"vpcs":[{"id":"one","securityGroups":[]}],"nextPageToken":"more"}`, "cursor for an offset request", &k0rdent.ListVPCsParams{Offset: new(int32)}},
		{"offset on a cursor reply", `{"vpcs":[{"id":"one","securityGroups":[]}],"offset":0}`, "", &k0rdent.ListVPCsParams{PageSize: new(2)}},
		{"mixed reply", `{"vpcs":[{"id":"one","securityGroups":[]}],"limit":1,"nextPageToken":"more"}`, "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
				reply := sdkJSONReply(http.StatusOK, test.body)
				reply.Header.Set("X-Request-Id", "vpc-paging")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListVPCs(t.Context(), "test", "demo", test.params)
			if test.message == "" {
				if err != nil || len(page.Vpcs) != 1 || page.Vpcs[0].Id != "one" {
					t.Fatalf("cursor page returned %+v, %v", page, err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "listVPCs" || failure.StatusCode != http.StatusOK ||
				failure.RequestID != "vpc-paging" || !strings.Contains(failure.Message, test.message) ||
				page.Vpcs != nil || page.NextPageToken != nil || page.Offset != nil || page.Limit != nil {
				t.Errorf("contradictory VPC page = %+v, error = %v", page, err)
			}
		})
	}
}

func TestSDKVPCListChecksScopeAndAcceptsOmittedGroups(t *testing.T) {
	for _, tc := range []struct {
		name, row, message string
	}{
		{"missing groups", `{"id":"second"}`, ""},
		{"null groups", `{"id":"second","securityGroups":null}`, ""},
		{"wrong project", `{"id":"second","securityGroups":[],"projectId":"other"}`, "another region or project"},
		{"wrong region", `{"id":"second","securityGroups":[],"region":"other"}`, "another region or project"},
		{"wrong project link", `{"id":"second","securityGroups":[],"selfLink":"/v1/regions/test/projects/other/networking/vpcs/second"}`, "another region or project"},
		{"wrong VPC link", `{"id":"second","securityGroups":[],"selfLink":"/v1/regions/test/projects/demo/networking/vpcs/other"}`, "different VPC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cursors []string
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/regions/test/projects/demo/networking/vpcs" ||
					req.Header.Get("X-Read-Label") != "vpc-catalog" {
					t.Fatalf("unexpected VPC page request %s", req.URL)
				}
				cursor := req.URL.Query().Get("pageToken")
				cursors = append(cursors, cursor)
				if cursor == "" {
					return sdkJSONReply(http.StatusOK, `{"vpcs":[{"id":"first","securityGroups":[],"selfLink":"https://example.test/gateway/v1/regions/test/projects/demo/networking/vpcs/first"}],"nextPageToken":"more"}`), nil
				}
				answer := sdkJSONReply(http.StatusOK, `{"vpcs":[{"id":"valid","securityGroups":[]},`+tc.row+`]}`)
				answer.Header.Set("X-Request-ID", "binding-observation")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}

			var ids []string
			var failures int
			params := &k0rdent.ListVPCsParams{PageToken: new("")}
			label := func(_ context.Context, req *http.Request) error {
				req.Header.Set("X-Read-Label", "vpc-catalog")
				return nil
			}
			for observed, err := range client.AllVPCs(t.Context(), "test", "demo", params, label) {
				if err != nil {
					if tc.message == "" {
						t.Fatalf("empty binding was refused: %v", err)
					}
					failure, ok := errors.AsType[*k0rdent.APIError](err)
					if !ok || failure.Operation != "listVPCs" || failure.StatusCode != http.StatusOK ||
						failure.RequestID != "binding-observation" || !strings.Contains(failure.Message, tc.message) ||
						observed.Id != "" || observed.SecurityGroups != nil {
						t.Fatalf("listVPCs returned %+v, %v", observed, err)
					}
					failures++
					continue
				}
				if observed.SecurityGroups == nil {
					t.Errorf("VPC %q has no binding observation", observed.Id)
				}
				ids = append(ids, observed.Id)
			}
			wantIDs, wantFailures := []string{"first"}, 1
			if tc.message == "" {
				wantIDs, wantFailures = []string{"first", "valid", "second"}, 0
			}
			if !slices.Equal(ids, wantIDs) || failures != wantFailures || !slices.Equal(cursors, []string{"", "more"}) {
				t.Fatalf("yielded IDs %v, failures %d, requested cursors %v", ids, failures, cursors)
			}
		})
	}
}

func TestSDKVPCBindingReadBackAfterInterruptedReceipt(t *testing.T) {
	var methods []string
	client, err := sdk.NewWithRetryPolicy("https://example.test", sdk.RetryPolicy{Retries: 2, AttemptTimeout: time.Second}, k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		methods = append(methods, req.Method)
		if req.Method == http.MethodPost {
			answer := sdkJSONReply(http.StatusAccepted, "")
			answer.Header.Set("X-Request-ID", "accepted-binding")
			answer.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
			return answer, nil
		}
		return sdkJSONReply(http.StatusOK, `{"id":"test-vpc","securityGroups":["first"]}`), nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	set, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", k0rdent.VPCSecurityGroupsRequest{SecurityGroups: []string{"first"}})
	var failure *k0rdent.APIError
	if set.SecurityGroups != nil || !errors.Is(err, io.ErrUnexpectedEOF) || !errors.As(err, &failure) ||
		failure.StatusCode != http.StatusAccepted || failure.RequestID != "accepted-binding" || failure.Operation != "setVPCSecurityGroups" {
		t.Fatalf("interrupted write returned %+v, %v", set, err)
	}
	observed, err := client.GetVPC(t.Context(), "test", "demo", "test-vpc")
	if err != nil || !slices.Equal(observed.SecurityGroups, []string{"first"}) || !slices.Equal(methods, []string{http.MethodPost, http.MethodGet}) {
		t.Fatalf("observed groups = %v, requests = %v, error = %v", observed.SecurityGroups, methods, err)
	}
}

func TestVPCBindingExchangeRetainsAcceptanceAfterAnInterruptedBody(t *testing.T) {
	for _, status := range []int{http.StatusAccepted, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
				answer := sdkJSONReply(status, "")
				answer.Header.Set("X-Request-Id", "interrupted-binding")
				answer.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			client := vpc.BindingClient{Wire: wire.ClientInterface}
			write, answer, err := client.SetVPCSecurityGroups(t.Context(), "test", "demo", "test-vpc", nil, nil)
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if answer.HTTP != nil || write.Accepted != (status == http.StatusAccepted) || write.Receipt.Id != "" ||
				!ok || failure.StatusCode != status || failure.RequestID != "interrupted-binding" || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("binding write = %+v, HTTP response = %v, error = %v", write, answer.HTTP, err)
			}
		})
	}
}
