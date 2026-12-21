package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/spec/spectest"
)

func TestInstanceReadAndPowerAgainstTheFakeContract(t *testing.T) {
	server, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	account, secret := server.ServiceAccount()
	client, err := sdk.New(server.Endpoint(),
		k0rdent.WithTransport(spectest.CheckedTransport(t, server.Endpoint(), server.RoundTrip, nil)),
		k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(account, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const region, project, group, pool = "us-texas-1", "demo", "instance-contract", "gpu-workers"
	request := sdk.NewInstanceGroupCreateRequest("/v1/regions/" + region + "/compute/cluster-types/gpu-training")
	request.Id = new(group)
	request.NodePools = []sdk.InstanceGroupNodePoolCreateRequest{{NodePool: pool, Size: new(int64(2))}}
	if _, err := client.CreateInstanceGroup(ctx, region, project, request); err != nil {
		t.Fatal(err)
	}
	settled, err := client.WaitForInstanceGroup(ctx, region, project, group, time.Millisecond)
	if err != nil || settled.Uid == nil {
		t.Fatalf("instance group did not settle with its UID: %+v, %v", settled, err)
	}
	var poolUID *uuid.UUID
	for _, nodePool := range settled.NodePools {
		if nodePool.NodePool == pool {
			poolUID = nodePool.Id
			break
		}
	}
	if poolUID == nil {
		t.Fatalf("instance group did not publish a pool UID for %s", pool)
	}
	params := &k0rdent.ListInstancesParams{
		InstanceGroupId: new(group), InstanceGroupUuid: settled.Uid, NodePoolUuid: poolUID, PageSize: new(1),
	}
	unmatched := *params
	unmatched.NodePoolUuid = new(uuid.Nil)
	if page, err := client.ListInstances(ctx, region, project, &unmatched); err != nil ||
		page.Instances == nil || len(page.Instances) != 0 || page.NextPageToken != nil {
		t.Fatalf("unknown pool returned %+v, %v", page, err)
	}
	unmatched = *params
	unmatched.InstanceGroupUuid = new(uuid.Nil)
	if page, err := client.ListInstances(ctx, region, project, &unmatched); err != nil || len(page.Instances) != 0 {
		t.Fatalf("conflicting group ID and UID returned %+v, %v", page, err)
	}

	var ids []string
	for instance, err := range client.AllInstances(ctx, region, project, params) {
		if err != nil || instance.Id == nil || instance.InstanceGroupId == nil || *instance.InstanceGroupId != group ||
			instance.NodePoolUuid == nil || *instance.NodePoolUuid != *poolUID {
			t.Fatalf("instance list returned %+v, %v", instance, err)
		}
		ids = append(ids, *instance.Id)
	}
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("instance list returned %v, want two different hosts", ids)
	}
	checkInstancePagingModes(t, ctx, client, region, project, *params, ids)
	instance, err := client.GetInstance(ctx, region, project, ids[0], nil)
	if err != nil || instance.Id == nil || *instance.Id != ids[0] || instance.HealthState() == nil {
		t.Fatalf("instance read %s returned %+v, %v", ids[0], instance, err)
	}
	accepted, err := client.ExecuteInstancePowerAction(ctx, region, project, ids[0], "powerOn")
	if err != nil || accepted.Id == nil || *accepted.Id != ids[0] {
		t.Fatalf("instance power action returned %+v, %v", accepted, err)
	}

	refused, err := client.ExecuteInstancePowerAction(ctx, region, project, ids[0], "powerOff")
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusConflict || failure.RequestID == "" ||
		!failure.HasReason("POWER_ACTION_IN_FLIGHT") || failure.Header.Get("Retry-After") == "" {
		t.Fatalf("second instance power action returned %v", err)
	}
	assertEmptyInstanceReply(t, refused)
	checkInstanceCursorRefusal(t, ctx, client, region, project)
	checkInstanceTombstone(t, ctx, client, region, project, group, instance)
}

func checkInstancePagingModes(t *testing.T, ctx context.Context, client *sdk.Client, region, project string, params k0rdent.ListInstancesParams, want []string) {
	t.Helper()
	params.PageSize = nil
	for _, test := range []struct {
		name         string
		limit        *int32
		includeTotal *bool
	}{
		{"default cursor", nil, nil},
		{"offset with total", new(int32(1)), nil},
		{"offset without total", new(int32(1)), new(false)},
		{"only includeTotal selects offset", nil, new(false)},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := params
			query.Limit, query.IncludeTotal = test.limit, test.includeTotal
			wantsOffset := test.limit != nil || test.includeTotal != nil
			checkRequest := func(_ context.Context, req *http.Request) error {
				if q := req.URL.Query(); q.Has("offset") != wantsOffset || (wantsOffset && q.Has("pageToken")) {
					t.Errorf("unexpected paging query %v", q)
				}
				return nil
			}
			var ids []string
			for host, err := range client.AllInstances(ctx, region, project, &query, checkRequest) {
				if err != nil || host.Id == nil {
					t.Fatalf("walk returned %+v, %v", host, err)
				}
				ids = append(ids, *host.Id)
			}
			if !slices.Equal(ids, want) {
				t.Fatalf("walk returned %v, want %v", ids, want)
			}
		})
	}
}

