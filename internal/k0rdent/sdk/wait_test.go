package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestClusterWaitToleratesProvisionalFailure(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/compute/clusters/example"
	failed := waitReply{http.StatusOK, `{"id":"example","state":"failed"}`}
	active := waitReply{http.StatusOK, `{"id":"example","state":"active"}`}

	t.Run("recovers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, requests := waiterClient(t, path, []waitReply{failed, active})
			cluster, err := client.WaitForCluster(t.Context(), "us-texas-1", "demo", "example", time.Second)
			if err != nil || cluster.State == nil || *cluster.State != k0rdent.ClusterStateActive || *requests != 2 {
				t.Fatalf("wait returned state %v after %d requests, %v", cluster.State, *requests, err)
			}
		})
	})

	t.Run("recovers after a transient read error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			badGateway := waitReply{http.StatusBadGateway, `{"message":"gateway unavailable"}`}
			replies := []waitReply{failed, badGateway, badGateway, badGateway, active}
			client, requests := waiterClient(t, path, replies)
			got, err := client.WaitForCluster(t.Context(), "us-texas-1", "demo", "example", time.Second)
			if err != nil || got.State == nil || *got.State != k0rdent.ClusterStateActive || *requests != len(replies) {
				t.Fatalf("wait returned state %v after %d requests, %v", got.State, *requests, err)
			}
		})
	})

	t.Run("fails after a continuous two minutes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			updating := waitReply{http.StatusOK, `{"id":"example","state":"updating"}`}
			client, requests := waiterClient(t, path, []waitReply{failed, updating, failed, failed, failed})
			started := time.Now()
			cluster, err := client.WaitForCluster(t.Context(), "us-texas-1", "demo", "example", time.Minute)
			if err == nil || !strings.Contains(err.Error(), "failed") || *requests != 5 ||
				time.Since(started) != 4*time.Minute || cluster.State == nil || *cluster.State != k0rdent.ClusterStateFailed {
				t.Fatalf("wait returned state %v after %d requests and %v, %v", cluster.State, *requests, time.Since(started), err)
			}
		})
	})
}

func TestClusterWaitStopsAtFinalFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/compute/clusters/example"
		cancelled := waitReply{http.StatusOK, `{"id":"example","state":"failed","stateReason":"CANCELLED"}`}
		active := waitReply{http.StatusOK, `{"id":"example","state":"active"}`}
		client, requests := waiterClient(t, path, []waitReply{cancelled, active})
		got, err := client.WaitForCluster(t.Context(), "us-texas-1", "demo", "example", time.Second)
		if err == nil || *requests != 1 || got.StateReason == nil || *got.StateReason != k0rdent.StateReasonCANCELLED {
			t.Fatalf("wait returned state %v after %d requests, %v", got.State, *requests, err)
		}
	})
}

func TestClusterWaitAgesFailureByServerDate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const skew = 3 * time.Hour
		started := time.Now()
		completed := started.Add(-skew - 90*time.Second)
		body := fmt.Sprintf(`{"id":"example","state":"failed","operation":{"status":"failed","completedAt":%q}}`, completed.Format(time.RFC3339))
		requests := 0
		client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(*http.Request) (*http.Response, error) {
			requests++
			answer := sdkJSONReply(http.StatusOK, body)
			answer.Header.Set("Date", time.Now().Add(-skew).UTC().Format(http.TimeFormat))
			return answer, nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		got, err := client.WaitForCluster(ctx, "us-texas-1", "demo", "example", 30*time.Second)
		if err == nil || errors.Is(err, context.DeadlineExceeded) || requests != 2 || time.Since(started) != 30*time.Second ||
			got.State == nil || *got.State != k0rdent.ClusterStateFailed {
			t.Fatalf("wait returned state %v after %d requests and %v, %v", got.State, requests, time.Since(started), err)
		}
	})
}

func TestClusterDeletionWaitRetriesTransientReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/compute/clusters/example"
		badGateway := waitReply{http.StatusBadGateway, `{"message":"gateway unavailable"}`}
		replies := []waitReply{
			{http.StatusOK, `{"id":"example","state":"deleting"}`},
			badGateway, badGateway, badGateway,
			{http.StatusNotFound, `{"error":{"code":404,"message":"gone"}}`},
		}
		client, requests := waiterClient(t, path, replies)
		err := client.WaitForClusterDeletion(t.Context(), "us-texas-1", "demo", "example", time.Second)
		if err != nil || *requests != len(replies) {
			t.Fatalf("delete wait returned %v after %d requests", err, *requests)
		}
	})
}

func TestClusterWaitFailsOnMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/compute/clusters/example"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusNotFound, `{"error":{"code":404,"message":"cluster is gone"}}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, err := client.WaitForCluster(ctx, "us-texas-1", "demo", "example", time.Second)
		if *requests != 1 || !errors.Is(err, k0rdent.ErrNotFound) ||
			errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "404") {
			t.Fatalf("wait returned %v after %d requests, want immediate HTTP 404", err, *requests)
		}
	})
}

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

func TestNetworkWaitFailsOnMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusNotFound, `{"error":{"code":404,"message":"fabric is gone"}}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, err := client.WaitForNetwork(ctx, "us-texas-1", "demo", "fabric", time.Second)
		if *requests != 1 || !errors.Is(err, k0rdent.ErrNotFound) ||
			errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "404") {
			t.Fatalf("wait returned %v after %d requests, want immediate HTTP 404", err, *requests)
		}
	})
}

func TestSubnetWaitFailsAfterSeen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric/subnets/tenant"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusOK, `{"id":"tenant","state":"creating"}`},
			{http.StatusNotFound, `{"error":{"code":404,"message":"tenant is gone"}}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		subnet, err := client.WaitForSubnet(ctx, "us-texas-1", "demo", "fabric", "tenant", time.Second)
		if *requests != 2 || subnet.Id == nil || *subnet.Id != "tenant" || !errors.Is(err, k0rdent.ErrNotFound) ||
			errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "404") {
			t.Fatalf("wait returned %+v after %d requests, %v", subnet, *requests, err)
		}
	})
}

func TestSubnetWaitGraceEndsOnRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric/subnets/tenant"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusNotFound, `{"error":{"code":404,"message":"not visible yet"}}`},
			{http.StatusOK, `{"id":"tenant"}`},
			{http.StatusNotFound, `{"error":{"code":404,"message":"tenant disappeared"}}`},
			{http.StatusOK, `{"id":"tenant","state":"active"}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3500*time.Millisecond)
		defer cancel()
		subnet, err := client.WaitForSubnet(ctx, "us-texas-1", "demo", "fabric", "tenant", time.Second)
		if *requests != 3 || subnet.Id == nil || *subnet.Id != "tenant" || !errors.Is(err, k0rdent.ErrNotFound) ||
			errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "404: tenant disappeared") {
			t.Fatalf("wait returned %+v after %d requests, %v, want immediate failure after the resource disappeared", subnet, *requests, err)
		}
	})
}

func TestSubnetWaitReportsMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric/subnets/tenant"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusNotFound, `{"error":{"code":404,"message":"not visible yet"}}`},
			{http.StatusNotFound, `{"error":{"code":404,"message":"still not visible"}}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		_, err := client.WaitForSubnet(ctx, "us-texas-1", "demo", "fabric", "tenant", time.Second)
		if *requests != 2 || !errors.Is(err, context.DeadlineExceeded) ||
			!errors.Is(err, k0rdent.ErrNotFound) || !strings.Contains(err.Error(), "404: still not visible") {
			t.Fatalf("wait returned %v after %d requests, want deadline and the last HTTP 404", err, *requests)
		}
	})
}

func TestSubnetWaitReportsOnlyLatestFailure(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric/subnets/tenant"
	missing := waitReply{http.StatusNotFound, `{"error":{"code":404,"message":"not visible yet"}}`}
	badGateway := waitReply{http.StatusBadGateway, `{"message":"gateway unavailable"}`}
	// The 502 consumes the SDK's two read retries before the waiter sees it.
	for _, tc := range []struct {
		name        string
		replies     []waitReply
		want, stale string
	}{
		{"502 then 404", []waitReply{badGateway, badGateway, badGateway, missing}, "not visible yet", "502"},
		{"404 then 502", []waitReply{missing, badGateway, badGateway, badGateway}, "502", "not visible yet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, requests := waiterClient(t, path, tc.replies)
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				_, err := client.WaitForSubnet(ctx, "us-texas-1", "demo", "fabric", "tenant", time.Second)
				if *requests != len(tc.replies) || !errors.Is(err, context.DeadlineExceeded) ||
					!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.stale) {
					t.Fatalf("wait returned %v after %d requests, want deadline with %q as the only cause", err, *requests, tc.want)
				}
			})
		})
	}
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

