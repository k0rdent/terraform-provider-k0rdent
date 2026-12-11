package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestSubnetWaitUsesTheNetworkScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric/subnets/tenant"
		responses := []waitReply{
			{http.StatusNotFound, `{"error":{"code":404,"message":"not visible yet"}}`},
			{http.StatusOK, `{"id":"tenant","state":"new-server-state"}`},
			{http.StatusOK, `{"id":"tenant","state":"active","cidr":"192.0.2.0/24"}`},
		}
		client, requests := waiterClient(t, path, responses)
		subnet, err := client.WaitForSubnet(t.Context(), "us-texas-1", "demo", "fabric", "tenant", time.Second)
		if err != nil || *requests != len(responses) || subnet.Id == nil || *subnet.Id != "tenant" ||
			subnet.State == nil || *subnet.State != k0rdent.SubnetStateActive {
			t.Fatalf("wait returned %+v after %d requests, %v", subnet, *requests, err)
		}
	})
}

func TestSubnetWaitTreatsACodeOnly404AsServiceNotFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric/subnets/tenant"
		responses := []waitReply{
			{http.StatusNotFound, `{"error":{"code":404}}`},
			{http.StatusOK, `{"id":"tenant","state":"active","cidr":"192.0.2.0/24"}`},
		}
		client, requests := waiterClient(t, path, responses)
		subnet, err := client.WaitForSubnet(t.Context(), "us-texas-1", "demo", "fabric", "tenant", time.Second)
		if err != nil || *requests != len(responses) || subnet.State == nil || *subnet.State != k0rdent.SubnetStateActive {
			t.Fatalf("wait returned %+v after %d requests, %v", subnet, *requests, err)
		}
	})
}

func TestSecurityGroupDeletionWaitEndsAtServiceNotFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/security-groups/temporary"
		responses := []waitReply{
			{http.StatusOK, `{"state":"deleting","rules":{"ingress":[],"egress":[]}}`},
			{http.StatusNotFound, `{"error":{"code":404,"message":"gone"}}`},
		}
		client, requests := waiterClient(t, path, responses)
		err := client.WaitForSecurityGroupDeletion(t.Context(), "us-texas-1", "demo", "temporary", time.Second)
		if err != nil || *requests != len(responses) {
			t.Fatalf("delete wait returned %v after %d requests", err, *requests)
		}
	})
}

func TestInstanceGroupDeletionDistinguishesCancellationFromTeardownFailure(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/compute/instance-groups/temporary"
	gone := waitReply{http.StatusNotFound, `{"error":{"code":404,"message":"gone"}}`}
	for _, tc := range []struct {
		name       string
		responses  []waitReply
		wantFailed bool
	}{
		{
			name: "create being canceled",
			responses: []waitReply{
				{http.StatusOK, `{"state":"creating"}`},
				{http.StatusOK, `{"state":"failed"}`},
				{http.StatusOK, `{"state":"failed"}`},
				gone,
			},
		},
		{
			name: "cancellation reported on the first read",
			responses: []waitReply{
				{http.StatusOK, `{"state":"failed","stateReason":"CANCELLED"}`},
				{http.StatusOK, `{"state":"failed"}`},
				gone,
			},
		},
		{
			name: "teardown fails after canceling create",
			responses: []waitReply{
				{http.StatusOK, `{"state":"creating"}`},
				{http.StatusOK, `{"state":"failed"}`},
				{http.StatusOK, `{"state":"deleting"}`},
				{http.StatusOK, `{"state":"failed","stateReason":"CANCELLED"}`},
			},
			wantFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, requests := waiterClient(t, path, tc.responses)
				err := client.WaitForInstanceGroupDeletion(t.Context(), "us-texas-1", "demo", "temporary", time.Second)
				if *requests != len(tc.responses) || (err != nil) != tc.wantFailed {
					t.Fatalf("delete wait returned %v after %d requests", err, *requests)
				}
				if tc.wantFailed && !strings.Contains(err.Error(), `waiting for "temporary" (last state "failed")`) {
					t.Fatalf("failed teardown lacked its final state: %v", err)
				}
			})
		})
	}
}