func checkInstanceCursorRefusal(t *testing.T, ctx context.Context, client *sdk.Client, region, project string) {
	t.Helper()
	page, err := client.ListInstances(ctx, region, project, &k0rdent.ListInstancesParams{PageToken: new("unknown")})
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusUnprocessableEntity || failure.RequestID == "" ||
		!failure.HasReason("INVALID_ARGUMENT") || page.Instances != nil || page.NextPageToken != nil {
		t.Fatalf("instance list with an invalid cursor returned %+v, %v", page, err)
	}
}

func checkInstanceTombstone(t *testing.T, ctx context.Context, client *sdk.Client, region, project, group string, live sdk.Instance) {
	t.Helper()
	if err := client.DeleteInstanceGroup(ctx, region, project, group); err != nil {
		t.Fatal(err)
	}
	if err := client.WaitForInstanceGroupDeletion(ctx, region, project, group, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	missing, err := client.GetInstance(ctx, region, project, *live.Id, nil)
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.StatusCode != http.StatusGone || failure.RequestID == "" {
		t.Fatalf("default read of deleted instance returned %v", err)
	}
	assertEmptyInstanceReply(t, missing)
	deleted, err := client.GetInstance(ctx, region, project, *live.Id, &k0rdent.GetInstanceParams{ShowDeleted: new(true)})
	if err != nil || deleted.Id == nil || *deleted.Id != *live.Id || deleted.DeletedAt == nil ||
		deleted.HealthState() == nil || *deleted.HealthState() != "unknown" || deleted.Hostname != nil ||
		deleted.NetworkConfiguration == nil || len(*deleted.NetworkConfiguration) != 0 {
		t.Fatalf("explicit read of deleted instance returned %+v, %v", deleted, err)
	}
}

func TestInstanceRepliesCheckReportedIdentity(t *testing.T) {
	const route = "/v1/regions/west/projects/demo/compute/instances/"
	const instanceID = "inst-00000000000040008000000000000001"
	const otherID = "inst-00000000000040008000000000000002"
	for _, test := range []struct {
		name, operation, response string
		status                    int
	}{
		{"different instance", "getInstance", `{"id":"` + otherID + `","state":"running"}`, http.StatusOK},
		{"different region", "getInstance", `{"selfLink":"/v1/regions/east/projects/demo/compute/instances/` + instanceID + `"}`, http.StatusOK},
		{"different power receipt", "executeInstancePowerAction", `{"id":"` + instanceID + `","selfLink":"` + route + otherID + `"}`, http.StatusAccepted},
		{"different project in page", "listInstances", `{"instances":[{"id":"` + instanceID + `"},{"selfLink":"/v1/regions/west/projects/other/compute/instances/` + instanceID + `"}],"nextPageToken":"more"}`, http.StatusOK},
		{"different ID in page link", "listInstances", `{"instances":[{"id":"` + instanceID + `","selfLink":"` + route + otherID + `"}]}`, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
				calls++
				reply := sdkJSONReply(test.status, test.response)
				reply.Header.Set("X-Request-Id", "instance-reply")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			switch test.operation {
			case "getInstance":
				var got sdk.Instance
				got, err = client.GetInstance(t.Context(), "west", "demo", instanceID, nil)
				assertEmptyInstanceReply(t, got)
			case "executeInstancePowerAction":
				var got sdk.Instance
				got, err = client.ExecuteInstancePowerAction(t.Context(), "west", "demo", instanceID, "powerOn")
				assertEmptyInstanceReply(t, got)
			case "listInstances":
				var got sdk.InstancePage
				got, err = client.ListInstances(t.Context(), "west", "demo", nil)
				if got.Instances != nil || got.NextPageToken != nil {
					t.Errorf("rejected page returned rows or cursor: %+v", got)
				}
			}
			var failure *k0rdent.APIError
			if calls != 1 || !errors.As(err, &failure) || failure.Operation != test.operation ||
				failure.RequestID != "instance-reply" || failure.StatusCode != test.status ||
				!strings.Contains(failure.Message, "different instance") {
				t.Errorf("after %d requests, %s returned %v", calls, test.operation, err)
			}
		})
	}
}