func TestInstanceGroupDeletionToleratesFailedReads(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/compute/instance-groups/temporary"
	gone := waitReply{http.StatusNotFound, `{"error":{"code":404,"message":"gone"}}`}
	for _, tc := range []struct {
		name      string
		responses []waitReply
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
			name: "failure before deletion is visible",
			responses: []waitReply{
				{http.StatusOK, `{"state":"failed"}`},
				{http.StatusOK, `{"state":"deleting"}`},
				gone,
			},
		},
		{
			name: "failure after deletion starts",
			responses: []waitReply{
				{http.StatusOK, `{"state":"creating"}`},
				{http.StatusOK, `{"state":"failed"}`},
				{http.StatusOK, `{"state":"deleting"}`},
				{http.StatusOK, `{"state":"failed","stateReason":"CANCELLED"}`},
				gone,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, requests := waiterClient(t, path, tc.responses)
				err := client.WaitForInstanceGroupDeletion(t.Context(), "us-texas-1", "demo", "temporary", time.Second)
				if *requests != len(tc.responses) || err != nil {
					t.Fatalf("delete wait returned %v after %d requests", err, *requests)
				}
			})
		})
	}
}

func TestInstanceGroupDeletionBoundsPersistentFailure(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/compute/instance-groups/temporary"
	for _, tc := range []struct {
		name      string
		first     waitReply
		wantTime  time.Duration
		wantPolls int
	}{
		{"creating first", waitReply{http.StatusOK, `{"state":"creating"}`}, 3 * time.Minute, 4},
		{"cancelled first", waitReply{http.StatusOK, `{"state":"failed","stateReason":"CANCELLED"}`}, 2 * time.Minute, 3},
		{"failed first", waitReply{http.StatusOK, `{"state":"failed"}`}, 2 * time.Minute, 3},
		{"deleting first", waitReply{http.StatusOK, `{"state":"deleting"}`}, 3 * time.Minute, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failed := waitReply{http.StatusOK, `{"state":"failed"}`}
				client, requests := waiterClient(t, path, []waitReply{tc.first, failed, failed, failed, failed})
				ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute+30*time.Second)
				defer cancel()
				started := time.Now()
				err := client.WaitForInstanceGroupDeletion(ctx, "us-texas-1", "demo", "temporary", time.Minute)
				if err == nil || !strings.Contains(err.Error(), "instance group teardown failed") ||
					*requests != tc.wantPolls || time.Since(started) != tc.wantTime {
					t.Fatalf("delete wait returned %v after %d requests and %v", err, *requests, time.Since(started))
				}
			})
		})
	}
}

func TestInstanceGroupDeletionStopsAtActiveOrUpdating(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/compute/instance-groups/temporary"
	for _, state := range []string{"active", "updating"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pending := waitReply{http.StatusOK, `{"state":"` + state + `"}`}
				client, requests := waiterClient(t, path, []waitReply{pending, pending})
				ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
				defer cancel()
				err := client.WaitForInstanceGroupDeletion(ctx, "us-texas-1", "demo", "temporary", time.Second)
				if err == nil || !strings.Contains(err.Error(), `resource entered "`+state+`"`) || *requests != 1 {
					t.Fatalf("delete wait returned %v after %d requests", err, *requests)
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

func TestFileStoreConsumerWaitStopsAtRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
		revoking := waitReply{http.StatusOK, `{"state":"active","consumerStatus":[{"ref":"workers","state":"deleting"}]}`}
		client, requests := waiterClient(t, path, []waitReply{revoking, revoking})
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		grant, err := client.WaitForFileStoreConsumer(ctx, "us-texas-1", "demo", "export", "workers", time.Second)
		if err == nil || !strings.Contains(err.Error(), `resource entered "deleting"`) || *requests != 1 ||
			grant.Ref == nil || *grant.Ref != "workers" || grant.State == nil || *grant.State != k0rdent.FileStoreConsumerStatusStateDeleting {
			t.Fatalf("grant wait returned %+v after %d requests, %v", grant, *requests, err)
		}
	})
}