func TestProjectDeletionWaitUsesOrganizationAndSteadyStatus(t *testing.T) {
	const path = "/v1/regions/global/organizations/example-org/projects/temporary"
	synctest.Test(t, func(t *testing.T) {
		responses := []waitReply{
			{http.StatusOK, `{"status":"deleting"}`},
			{http.StatusNotFound, `{"error":{"code":404,"message":"gone"}}`},
		}
		client, requests := waiterClient(t, path, responses)
		err := client.WaitForProjectDeletion(t.Context(), "example-org", "temporary", time.Second)
		if err != nil || *requests != len(responses) {
			t.Fatalf("project deletion wait returned %v after %d requests", err, *requests)
		}
	})
	for _, status := range []string{"active", "suspended", "disabled"} {
		t.Run(status, func(t *testing.T) {
			client, requests := waiterClient(t, path, []waitReply{{http.StatusOK, `{"status":"` + status + `"}`}})
			err := client.WaitForProjectDeletion(t.Context(), "example-org", "temporary", time.Second)
			if err == nil || !strings.Contains(err.Error(), `resource entered "`+status+`"`) || *requests != 1 {
				t.Fatalf("project deletion wait returned %v after %d requests", err, *requests)
			}
		})
	}
	t.Run("gateway not found", func(t *testing.T) {
		client, requests := waiterClient(t, path, []waitReply{{http.StatusNotFound, `{"message":"no route"}`}})
		err := client.WaitForProjectDeletion(t.Context(), "example-org", "temporary", time.Second)
		var apiErr *k0rdent.APIError
		if !errors.As(err, &apiErr) || apiErr.Envelope != k0rdent.EnvelopeGateway || *requests != 1 {
			t.Fatalf("project deletion wait returned %v after %d requests", err, *requests)
		}
	})
}

func TestFileStoreReadinessFailsWhenTheStoreIsBeingDeleted(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
	client, requests := waiterClient(t, path, []waitReply{{http.StatusOK, `{"id":"export","state":"deleting"}`}})
	store, err := client.WaitForFileStore(t.Context(), "us-texas-1", "demo", "export", time.Second)
	if err == nil || !strings.Contains(err.Error(), "deleting") || *requests != 1 ||
		store.State == nil || *store.State != k0rdent.FileStoreStateDeleting {
		t.Fatalf("wait returned %+v after %d requests, %v", store, *requests, err)
	}
}

func TestFileStoreConsumerWaitTracksTheRequestedGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
		replies := []waitReply{
			{http.StatusOK, `{"state":"active","consumerStatus":[{"ref":"other","state":"active"}]}`},
			{http.StatusOK, `{"state":"active","consumerStatus":[{"ref":"workers","state":"creating"}]}`},
			{http.StatusOK, `{"state":"active","consumerStatus":[{"ref":"workers","state":"failed","stateReason":"GROUP_NO_LONGER_GRANTABLE"}]}`},
		}
		client, requests := waiterClient(t, path, replies)
		grant, err := client.WaitForFileStoreConsumer(t.Context(), "us-texas-1", "demo", "export", "workers", time.Second)
		if err == nil || !strings.Contains(err.Error(), `"export/workers"`) ||
			!strings.Contains(err.Error(), `resource entered "failed"`) || *requests != len(replies) ||
			grant.StateReason == nil || *grant.StateReason != k0rdent.FileStoreConsumerStateReasonGROUPNOLONGERGRANTABLE {
			t.Fatalf("grant wait returned %+v after %d requests, %v", grant, *requests, err)
		}
	})
}

