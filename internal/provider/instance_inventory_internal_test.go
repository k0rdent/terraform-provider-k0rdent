package provider

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestInstanceHardwareInventoryWithoutListener(t *testing.T) {
	const uid = "11111111-0000-4000-8000-000000000001"
	const id = "inst-0000000000000000000000000000000b"
	full := map[string]any{"id": id, "clusterUuid": uid, "inventory": json.RawMessage(`{
		"ram":{"totalGiB":4294967297},"internalStorage":{"nvmeDeviceSizeGiB":4294967299},
		"gpu":{"model":"GPU"},"pciDevicesLayout":[]}`)}
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if strings.HasSuffix(req.URL.Path, "/"+id) {
			writeTestJSON(t, w, http.StatusOK, full)
		} else {
			if req.URL.Query().Get("clusterUuid") != uid {
				t.Error("list did not use the cluster UID")
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{"instances": []any{
				map[string]any{"id": "a", "clusterUuid": uid, "inventory": map[string]any{}},
				full, map[string]any{"id": "z", "clusterUuid": uid},
				map[string]any{"id": "old", "clusterUuid": "11111111-0000-4000-8000-000000000002"},
			}})
		}
		return w.Result(), nil
	})
	client, err := k0rdent.New("https://api.example.test", k0rdent.WithTransport(wire))
	if err != nil {
		t.Fatal(err)
	}
	meta := &Meta{Client: client, Region: "test", Project: "test"}
	one := readTestDataSource(t, &instanceDataSource{dataSourceBase: dataSourceBase{meta: meta}}, map[string]tftypes.Value{"id": str(id)})
	many := readTestDataSource(t, &instancesDataSource{dataSourceBase: dataSourceBase{meta: meta}}, map[string]tftypes.Value{"cluster_uid": str(uid)})
	if one.Diagnostics.HasError() || many.Diagnostics.HasError() {
		t.Fatalf("read inventory: singular %v, list %v", one.Diagnostics, many.Diagnostics)
	}
	empty, listed, omitted := readListedInventories(t, many.State)
	var single types.Object
	var instances types.List
	if d := one.State.GetAttribute(t.Context(), path.Root("inventory"), &single); d.HasError() {
		t.Fatal(d.Errors())
	}
	if d := many.State.GetAttribute(t.Context(), path.Root("instances"), &instances); d.HasError() {
		t.Fatal(d.Errors())
	}
	if len(instances.Elements()) != 3 || listed.IsNull() || !listed.Equal(single) || empty.IsNull() || !omitted.IsNull() {
		t.Fatalf("expected matching inventory, an empty snapshot and an omitted snapshot, got %s", instances)
	}
	assertInstanceInventoryFields(t, single, empty)
}

func readListedInventories(t *testing.T, state tfsdk.State) (empty, listed, omitted types.Object) {
	t.Helper()
	for _, d := range []struct {
		where path.Path
		out   *types.Object
	}{
		{path.Root("instances").AtListIndex(0).AtName("inventory"), &empty},
		{path.Root("instances").AtListIndex(1).AtName("inventory"), &listed},
		{path.Root("instances").AtListIndex(2).AtName("inventory"), &omitted},
	} {
		if diags := state.GetAttribute(t.Context(), d.where, d.out); diags.HasError() {
			t.Fatal(diags.Errors())
		}
	}
	return empty, listed, omitted
}

func assertInstanceInventoryFields(t *testing.T, single, empty types.Object) {
	t.Helper()
	fields := single.Attributes()
	ram := requireFixtureType[types.Object](t, fields["ram"]).Attributes()
	disk := requireFixtureType[types.Object](t, fields["internal_storage"]).Attributes()
	gpu := requireFixtureType[types.Object](t, fields["gpu"]).Attributes()
	pci := requireFixtureType[types.List](t, fields["pci_devices_layout"])
	if !ram["total_gib"].Equal(types.Int64Value(4294967297)) || !disk["nvme_device_size_gib"].Equal(types.Int64Value(4294967299)) ||
		!gpu["count"].IsNull() || pci.IsNull() || len(pci.Elements()) != 0 || !empty.Attributes()["gpu"].IsNull() {
		t.Fatalf("unexpected inventory: %s", single)
	}
}
