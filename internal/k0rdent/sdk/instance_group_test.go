package sdk_test

import (
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk"
)

func TestScaleInstanceGroupSendsOnlyTheChosenDirection(t *testing.T) {
	for _, test := range []struct {
		name  string
		input sdk.InstanceGroupScaleRequest
		body  string
		state string
	}{
		{
			name:  "grow",
			input: sdk.NewInstanceGroupScaleUp(sdk.InstanceGroupPoolTarget{NodePool: "worker", Size: int64(math.MaxInt32)}),
			body:  `{"nodePools":[{"nodePool":"worker","size":2147483647}]}`,
			state: "updating",
		},
		{
			name:  "correct idle pool",
			input: sdk.NewInstanceGroupScaleUp(sdk.InstanceGroupPoolTarget{NodePool: "idle"}),
			body:  `{"nodePools":[{"nodePool":"idle","size":0}]}`,
			state: "active",
		},
		{
			name:  "remove instances",
			input: sdk.NewInstanceGroupScaleDown("inst-first", "inst-second"),
			body:  `{"instancesToDelete":["inst-first","inst-second"]}`,
			state: "updating",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				const path = "/v1/regions/us-texas-1/projects/demo/compute/instance-groups/example/scale"
				if req.Method != http.MethodPost || req.URL.Path != path {
					t.Fatalf("request = %s %s, want POST %s", req.Method, req.URL.Path, path)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil || string(body) != test.body {
					t.Fatalf("request body = %s, error = %v, want %s", body, err, test.body)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"example","state":"` + test.state + `"}`)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			group, err := client.ScaleInstanceGroup(t.Context(), "us-texas-1", "demo", "example", test.input)
			if err != nil || group.Id != "example" || group.State == nil || string(*group.State) != test.state {
				t.Fatalf("group = %+v, error = %v", group, err)
			}
		})
	}
}

func TestScaleInstanceGroupRequiresATargetBeforeSending(t *testing.T) {
	transport := transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("scale request with no targets reached the transport")
		return nil, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []sdk.InstanceGroupScaleRequest{
		{},
		sdk.NewInstanceGroupScaleUp(),
		sdk.NewInstanceGroupScaleDown(),
	} {
		group, err := client.ScaleInstanceGroup(t.Context(), "us-texas-1", "demo", "example", input)
		var apiErr *k0rdent.APIError
		if group.Id != "" || !errors.As(err, &apiErr) || apiErr.Operation != "scaleInstanceGroup" {
			t.Fatalf("group = %+v, error = %v, want a scaleInstanceGroup API error", group, err)
		}
	}
}

func TestInstanceGroupWritesPreserveOptionalFields(t *testing.T) {
	const groups = "/v1/regions/us-texas-1/projects/demo/compute/instance-groups"
	const clusterType = "/v1/regions/us-texas-1/compute/cluster-types/bare-metal"
	for _, test := range []struct {
		name, method, path, body string
		status                   int
		call                     func(*testing.T, *sdk.Client) (sdk.InstanceGroup, error)
	}{
		{
			name: "create", method: http.MethodPost, path: groups, status: http.StatusCreated,
			body: `{"clusterType":"` + clusterType + `","description":"Batch processing","nodePools":[{"nodePool":"worker"},{"nodePool":"idle","size":0}]}`,
			call: func(t *testing.T, client *sdk.Client) (sdk.InstanceGroup, error) {
				body := sdk.NewInstanceGroupCreateRequest(clusterType)
				body.Description = new("Batch processing")
				body.NodePools = []sdk.InstanceGroupNodePoolCreateRequest{
					{NodePool: "worker"}, {NodePool: "idle", Size: new(int64(0))},
				}
				return client.CreateInstanceGroup(t.Context(), "us-texas-1", "demo", body)
			},
		},
		{
			name: "clear description", method: http.MethodPatch, path: groups + "/example", status: http.StatusOK,
			body: `{"description":""}`,
			call: func(t *testing.T, client *sdk.Client) (sdk.InstanceGroup, error) {
				return client.UpdateInstanceGroup(t.Context(), "us-texas-1", "demo", "example", sdk.InstanceGroupUpdateRequest{
					Description: new(""),
				})
			},
		},
		{
			name: "detach security groups", method: http.MethodPatch, path: groups + "/example", status: http.StatusAccepted,
			body: `{"securityGroups":[]}`,
			call: func(t *testing.T, client *sdk.Client) (sdk.InstanceGroup, error) {
				return client.UpdateInstanceGroup(t.Context(), "us-texas-1", "demo", "example", sdk.InstanceGroupUpdateRequest{
					SecurityGroups: new([]string{}),
				})
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != test.method || req.URL.Path != test.path {
					t.Fatalf("request = %s %s, want %s %s", req.Method, req.URL.Path, test.method, test.path)
				}
				body, err := io.ReadAll(req.Body)
				if err != nil || string(body) != test.body {
					t.Fatalf("request body = %s, error = %v, want %s", body, err, test.body)
				}
				return &http.Response{
					StatusCode: test.status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"id":"example"}`)),
				}, nil
			})
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			group, err := test.call(t, client)
			if err != nil || group.Id != "example" {
				t.Fatalf("group = %+v, error = %v", group, err)
			}
		})
	}
}