func TestFileStoreConsumerWaitKeepsLastObservationAfterGrantDisappears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusOK, `{"state":"active","consumerStatus":[{"ref":"workers","state":"creating"}]}`},
			{http.StatusOK, `{"state":"active","consumerStatus":[]}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		grant, err := client.WaitForFileStoreConsumer(ctx, "us-texas-1", "demo", "export", "workers", time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), `last state "creating"`) || *requests != 2 ||
			grant.State == nil || *grant.State != k0rdent.FileStoreConsumerStatusStateCreating {
			t.Fatalf("grant wait returned %+v after %d requests, %v", grant, *requests, err)
		}
	})
}

func TestFileStoreConsumerWaitReturnsGrantFromFinalStoreFailure(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
	client, requests := waiterClient(t, path, []waitReply{
		{http.StatusOK, `{"state":"failed","consumerStatus":[{"ref":"workers","state":"failed","stateMessage":"grant could not be written"}]}`},
	})
	grant, err := client.WaitForFileStoreConsumer(t.Context(), "us-texas-1", "demo", "export", "workers", time.Second)
	if err == nil || !strings.Contains(err.Error(), `file store entered "failed"`) || *requests != 1 ||
		grant.StateMessage == nil || *grant.StateMessage != "grant could not be written" {
		t.Fatalf("grant wait returned %+v after %d requests, %v", grant, *requests, err)
	}
}

func TestNetworkReadinessStopsAtFailed(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric"
	client, requests := waiterClient(t, path, []waitReply{{http.StatusOK, `{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"state":"failed"}`}})
	network, err := client.WaitForNetwork(t.Context(), "us-texas-1", "demo", "fabric", time.Second)
	if err == nil || !strings.Contains(err.Error(), `resource entered "failed"`) || *requests != 1 ||
		network.ID != "fabric" || network.State != "failed" {
		t.Fatalf("wait returned %+v after %d requests, %v", network, *requests, err)
	}
}

func TestNetworkDeletionWaitEndsAtSteadyState(t *testing.T) {
	for _, state := range []string{"active", "creating", "updating"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := 0
				client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
					requests++
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body: io.NopCloser(strings.NewReader(
							`{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"state":"` + state + `"}`)),
					}, nil
				})))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				err = client.WaitForNetworkDeletion(ctx, "us-texas-1", "demo", "fabric", time.Second)
				if err == nil || !strings.Contains(err.Error(), `resource entered "`+state+`"`) || requests != 1 {
					t.Fatalf("delete wait returned %v after %d requests", err, requests)
				}
			})
		})
	}
}

func TestWaitHonorsPollIntervalWithoutAHiddenLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric"
		const interval = 15 * time.Millisecond
		const pending = 61
		replies := make([]waitReply, pending, pending+1)
		for i := range replies {
			replies[i] = waitReply{http.StatusOK, `{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"state":"creating"}`}
		}
		replies = append(replies, waitReply{http.StatusOK, `{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"state":"active"}`})
		client, requests := waiterClient(t, path, replies)
		started := time.Now()
		got, err := client.WaitForNetwork(t.Context(), "us-texas-1", "demo", "fabric", interval)
		if err != nil || got.State != "active" || *requests != len(replies) || time.Since(started) != pending*interval {
			t.Fatalf("wait returned %+v after %d requests and %v, %v", got, *requests, time.Since(started), err)
		}
	})
}

func TestWaitCarriesTheCallerDeadlineIntoAHungRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 1500 * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		attempts := 0
		transport := transportFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"state":"updating"}`)),
				}, nil
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		got, err := client.WaitForNetwork(ctx, "us-texas-1", "demo", "fabric", time.Second)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), `last state "updating"`) ||
			got.ID != "fabric" || got.State != "updating" || attempts != 2 || time.Since(started) != budget {
			t.Fatalf("wait returned %+v after %d requests and %v, %v", got, attempts, time.Since(started), err)
		}
	})
}

func TestFileStoreDeletionWaitsPastDeletingAndStopsOnFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
		replies := []waitReply{
			{http.StatusOK, `{"id":"export","state":"deleting"}`},
			{http.StatusOK, `{"id":"export","state":"failed"}`},
		}
		client, requests := waiterClient(t, path, replies)
		err := client.WaitForFileStoreDeletion(t.Context(), "us-texas-1", "demo", "export", time.Second)
		if err == nil || !strings.Contains(err.Error(), `resource entered "failed"`) || *requests != len(replies) {
			t.Fatalf("delete wait returned %v after %d requests", err, *requests)
		}
	})
}

type waitReply struct {
	status int
	body   string
}

func waiterClient(t *testing.T, path string, replies []waitReply) (*sdk.Client, *int) {
	t.Helper()
	var attempts int
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != path || attempts >= len(replies) {
			t.Fatalf("unexpected request %s %s, attempt %d", req.Method, req.URL, attempts+1)
		}
		reply := replies[attempts]
		attempts++
		return &http.Response{
			StatusCode: reply.status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(reply.body)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	return client, &attempts
}

func TestSDKProjectReadKeepsTheCheckedReceipt(t *testing.T) {
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/regions/global/organizations/org/projects/wanted" {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		answer := sdkJSONReply(http.StatusOK, `{"id":"wanted","organizationId":"elsewhere"}`)
		answer.Header.Set("X-Request-Id", "project-read")
		return answer, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.GetProjectInOrg(t.Context(), "org", "wanted")
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if got.Id != nil || !ok || failure.Operation != "getProjectInOrg" || failure.RequestID != "project-read" {
		t.Fatalf("checked project = %+v, error = %v", got, err)
	}
}

func TestSDKProjectDeleteRequiresNoContent(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodDelete || req.URL.Path != "/v1/regions/global/organizations/org/projects/wanted" {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				}
				answer := sdkJSONReply(status, "")
				answer.Header.Set("X-Request-Id", "project-delete")
				return answer, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			err = client.DeleteProjectInOrg(t.Context(), "org", "wanted")
			if calls != 1 {
				t.Fatalf("delete sent %d requests", calls)
			}
			if status == http.StatusNoContent {
				if err != nil {
					t.Fatalf("delete returned %v", err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "deleteProjectInOrg" || failure.StatusCode != status || failure.RequestID != "project-delete" {
				t.Fatalf("unexpected delete response returned %v", err)
			}
		})
	}
}
