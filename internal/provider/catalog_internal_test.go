package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
)

func catalogMeta(t *testing.T) *Meta {
	t.Helper()
	api, err := fake.New(fake.Options{})
	if err != nil {
		t.Fatal(err)
	}
	id, secret := api.ServiceAccount()
	client, err := k0rdent.New(api.Endpoint(), k0rdent.WithTransport(api), k0rdent.WithCredential(k0rdent.NewServiceAccountCredential(id, secret, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return &Meta{Client: client, Endpoint: api.Endpoint(), Region: "us-texas-1", Project: "demo"}
}

const trainingV2 = "22222222-2222-2222-2222-222222222222"

func TestCatalogSettingsFollowTheSnapshot(t *testing.T) {
	meta := catalogMeta(t)
	for _, tc := range []struct {
		name, id, pin, topology, cni, profile string
	}{
		{"current", "gpu-training", "", "standalone", "calico", "fabric-v3"},
		{"pinned", "gpu-training", trainingV2, "standalone", "calico", "fabric-v2"},
		{"hosted", "cpu-general", "", "hcp", "calico", ""},
		{"bare metal", "gpu-chain", "dddddddd-0000-4000-8000-000000000004", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ds datasource.DataSource = &clusterTypeDataSource{dataSourceBase: dataSourceBase{meta: meta}}
			config := map[string]tftypes.Value{"id": str(tc.id)}
			if tc.pin != "" {
				ds = &clusterTypeVersionDataSource{dataSourceBase: dataSourceBase{meta: meta}}
				config = map[string]tftypes.Value{"cluster_type": str(tc.id), "version_id": str(tc.pin)}
			}
			resp := readTestDataSource(t, ds, config)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics.Errors())
			}
			checkSnapshotSettings(t, resp.State, map[string]string{
				"control_plane_type":       tc.topology,
				"k0s_network_provider":     tc.cni,
				"network_operator_profile": tc.profile,
			})
		})
	}
}

func checkSnapshotSettings(t *testing.T, state tfsdk.State, settings map[string]string) {
	t.Helper()
	for name, want := range settings {
		var got types.String
		if diags := state.GetAttribute(t.Context(), path.Root(name), &got); diags.HasError() {
			t.Fatal(diags.Errors())
		}
		if got.IsNull() != (want == "") || got.ValueString() != want {
			t.Errorf("%s = %s, want %q (empty means null)", name, got, want)
		}
	}
}

func TestCatalogVersionSelection(t *testing.T) {
	ds := &clusterTypeVersionsDataSource{dataSourceBase: dataSourceBase{meta: catalogMeta(t)}}
	for _, tc := range []struct {
		name    string
		number  int64
		pattern string
		count   int
	}{
		{"exact", 2, "^GPU training", 1},
		{"name excludes version", 2, "v3$", 0},
		{"deprecated", 1, "", 0},
		{"missing", 9, "", 0},
		{"unfiltered number", 0, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := readTrainingVersions(t, ds, tc.number, tc.pattern)
			if len(got.Versions) != tc.count {
				t.Fatalf("got %d versions, want %d", len(got.Versions), tc.count)
			}
			if tc.count == 1 {
				v := got.Versions[0]
				if v.VersionID.ValueString() != trainingV2 || v.SelfLink.ValueString() != testHeadRef+"/versions/"+trainingV2 {
					t.Errorf("wrong pin: %+v", v)
				}
			}
		})
	}
}

func readTrainingVersions(t *testing.T, ds datasource.DataSource, number int64, pattern string) clusterTypeVersionsModel {
	t.Helper()
	config := map[string]tftypes.Value{"cluster_type": str("gpu-training"), "status": str("available")}
	if number != 0 {
		config["version"] = tftypes.NewValue(tftypes.Number, number)
	}
	if pattern != "" {
		config["display_name_regex"] = str(pattern)
	}
	resp := readTestDataSource(t, ds, config)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	var got clusterTypeVersionsModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	return got
}

func TestPinnedCatalogIncludesEveryWorker(t *testing.T) {
	resp := readTestDataSource(t, &clusterTypeVersionDataSource{dataSourceBase: dataSourceBase{meta: catalogMeta(t)}}, map[string]tftypes.Value{
		"cluster_type": str("gpu-poolgrow"), "version_id": str("eeeeeeee-0000-4000-8000-000000000002"),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics.Errors())
	}
	var got clusterTypeVersionModel
	if diags := resp.State.Get(t.Context(), &got); diags.HasError() {
		t.Fatal(diags.Errors())
	}
	if len(got.NodePools) != 3 {
		t.Fatalf("wanted a control plane and two workers, got %+v", got.NodePools)
	}
	for i, want := range []struct {
		id       string
		def, max int64
	}{{"system", 1, 1}, {"workers", 2, 8}} {
		p := got.NodePools[i+1]
		if p.ID.ValueString() != want.id || p.Role.ValueString() != "worker" ||
			p.MachineType.ValueString() != "/v1/regions/us-texas-1/compute/machine-types/fake-"+want.id ||
			p.NodeCountMin.ValueInt64() != 1 || p.NodeCountDefault.ValueInt64() != want.def || p.NodeCountMax.ValueInt64() != want.max {
			t.Errorf("unexpected definition for %s: %+v", want.id, p)
		}
	}
}

func TestPoolBoundsRejectCountAboveMaximum(t *testing.T) {
	maxCount := int32(8)
	version := versionBounds{pools: map[string]k0rdent.ClusterTypeNodePool{
		"workers": {NodeCountMax: &maxCount},
	}}
	bounds := poolBounds{versionBounds: version}
	var diags diag.Diagnostics
	bounds.check(map[string]int64{"workers": int64(maxCount)}, nameNodeCount, "", &diags)
	if diags.HasError() {
		t.Fatalf("count at maximum: %v", diags.Errors())
	}
	bounds.check(map[string]int64{"workers": int64(maxCount) + 1}, nameNodeCount, "", &diags)
	if !diags.HasError() {
		t.Fatal("count above maximum passed catalog validation")
	}
}