func TestFileStoreConsumerWaitStopsWhenAnObservedGrantDisappears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const path = "/v1/regions/us-texas-1/projects/demo/storage/file-stores/export"
		client, requests := waiterClient(t, path, []waitReply{
			{http.StatusOK, `{"state":"active","consumerStatus":[{"ref":"workers","state":"creating"}]}`},
			{http.StatusOK, `{"state":"active","consumerStatus":[]}`},
		})
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		grant, err := client.WaitForFileStoreConsumer(ctx, "us-texas-1", "demo", "export", "workers", time.Second)
		if err == nil || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "consumer disappeared") ||
			*requests != 2 || grant.State != nil || grant.Ref != nil {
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

func TestNetworkDeletionWaitBoundsProvisionalStates(t *testing.T) {
	const path = "/v1/regions/us-texas-1/projects/demo/networking/networks/fabric"
	reply := func(state string) waitReply {
		return waitReply{http.StatusOK, fmt.Sprintf(`{"id":"fabric","type":"evpn","evpn":{"type":"l2vpn"},"state":%q}`, state)}
	}
	deleting := reply("deleting")
	gone := waitReply{http.StatusNotFound, `{"error":{"code":404,"message":"gone"}}`}

	for _, state := range []string{"active", "failed", "creating", "updating"} {
		t.Run(state+" progresses to deleting", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, requests := waiterClient(t, path, []waitReply{reply(state), deleting, gone})
				err := client.WaitForNetworkDeletion(t.Context(), "us-texas-1", "demo", "fabric", time.Second)
				if err != nil || *requests != 3 {
					t.Fatalf("delete wait returned %v after %d requests", err, *requests)
				}
			})
		})
		t.Run(state+" persists for two minutes", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, requests := waiterClient(t, path, []waitReply{reply(state), reply(state), reply(state)})
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute+30*time.Second)
				defer cancel()
				started := time.Now()
				err := client.WaitForNetworkDeletion(ctx, "us-texas-1", "demo", "fabric", time.Minute)
				if err == nil || !strings.Contains(err.Error(), "network remained "+state+" after delete") ||
					*requests != 3 || time.Since(started) != 2*time.Minute {
					t.Fatalf("delete wait returned %v after %d requests and %v", err, *requests, time.Since(started))
				}
			})
		})
	}

	t.Run("switching provisional states keeps the original deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, requests := waiterClient(t, path, []waitReply{reply("active"), reply("updating"), reply("failed")})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute+30*time.Second)
			defer cancel()
			started := time.Now()
			err := client.WaitForNetworkDeletion(ctx, "us-texas-1", "demo", "fabric", time.Minute)
			if err == nil || !strings.Contains(err.Error(), "network remained failed after delete") ||
				*requests != 3 || time.Since(started) != 2*time.Minute {
				t.Fatalf("delete wait returned %v after %d requests and %v", err, *requests, time.Since(started))
			}
		})
	})

	t.Run("transient reads leave the provisional deadline in place", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			badGateway := waitReply{http.StatusBadGateway, `{"message":"gateway unavailable"}`}
			replies := []waitReply{
				reply("active"),
				badGateway, badGateway, badGateway,
				badGateway, badGateway, badGateway,
				reply("updating"),
			}
			client, requests := waiterClient(t, path, replies)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			err := client.WaitForNetworkDeletion(ctx, "us-texas-1", "demo", "fabric", time.Minute)
			// The second 502 happens after the window expires. The next valid
			// state is still needed before the waiter can report a failure.
			if err == nil || !strings.Contains(err.Error(), "network remained updating after delete") || *requests != len(replies) {
				t.Fatalf("delete wait returned %v after %d requests", err, *requests)
			}
		})
	})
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
