package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instance"
)

var oneInstance = map[string]any{
	"id": "inst-0000000000000000000000000000000b", "uid": "00000000-0000-4000-8000-00000000000b",
	"instanceGroupId": "trainers", "nodePool": "gpu", "serverSlug": "srv-b", "hostname": "srv-b",
	"state": "running", "health": map[string]any{"state": "healthy"},
	"createdAt": "2026-09-21T00:00:00Z",
	"networkConfiguration": []any{
		map[string]any{"type": "ethernet", "macAddress": "0c:42:a1:5f:9b:30", "ipAddresses": []any{"10.0.0.7"}},
		map[string]any{"type": "infiniband", "guid": "0x0002c90300a1b2c3", "ipAddresses": []any{"10.1.0.7"}},
	},
}

func TestInstancesCarryEachInterfaceIdentifier(t *testing.T) {
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"instances": []any{oneInstance, map[string]any{"id": "inst-0000000000000000000000000000000a", "state": "not_provisioned"}},
		})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &instancesDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}},
		map[string]tftypes.Value{"instance_group": str("trainers"), "node_pool": str("gpu")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	for _, want := range []string{"instanceGroupId=trainers", "nodePool=gpu", "pageSize=200"} {
		if !strings.Contains(query, want) {
			t.Errorf("the request %q does not carry %s", query, want)
		}
	}

	var got instancesModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if len(got.Instances) != 2 || got.Instances[0].ID.ValueString() != "inst-0000000000000000000000000000000a" {
		t.Fatalf("got %d instances, want two sorted by id", len(got.Instances))
	}
	b := got.Instances[1]
	if b.Health.ValueString() != "healthy" || b.InstanceGroup.ValueString() != "trainers" || len(b.NetworkInterfaces) != 2 {
		t.Fatalf("instance b read as %+v", b)
	}
	eth, ib := b.NetworkInterfaces[0], b.NetworkInterfaces[1]
	if eth.MacAddress.ValueString() != "0c:42:a1:5f:9b:30" || !eth.GUID.IsNull() || eth.IPAddresses[0].ValueString() != "10.0.0.7" {
		t.Errorf("the Ethernet interface read as %+v", eth)
	}
	if ib.GUID.ValueString() != "0x0002c90300a1b2c3" || !ib.MacAddress.IsNull() {
		t.Errorf("the InfiniBand interface read as %+v", ib)
	}
	if a := got.Instances[0]; a.NetworkInterfaces == nil || len(a.NetworkInterfaces) != 0 {
		t.Errorf("instance a interfaces read as %v, want an empty list", a.NetworkInterfaces)
	}
}

func TestTheSingularReadsFailOnA404(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusNotFound, map[string]any{
			"error": map[string]any{"code": 404, "message": "not found"},
		})
	}))
	t.Cleanup(server.Close)
	meta := testClusterMeta(t, server.URL, time.Minute)

	for name, ds := range map[string]datasource.DataSource{
		"organization": &organizationDataSource{meta: meta},
		"instance":     &instanceDataSource{dataSourceBase: dataSourceBase{meta: meta}},
	} {
		resp := readTestDataSource(t, ds, map[string]tftypes.Value{"id": str("missing")})
		if !resp.Diagnostics.HasError() {
			t.Errorf("%s: a 404 read without an error", name)
		}
	}
}

func TestTheInstanceDataSourceReadsOneHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/compute/instances/inst-0000000000000000000000000000000b") {
			t.Errorf("read %s", r.URL.Path)
		}
		writeTestJSON(t, w, http.StatusOK, oneInstance)
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &instanceDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}},
		map[string]tftypes.Value{"id": str("inst-0000000000000000000000000000000b")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var got instanceDataSourceModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if got.ID.ValueString() != "inst-0000000000000000000000000000000b" || got.Region.IsNull() || len(got.NetworkInterfaces) != 2 ||
		got.NetworkInterfaces[0].MacAddress.ValueString() != "0c:42:a1:5f:9b:30" {
		t.Errorf("read as %+v", got)
	}
}