func TestInstanceGroupReadAndListPreservePoolObservations(t *testing.T) {
	const groupJSON = `{"id":"example","nodePools":[
		{"nodePool":"worker","desiredCount":4294967298,"readyCount":4294967297,"notReadyCount":0,"hostsFired":4294967298,
		 "instanceRefs":[{"id":"inst-example","serverSlug":"server-a"}],"instances":{"instances":[],"nextPageToken":"resume"}},
		{"nodePool":"idle","desiredCount":0,"instanceRefs":[]},
		{"nodePool":"pending","desiredCount":1}]}`
	transport := transportFunc(func(req *http.Request) (*http.Response, error) {
		payload := groupJSON
		if strings.HasSuffix(req.URL.Path, "/instance-groups") {
			payload = `{"instanceGroups":[` + groupJSON + `],"totalCount":4294967299,"offset":0,"limit":1}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(payload)),
		}, nil
	})
	client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	group, err := client.GetInstanceGroup(t.Context(), "us-texas-1", "demo", "example", nil)
	if err != nil {
		t.Fatal(err)
	}
	checkInstanceGroupObservations(t, group)
	page, err := client.ListInstanceGroups(t.Context(), "us-texas-1", "demo", nil)
	if err != nil || len(page.InstanceGroups) != 1 || page.TotalCount == nil || *page.TotalCount != 4294967299 {
		t.Fatalf("page = %+v, error = %v", page, err)
	}
	checkInstanceGroupObservations(t, page.InstanceGroups[0])
}

func TestInstanceGroupListChecksLegacyAndIncompleteCollections(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		params     *k0rdent.ListInstanceGroupsParams
		wantError  bool
		zeroTotal  bool
	}{
		{name: "legacy empty cursor", body: `{}`, params: &k0rdent.ListInstanceGroupsParams{PageToken: new("last")}},
		{name: "legacy empty cursor with zero total", body: `{"totalCount":0}`, params: &k0rdent.ListInstanceGroupsParams{PageSize: new(2)}, zeroTotal: true},
		{name: "explicit empty offset", body: `{"instanceGroups":[],"offset":0,"totalCount":0}`, params: &k0rdent.ListInstanceGroupsParams{Offset: new(int32(0))}},
		{name: "missing continuation", body: `{"nextPageToken":"more","totalCount":0}`, wantError: true},
		{name: "missing nonempty collection", body: `{"totalCount":1}`, wantError: true},
		{name: "missing offset collection", body: `{"offset":0,"totalCount":0}`, wantError: true},
		{name: "zero total on offset request", body: `{"totalCount":0}`, params: &k0rdent.ListInstanceGroupsParams{Offset: new(int32(0))}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const requestID = "group-catalog"
			transport := transportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("X-Example-Editor") != "sent" {
					t.Error("the list request lost its editor")
				}
				reply := sdkJSONReply(http.StatusOK, tc.body)
				reply.Header.Set("X-Request-Id", requestID)
				return reply, nil
			})
			wire, err := k0rdent.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			client, err := sdk.New("https://example.test", k0rdent.WithTransport(transport))
			if err != nil {
				t.Fatal(err)
			}
			editor := func(_ context.Context, req *http.Request) error {
				req.Header.Set("X-Example-Editor", "sent")
				return nil
			}
			for _, list := range []func(context.Context, string, string, *k0rdent.ListInstanceGroupsParams, ...k0rdent.RequestEditorFn) (instancegroup.Page, error){
				(instancegroup.Client{Wire: wire.ClientInterface}).ListInstanceGroups,
				client.ListInstanceGroups,
			} {
				page, err := list(t.Context(), "us-texas-1", "demo", tc.params, editor)
				if !tc.wantError {
					if err != nil || len(page.InstanceGroups) != 0 {
						t.Fatalf("empty page = %+v, error = %v", page, err)
					}
					if tc.zeroTotal && (page.TotalCount == nil || *page.TotalCount != 0) {
						t.Fatalf("legacy page lost its zero total: %+v", page)
					}
					continue
				}
				failure, ok := errors.AsType[*k0rdent.APIError](err)
				if !ok || failure.Operation != "listInstanceGroups" || failure.RequestID != requestID ||
					failure.Message != "response is missing required array instanceGroups" || page.NextPageToken != nil {
					t.Fatalf("incomplete page = %+v, error = %v", page, err)
				}
			}
		})
	}
}

func checkInstanceGroupObservations(t *testing.T, group sdk.InstanceGroup) {
	t.Helper()
	if group.Id != "example" || len(group.NodePools) != 3 {
		t.Fatalf("group = %+v", group)
	}
	worker, idle, pending := group.NodePools[0], group.NodePools[1], group.NodePools[2]
	if worker.DesiredCount != 4294967298 || worker.ReadyCount == nil || *worker.ReadyCount != 4294967297 ||
		worker.NotReadyCount == nil || *worker.NotReadyCount != 0 || worker.HostsFired == nil || *worker.HostsFired != 4294967298 {
		t.Fatalf("worker counts = %+v", worker)
	}
	if len(worker.InstanceRefs) != 1 || worker.InstanceRefs[0].ID != "inst-example" || worker.InstanceRefs[0].ServerSlug != "server-a" {
		t.Fatalf("worker references = %+v", worker.InstanceRefs)
	}
	if worker.Instances == nil || worker.Instances.Instances == nil || len(worker.Instances.Instances) != 0 ||
		worker.Instances.NextPageToken == nil || *worker.Instances.NextPageToken != "resume" {
		t.Fatalf("worker details = %+v", worker.Instances)
	}
	if idle.DesiredCount != 0 || idle.ReadyCount != nil || idle.NotReadyCount != nil || idle.HostsFired != nil ||
		idle.InstanceRefs == nil || len(idle.InstanceRefs) != 0 || idle.Instances != nil || pending.InstanceRefs != nil {
		t.Fatalf("idle and pending pools = %+v, %+v", idle, pending)
	}
	if held, ok := worker.HeldCount(); !ok || held != 4294967297 {
		t.Fatalf("worker held count = %d, observed = %t", held, ok)
	}
	if _, ok := idle.HeldCount(); ok {
		t.Fatal("an omitted count was interpreted as observed")
	}
	worker.ReadyCount, worker.NotReadyCount = new(int64(math.MaxInt64)), new(int64(1))
	if _, ok := worker.HeldCount(); ok {
		t.Fatal("an unrepresentable sum was interpreted as observed")
	}
	if sizes := group.DesiredPoolSizes(); !maps.Equal(sizes, map[string]int64{"worker": 4294967298, "idle": 0, "pending": 1}) {
		t.Fatalf("desired pool sizes = %v", sizes)
	}
}

func TestInstanceGroupHeldCountRejectsInvalidTotals(t *testing.T) {
	for _, test := range []struct {
		name           string
		ready, unready int64
		want           int64
		valid          bool
	}{
		{"largest valid total", math.MaxInt64 - 1, 1, math.MaxInt64, true},
		{"overflow", math.MaxInt64, 1, 0, false},
		{"negative count", 3, -1, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := sdk.InstanceGroupNodePool{ReadyCount: &test.ready, NotReadyCount: &test.unready}
			if got, ok := pool.HeldCount(); ok != test.valid || got != test.want {
				t.Fatalf("held count = %d, %v, want %d, %v", got, ok, test.want, test.valid)
			}
		})
	}
}
