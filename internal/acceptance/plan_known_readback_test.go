package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccPlanKnown_CreateRecordsPlatformValuesForUnknownSettings(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it rewrites the fake's readback")
	const network, subnet, ib = "acc-known-readback-net", "acc-known-readback-subnet", "acc-known-readback-ib"
	tr := newLifecycleTrace(t, "known-readback")
	c := tr.c
	config := subnetConfig(network, subnet) + fmt.Sprintf(`
resource %q "ib" {
  id = %q
  infiniband = { partition = "training" }
}

output "settings" {
  value = {
    dhcp         = %s.evpn.dhcp_enabled
    display_name = %s.display_name
    description  = %s.description
    index0       = %[1]s.ib.infiniband.index0
    ip_over_ib   = %[1]s.ib.infiniband.ip_over_ib
  }
}
`, networkType, ib, networkAddr, subnetAddr, subnetAddr)
	c.write(config)
	c.destroyOnCleanup()

	path := projectAPIPath("/networking/networks/")
	tr.setEdit(func(resp *http.Response) error {
		switch resp.Request.URL.Path {
		case path + network:
			return editClusterRead(resp, path+network, func(row map[string]any) int {
				row["dhcpEnabled"] = true
				return http.StatusOK
			})
		case path + network + "/subnets/" + subnet:
			return editClusterRead(resp, path+network+"/subnets/"+subnet, func(row map[string]any) int {
				row["displayName"] = "platform name"
				row["description"] = "platform description"
				return http.StatusOK
			})
		case path + ib:
			return editClusterRead(resp, path+ib, func(row map[string]any) int {
				fabric, ok := row["infiniband"].(map[string]any)
				if !ok {
					t.Error("the readback has no InfiniBand settings")
					return http.StatusOK
				}
				fabric["index0"], fabric["ipOverIb"] = true, true
				return http.StatusOK
			})
		}
		return nil
	})
	c.must("plan", "-out=known.tfplan")
	c.must("apply", "known.tfplan")
	check := func(want map[string]any) {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal([]byte(c.must("output", "-json", "settings")), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("settings = %v, want %v", got, want)
		}
	}
	reported := map[string]any{"dhcp": true, "display_name": "platform name", "description": "platform description", "index0": true, "ip_over_ib": true}
	check(reported)
	c.must("apply", "-refresh-only", "-auto-approve")
	check(reported)

	addresses := []string{networkAddr, subnetAddr, networkType + ".ib"}
	uids := make(map[string]string, len(addresses))
	for _, address := range addresses {
		uids[address] = c.heldUID(address)
		kind, name, _ := strings.Cut(address, ".")
		block := fmt.Sprintf("resource %q %q {", kind, name)
		config = strings.Replace(config, block, block+"\n  "+adoptLine(uids[address]), 1)
	}
	c.must(append([]string{"state", "rm"}, addresses...)...)
	c.write(config)
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	check(reported)
	for _, address := range addresses {
		if got := c.heldUID(address); got != uids[address] {
			t.Errorf("%s holds UID %s after adoption, want %s", address, got, uids[address])
		}
	}
}

func TestAccPlanKnown_ConfiguringPlatformValueKeepsUID(t *testing.T) {
	fakeOnly(t, "it rewrites the fake's readback")
	t.Parallel()
	for _, tc := range []struct {
		field, apiField, anchor, setting string
		reported                         any
	}{
		{"dhcp_enabled", "dhcpEnabled", "    mtu          = 9000\n", "    dhcp_enabled = true\n", true},
		{"display_name", "displayName", "  prefix_length    = 24\n", "  display_name = \"platform name\"\n", "platform name"},
		{"description", "description", "  prefix_length    = 24\n", "  description = \"platform description\"\n", "platform description"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			id := "acc-known-" + strings.ReplaceAll(tc.field, "_", "-")
			c := newCLIRun(t)
			address := networkAddr
			object := projectAPIPath("/networking/networks/" + id)
			config := evpnConfig(id, "acceptance")
			if tc.field != "dhcp_enabled" {
				address = subnetAddr
				object += "/subnets/" + id
				config = subnetConfig(id, id) + fmt.Sprintf(`
resource "terraform_data" "dependent" {
  lifecycle {
    replace_triggered_by = [%s.%s]
  }
}
`, address, tc.field)
			}
			var denyRead atomic.Bool
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, object, func(row map[string]any) int {
					row[tc.apiField] = tc.reported
					return http.StatusOK
				})
			}, func(w http.ResponseWriter, req *http.Request) bool {
				if denyRead.Load() && req.Method == http.MethodGet && req.URL.Path == object {
					http.Error(w, "read forbidden", http.StatusForbidden)
					return true
				}
				return false
			})
			c.destroyOnCleanup()
			c.write(config)
			c.must("apply", "-auto-approve")
			uid := c.holds(address, object)

			config = strings.Replace(config, tc.anchor, tc.setting+tc.anchor, 1)
			c.write(config)
			if address == subnetAddr {
				denyRead.Store(true)
				defer denyRead.Store(false)
				c.must("plan", "-refresh=false", "-detailed-exitcode", "-out=matching.tfplan")
				c.must("apply", "matching.tfplan")
				denyRead.Store(false)
				if got := c.holds(address, object); got != uid {
					t.Fatalf("setting %s changed UID from %s to %s", tc.field, uid, got)
				}
				return
			}
			denyRead.Store(true)
			defer denyRead.Store(false)
			c.must("plan", "-refresh=false", "-out=matching.tfplan")
			change := networkResumePlan(t, c, "matching.tfplan")[address]
			if !slices.Equal(change.Actions, []string{"no-op"}) {
				t.Errorf("setting %s planned %v, want no change", tc.field, change.Actions)
			}
			c.must("apply", "matching.tfplan")
			denyRead.Store(false)
			if got := c.holds(address, object); got != uid {
				t.Fatalf("setting %s changed UID from %s to %s", tc.field, uid, got)
			}
			c.must("plan", "-refresh=false", "-detailed-exitcode")
		})
	}
}
