package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func TestNetworkStateFromKeepsAnUnreportedStateNull(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		want       types.String
	}{
		{"no state", `{"id":"net-1","type":"evpn","evpn":{"serviceType":"l2"},"tags":{}}`, types.StringNull()},
		{"an empty state", `{"id":"net-1","type":"evpn","evpn":{"serviceType":"l2"},"state":"","tags":{}}`, types.StringNull()},
		{"a reported state", `{"id":"net-1","type":"evpn","evpn":{"serviceType":"l2"},"state":"active","tags":{}}`, types.StringValue("active")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, d := networkStateFrom(context.Background(), decodeInto[network.Network](t, tt.body),
				networkModel{Tags: types.MapNull(types.StringType)}, defaultTags{})
			if d.HasError() {
				t.Fatal(d)
			}
			if !m.State.Equal(tt.want) {
				t.Errorf("state = %s, want %s", m.State, tt.want)
			}
		})
	}
}
