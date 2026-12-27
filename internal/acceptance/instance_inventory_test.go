package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAccInstanceDataSources_HardwareInventory(t *testing.T) {
	fakeOnly(t, "it supplies scoped instance observations")
	t.Parallel()
	c := newCLIRun(t)
	const owner = "a0000000-0000-4000-8000-000000000001"
	const other = "a0000000-0000-4000-8000-000000000002"
	path := "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instances"
	rows := []map[string]any{}
	for i, inventory := range []string{
		`{"cpu":{"cores":128,"frequencyMhz":3200,"model":"CPU","sockets":2,"vendor":"Chip"},
			"gpu":{"count":8,"family":"Accelerator","model":"GPU","vendor":"Chip","vramGiB":192},
			"ram":{"totalGiB":4294967297},
			"internalStorage":{"bootDeviceSizeGiB":4294967298,"nvmeDeviceSizeGiB":4294967299,"nvmeDevices":4},
			"nics":{"ethernet":2,"infiniband":8},
			"pciDevicesLayout":[{"slot":"0000:08:00.0","device_category":"ethernet","vendor":"Chip","numa_node":0,"is_dpu":false}]}`,
		`{}`,
		``,
		`{"gpu":{"model":"GPU"},"pciDevicesLayout":[]}`,
		`{"ram":{"totalGiB":999}}`,
	} {
		uid := fmt.Sprintf("b0000000-0000-4000-8000-%012d", i+1)
		id := "inst-" + strings.ReplaceAll(uid, "-", "")
		row := map[string]any{"id": id, "uid": uid, "selfLink": path + "/" + id, "clusterId": "shared", "clusterUuid": owner}
		if i == 4 {
			row["clusterUuid"] = other
		}
		if inventory != "" {
			row["inventory"] = json.RawMessage(inventory)
		}
		rows = append(rows, row)
	}
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == path:
			if r.URL.Query().Get("clusterUuid") != owner {
				t.Error("list omitted the cluster UID")
			}
			writeAcceptanceFixture(t, w, map[string]any{"instances": rows})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, path+"/"):
			for _, row := range rows {
				if row["selfLink"] == r.URL.Path {
					writeAcceptanceFixture(t, w, row)
					return true
				}
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			return false
		}
		return true
	})
	c.write(fmt.Sprintf(`
data %[1]q "hosts" {
  cluster_uid = %[2]q
}

data %[3]q "host" {
  for_each = toset(data.%[1]s.hosts.ids)
  id       = each.key
}

locals {
  hosts = data.%[1]s.hosts.instances
  specs = [for host in local.hosts : host.inventory]
}

output "inventory_verified" {
  value = (
    length(local.hosts) == 4 &&
    alltrue([for host in local.hosts : host.inventory == data.%[3]s.host[host.id].inventory]) &&
    local.specs[0].cpu.cores == 128 &&
    local.specs[0].cpu.frequency_mhz == 3200 &&
    local.specs[0].cpu.model == "CPU" &&
    local.specs[0].cpu.sockets == 2 &&
    local.specs[0].cpu.vendor == "Chip" &&
    local.specs[0].gpu.count == 8 &&
    local.specs[0].gpu.family == "Accelerator" &&
    local.specs[0].gpu.model == "GPU" &&
    local.specs[0].gpu.vendor == "Chip" &&
    local.specs[0].gpu.vram_gib == 192 &&
    local.specs[0].ram.total_gib == 4294967297 &&
    local.specs[0].internal_storage.boot_device_size_gib == 4294967298 &&
    local.specs[0].internal_storage.nvme_device_size_gib == 4294967299 &&
    local.specs[0].internal_storage.nvme_devices == 4 &&
    local.specs[0].nics.ethernet == 2 &&
    local.specs[0].nics.infiniband == 8 &&
    local.specs[0].pci_devices_layout[0].slot == "0000:08:00.0" &&
    local.specs[0].pci_devices_layout[0].is_dpu == false &&
    local.specs[1] != null &&
    local.specs[1].gpu == null &&
    local.specs[1].pci_devices_layout == null &&
    local.specs[2] == null &&
    local.specs[3].gpu.model == "GPU" &&
    local.specs[3].gpu.count == null &&
    local.specs[3].gpu.vram_gib == null &&
    length(local.specs[3].pci_devices_layout) == 0
  )
}
`, instancesType, owner, instanceType))
	c.must("apply", "-auto-approve")
	if checked := strings.TrimSpace(c.must("output", "-json", "inventory_verified")); checked != "true" {
		t.Fatalf("hardware inventory checks returned %s", checked)
	}
}

func writeAcceptanceFixture(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// HTTP handlers run outside the test goroutine.
		t.Errorf("could not send the fixture: %v", err)
	}
}