func TestInstancePagePagingMetadata(t *testing.T) {
	for _, test := range []struct {
		name, body, problem string
		params              *k0rdent.ListInstancesParams
	}{
		{"mixed metadata", `{"instances":[{}],"offset":0,"nextPageToken":"more"}`, "", nil},
		{"explicit cursor", `{"instances":[{}],"totalCount":1}`, "", &k0rdent.ListInstancesParams{PageSize: new(1)}},
		{"offset", `{"instances":[{}],"nextPageToken":"more"}`, "continuation cursor", &k0rdent.ListInstancesParams{IncludeTotal: new(false)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(_ *http.Request) (*http.Response, error) {
				reply := sdkJSONReply(http.StatusOK, test.body)
				reply.Header.Set("X-Request-Id", "instance-page")
				return reply, nil
			})))
			if err != nil {
				t.Fatal(err)
			}
			page, err := client.ListInstances(t.Context(), "west", "demo", test.params)
			if test.problem == "" {
				if err != nil || len(page.Instances) != 1 {
					t.Fatalf("cursor page returned %+v, %v", page, err)
				}
				return
			}
			failure, ok := errors.AsType[*k0rdent.APIError](err)
			if !ok || failure.Operation != "listInstances" || failure.StatusCode != http.StatusOK || failure.RequestID != "instance-page" ||
				!strings.Contains(failure.Message, test.problem) || page.Instances != nil || page.NextPageToken != nil || page.Offset != nil || page.TotalCount != nil {
				t.Fatalf("malformed response returned %+v, %v", page, err)
			}
		})
	}
}

func assertEmptyInstanceReply(t *testing.T, got sdk.Instance) {
	t.Helper()
	if got.Id != nil || got.SelfLink != nil || got.State != nil || got.HealthState() != nil {
		t.Errorf("rejected reply returned an observation: %+v", got)
	}
}

func TestAllInstancesIgnoresOffsetMetadataOnCursorPages(t *testing.T) {
	var cursors []string
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transportFunc(func(req *http.Request) (*http.Response, error) {
		cursor := req.URL.Query().Get("pageToken")
		cursors = append(cursors, cursor)
		switch cursor {
		case "":
			return sdkJSONReply(http.StatusOK, `{"instances":[{"hostname":"first"}],"nextPageToken":"next","offset":30,"limit":1,"totalCount":90}`), nil
		case "next":
			return sdkJSONReply(http.StatusOK, `{"instances":[{"hostname":"last"}],"offset":0,"limit":1,"totalCount":90}`), nil
		default:
			t.Fatalf("unexpected cursor %q", cursor)
			return nil, nil
		}
	})))
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	for instance, err := range client.AllInstances(t.Context(), "west", "demo", nil) {
		if err != nil {
			t.Fatal(err)
		}
		if instance.Hostname == nil {
			t.Fatal("missing hostname")
		}
		hosts = append(hosts, *instance.Hostname)
	}
	if !slices.Equal(cursors, []string{"", "next"}) || !slices.Equal(hosts, []string{"first", "last"}) {
		t.Fatalf("cursors %v yielded %v", cursors, hosts)
	}
}
