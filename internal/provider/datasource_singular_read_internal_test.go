package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// What the singular network and subnet data sources report for the fields their
// lists summarize too, with every field reported and with only the required ones.
func TestTheSingularNetworkAndSubnetReadTheFieldsTheirListsSummarize(t *testing.T) {
	null := types.StringNull()
	for _, tt := range []struct {
		name string
		ds   func(*Meta) datasource.DataSource
		set  map[string]tftypes.Value
		body map[string]any
		team string
		want map[string]types.String
	}{
		{"a network with every field", func(m *Meta) datasource.DataSource { return &networkDataSource{dataSourceBase{meta: m}} },
			map[string]tftypes.Value{"id": str("net-1")},
			map[string]any{"id": "net-1", "type": "evpn", "evpn": map[string]any{"serviceType": "l2"}, "tags": map[string]string{"team": "a"},
				"displayName": "Front", "description": "Front door", "state": "active", "stateMessage": "ready", "vpc": "vpc-1",
				"clusterId": "c1", "selfLink": "/networks/net-1"}, "a",
			map[string]types.String{"id": types.StringValue("net-1"), "type": types.StringValue("evpn"), "display_name": types.StringValue("Front"),
				"description": types.StringValue("Front door"), "state": types.StringValue("active"), "state_message": types.StringValue("ready"),
				"vpc": types.StringValue("vpc-1"), "cluster_id": types.StringValue("c1"), "self_link": types.StringValue("/networks/net-1")}},
		{"a network with only the required fields", func(m *Meta) datasource.DataSource { return &networkDataSource{dataSourceBase{meta: m}} },
			map[string]tftypes.Value{"id": str("net-1")},
			map[string]any{"id": "net-1", "type": "evpn", "evpn": map[string]any{"serviceType": "l2"}, "state": ""}, "",
			map[string]types.String{"id": types.StringValue("net-1"), "type": types.StringValue("evpn"), "display_name": null, "description": null,
				"state": null, "state_message": null, "vpc": null, "cluster_id": null, "self_link": null}},
		{"a subnet whose reply omits its id keeps the configured one", func(m *Meta) datasource.DataSource { return &subnetDataSource{dataSourceBase{meta: m}} },
			map[string]tftypes.Value{"id": str("sub-1"), "network": str("net-1")},
			map[string]any{"cidr": "10.0.0.0/24", "gateway": "10.0.0.254", "prefixLength": 24, "addressPool": "pool-1",
				"displayName": "Front", "description": "Front door", "clusterId": "c1", "selfLink": "/subnets/sub-1", "state": "active",
				"stateMessage": "ready", "tags": map[string]string{"team": "a"}, "excludeRanges": []string{}}, "a",
			map[string]types.String{"id": types.StringValue("sub-1"), "cidr": types.StringValue("10.0.0.0/24"), "gateway": types.StringValue("10.0.0.254"),
				"address_pool": types.StringValue("pool-1"), "display_name": types.StringValue("Front"), "description": types.StringValue("Front door"),
				"cluster_id": types.StringValue("c1"), "self_link": types.StringValue("/subnets/sub-1"), "state": types.StringValue("active"),
				"state_message": types.StringValue("ready")}},
		{"a subnet with only the required fields", func(m *Meta) datasource.DataSource { return &subnetDataSource{dataSourceBase{meta: m}} },
			map[string]tftypes.Value{"id": str("sub-1"), "network": str("net-1")},
			map[string]any{"prefixLength": 24, "tags": map[string]string{}, "excludeRanges": []string{}}, "",
			map[string]types.String{"id": types.StringValue("sub-1"), "cidr": null, "gateway": null, "address_pool": null, "display_name": null,
				"description": null, "cluster_id": null, "self_link": null, "state": null, "state_message": null}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeTestJSON(t, w, http.StatusOK, tt.body)
			}))
			t.Cleanup(server.Close)
			resp := readTestDataSource(t, tt.ds(testClusterMeta(t, server.URL, time.Minute)), tt.set)
			if resp.Diagnostics.HasError() {
				t.Fatalf("read: %v", resp.Diagnostics.Errors())
			}
			wantStateStrings(t, resp.State, tt.want)
			wantTeamTag(t, resp.State, tt.team)
		})
	}
}

func wantStateStrings(t *testing.T, state tfsdk.State, want map[string]types.String) {
	t.Helper()
	for name, w := range want {
		var got types.String
		if d := state.GetAttribute(context.Background(), path.Root(name), &got); d.HasError() || !got.Equal(w) {
			t.Errorf("%s = %s (%v), want %s", name, got, d, w)
		}
	}
}

// wantTeamTag wants known tags, and the team tag when the reply carried one.
func wantTeamTag(t *testing.T, state tfsdk.State, team string) {
	t.Helper()
	var tags types.Map
	if d := state.GetAttribute(context.Background(), path.Root("tags"), &tags); d.HasError() || tags.IsUnknown() {
		t.Errorf("tags = %s (%v)", tags, d)
	} else if team != "" && !tags.Elements()["team"].Equal(types.StringValue(team)) {
		t.Errorf("tags = %s, want team = %s", tags, team)
	}
}
