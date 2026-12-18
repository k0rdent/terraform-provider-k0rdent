package instancegroup_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

type groupHTTPDoer func(*http.Request) (*http.Response, error)

func (f groupHTTPDoer) Do(req *http.Request) (*http.Response, error) { return f(req) }

func TestInstanceGroupWriteReceipts(t *testing.T) {
	t.Parallel()

	const wideGroup = `{"id":"group","nodePools":[{"nodePool":"worker","desiredCount":1,` +
		`"instances":{"instances":[{"id":"host","inventory":{"cpu":{"cores":4294967297}}}]}}]}`
	const groupPath = "/v1/regions/region/projects/project/compute/instance-groups"

	for _, tc := range []struct {
		operation, method, path, body string
		status                        int
	}{
		{"createInstanceGroup", http.MethodPost, groupPath, wideGroup, http.StatusCreated},
		{"updateInstanceGroup", http.MethodPatch, groupPath + "/group", wideGroup, http.StatusOK},
		{"updateInstanceGroup", http.MethodPatch, groupPath + "/group", wideGroup, http.StatusAccepted},
		{"scaleInstanceGroup", http.MethodPost, groupPath + "/group/scale", wideGroup, http.StatusOK},
		{"scaleInstanceGroup", http.MethodPost, groupPath + "/group/scale", "null", http.StatusOK},
		{"scaleInstanceGroup", http.MethodPost, groupPath + "/group/scale", "{", http.StatusServiceUnavailable},
	} {
		t.Run(tc.operation+"/"+http.StatusText(tc.status), func(t *testing.T) {
			t.Parallel()
			calls := 0
			wire, err := k0rdent.NewClient("https://api.example.test", k0rdent.WithHTTPClient(groupHTTPDoer(
				func(req *http.Request) (*http.Response, error) {
					calls++
					if req.Method != tc.method || req.URL.Path != tc.path {
						t.Errorf("request = %s %s, want %s %s", req.Method, req.URL.Path, tc.method, tc.path)
					}
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"group-write"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})))
			if err != nil {
				t.Fatal(err)
			}
			client := instancegroup.Client{Wire: wire, Policy: behavior.DefaultRetryPolicy()}
			receipt, err := groupWriteReceipt(t.Context(), client, tc.operation)
			if calls != 1 || receipt.Answer.HTTP == nil || receipt.Answer.HTTP.StatusCode != tc.status {
				t.Fatalf("calls = %d, answer = %+v, error = %v", calls, receipt.Answer.HTTP, err)
			}
			if tc.body != wideGroup {
				var failure *k0rdent.APIError
				if receipt.Decoded() || !errors.As(err, &failure) ||
					failure.StatusCode != tc.status || failure.RequestID != "group-write" {
					t.Fatalf("decoded = %t, error = %v", receipt.Decoded(), err)
				}
				return
			}
			group := receipt.Value
			if err != nil || !receipt.Decoded() || group.Id != "group" || len(group.NodePools) != 1 {
				t.Fatalf("receipt = %+v, error = %v", receipt, err)
			}
			pool := group.NodePools[0]
			if pool.Instances == nil || len(pool.Instances.Instances) != 1 {
				t.Fatalf("pool instances = %+v", pool.Instances)
			}
			inventory := pool.Instances.Instances[0].Inventory
			if inventory == nil || inventory.CPU == nil || inventory.CPU.Cores == nil || *inventory.CPU.Cores != 4294967297 {
				t.Fatalf("host inventory = %+v", inventory)
			}
		})
	}
}

func groupWriteReceipt(ctx context.Context, client instancegroup.Client, operation string) (behavior.Result[instancegroup.Group], error) {
	switch operation {
	case "createInstanceGroup":
		return client.CreateInstanceGroup(ctx, "region", "project", k0rdent.InstanceGroupCreateRequest{})
	case "updateInstanceGroup":
		return client.UpdateInstanceGroup(ctx, "region", "project", "group", k0rdent.InstanceGroupUpdateRequest{})
	default:
		return client.ScaleInstanceGroup(ctx, "region", "project", "group", k0rdent.InstanceGroupScaleRequest{})
	}
}

func TestPoolSizeMismatchesRequireActiveGroupAndLiveCounts(t *testing.T) {
	t.Parallel()

	var group instancegroup.Group
	err := json.Unmarshal([]byte(`{"state":"active","nodePools":[
		{"nodePool":"z-worker","desiredCount":4294967297,"readyCount":4294967295,"notReadyCount":1},
		{"nodePool":"unreadable","desiredCount":1,"readyCount":0},
		{"nodePool":"invalid","desiredCount":2,"readyCount":-1,"notReadyCount":1},
		{"nodePool":"overflow","desiredCount":2,"readyCount":9223372036854775807,"notReadyCount":1},
		{"nodePool":"settled","desiredCount":1,"readyCount":0,"notReadyCount":1},
		{"nodePool":"a-worker","desiredCount":1,"readyCount":0,"notReadyCount":0}]}`), &group)
	if err != nil {
		t.Fatal(err)
	}
	want := []instancegroup.PoolSizeMismatch{
		{Pool: "z-worker", Desired: 4294967297, Held: 4294967296},
		{Pool: "a-worker", Desired: 1, Held: 0},
	}
	if got := group.PoolSizeMismatches(); !slices.Equal(got, want) {
		t.Fatalf("active group mismatches = %+v, want %+v", got, want)
	}

	updating := k0rdent.InstanceGroupStateUpdating
	group.State = &updating
	if got := group.PoolSizeMismatches(); len(got) != 0 {
		t.Fatalf("updating group mismatches = %+v", got)
	}
	group.State = nil
	if got := group.PoolSizeMismatches(); len(got) != 0 {
		t.Fatalf("mismatches without group state = %+v", got)
	}
}