func TestInstancesKeepClusterUIDAcrossPages(t *testing.T) {
	const (
		owner    = "11111111-0000-4000-8000-000000000001"
		previous = "11111111-0000-4000-8000-000000000002"
		pool     = "22222222-0000-4000-8000-000000000001"
	)
	var cursors []string
	host := func(id, uid string) map[string]string {
		return map[string]string{"id": id, "clusterId": "training", "clusterUuid": uid, "nodePool": "gpu", "nodePoolUuid": pool, "state": "running"}
	}
	transport := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		cursors = append(cursors, q.Get("pageToken"))
		if q.Get("clusterUuid") != owner || q.Has("clusterId") || q.Get("nodePool") != "gpu" || q.Get("inStates") != "running" || q.Get("pageSize") != "200" {
			t.Errorf("unexpected query: %s", req.URL.RawQuery)
		}
		rec := httptest.NewRecorder()
		switch q.Get("pageToken") {
		case "":
			writeTestJSON(t, rec, 200, map[string]any{"instances": []any{host("b", owner), host("old", previous), oneInstance}, "nextPageToken": "next"})
		case "next":
			writeTestJSON(t, rec, 200, map[string]any{"instances": []any{host("a", owner)}})
		default:
			t.Fatalf("unexpected cursor: %s", req.URL)
		}
		return rec.Result(), nil
	})
	client, err := k0rdent.New("https://api.example.test", k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatal(err)
	}
	ds := &instancesDataSource{dataSourceBase: dataSourceBase{meta: &Meta{Client: client, Region: "test", Project: "test"}}}
	resp := readTestDataSource(t, ds, map[string]tftypes.Value{"cluster_uid": str(owner), "node_pool": str("gpu"), "state": str("running")})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	var got instancesModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	var ids []string
	if diags := got.IDs.ElementsAs(t.Context(), &ids, false); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	if !slices.Equal(cursors, []string{"", "next"}) || !slices.Equal(ids, []string{"a", "b"}) || len(got.Instances) != 2 {
		t.Fatalf("cursors %q, ids %q, want both pages and only the current cluster's hosts", cursors, ids)
	}
	for i, in := range got.Instances {
		if in.ID.ValueString() != ids[i] || in.ClusterUID.ValueString() != owner || !in.InstanceGroup.IsNull() || in.NodePool.ValueString() != "gpu" || in.NodePoolUID.ValueString() != pool {
			t.Errorf("unexpected identity: %+v", in)
		}
	}
}

func TestInstanceIdentityWhenOmitted(t *testing.T) {
	entry := instanceEntryOf(instance.FromWire(k0rdent.Instance{InstanceGroupId: new("trainers")}))
	if !entry.ClusterUID.IsNull() || !entry.NodePoolUID.IsNull() {
		t.Errorf("missing identities: %+v", entry)
	}
}

func TestInstanceOwnerValidation(t *testing.T) {
	server := protocolServer(t)
	schemas, err := server.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	name := ResourceName(instancesDataSourceSuffix)
	typ := schemas.DataSourceSchemas[name].ValueType()
	const uid = "11111111-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name    string
		attrs   map[string]string
		invalid bool
	}{
		{"cluster", map[string]string{"cluster_uid": uid, "node_pool": "gpu"}, false},
		{"group", map[string]string{"instance_group": "trainers"}, false},
		{"slug", map[string]string{"cluster_uid": "training"}, true},
		{"both", map[string]string{"cluster_uid": uid, "instance_group": "trainers"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := server.ValidateDataResourceConfig(t.Context(), &tfprotov6.ValidateDataResourceConfigRequest{
				TypeName: name, Config: nullObjectWith(t, typ, tc.attrs),
			})
			if err != nil {
				t.Fatal(err)
			}
			invalid := slices.ContainsFunc(resp.Diagnostics, func(d *tfprotov6.Diagnostic) bool { return d.Severity == tfprotov6.DiagnosticSeverityError })
			if invalid != tc.invalid {
				t.Errorf("want invalid=%t, got %s", tc.invalid, protoDiagText(resp.Diagnostics))
			}
		})
	}
}

func TestClusterInventoryMatchesTheBoundPool(t *testing.T) {
	meta := catalogMeta(t)
	result, err := meta.clusterScope().Client.CreateCluster(t.Context(), meta.Region, meta.Project, k0rdent.ClusterCreateRequest{
		Id: new("training"), ClusterType: testHeadRef + "/versions/" + trainingV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	cluster := result.Value
	var poolUID string
	for _, pool := range cluster.NodePools {
		if pool.Id == "gpu-workers" && pool.Uid != nil {
			poolUID = pool.Uid.String()
		}
	}
	if cluster.Uid == nil || poolUID == "" {
		t.Fatal("cluster or worker pool has no UID")
	}
	resp := readTestDataSource(t, &instancesDataSource{dataSourceBase: dataSourceBase{meta: meta}}, map[string]tftypes.Value{
		"cluster_uid": str(cluster.Uid.String()), "node_pool": str("gpu-workers"), "state": str("running"),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	var inventory instancesModel
	if diags := resp.State.Get(t.Context(), &inventory); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	if len(inventory.Instances) != 2 {
		t.Fatalf("got %d hosts, want both workers", len(inventory.Instances))
	}
	for _, host := range inventory.Instances {
		if host.NodePoolUID.ValueString() != poolUID || host.ClusterUID.ValueString() != cluster.Uid.String() {
			t.Errorf("unexpected worker identity: %+v", host)
		}
	}
}
