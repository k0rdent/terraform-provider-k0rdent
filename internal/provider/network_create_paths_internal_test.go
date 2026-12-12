package provider

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A network sets exactly one fabric block. Validation names every block that
// is set when there are several, in fabric order, and waits for one that is
// not known yet unless two are already set.
func TestNetworkValidationCountsTheFabricBlocks(t *testing.T) {
	const (
		none = "A network needs a fabric: Set exactly one of `evpn`, `infiniband` or `nvlink`. " +
			"The one you set decides the network's `type`, which is why there is no `type` to write."
		several = "A network has one fabric, not several: `%s` are all set. A network is one of " +
			"the three, and the platform has no request body that carries two."
	)
	r := &networkResource{}
	set := func(block string) tftypes.Value { return nestedValue(t, r, block, nil) }
	unknown := func(block string) tftypes.Value {
		return tftypes.NewValue(set(block).Type(), tftypes.UnknownValue)
	}

	tests := []struct {
		name   string
		blocks map[string]tftypes.Value
		want   []string
	}{
		{"one block", map[string]tftypes.Value{"infiniband": set("infiniband")}, nil},
		{"no block", nil, []string{none}},
		{"two blocks", map[string]tftypes.Value{"nvlink": set("nvlink"), "evpn": set("evpn")},
			[]string{fmt.Sprintf(several, "evpn` and `nvlink")}},
		{"three blocks", map[string]tftypes.Value{"nvlink": set("nvlink"), "infiniband": set("infiniband"), "evpn": set("evpn")},
			[]string{fmt.Sprintf(several, "evpn`, `infiniband` and `nvlink")}},
		{"a block not known yet", map[string]tftypes.Value{"evpn": unknown("evpn")}, nil},
		{"one block and one not known yet", map[string]tftypes.Value{"evpn": unknown("evpn"), "nvlink": set("nvlink")}, nil},
		{"two blocks and one not known yet",
			map[string]tftypes.Value{"evpn": unknown("evpn"), "infiniband": set("infiniband"), "nvlink": set("nvlink")},
			[]string{fmt.Sprintf(several, "infiniband` and `nvlink")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, s := testValue(t, r, tt.blocks)
			var resp resource.ValidateConfigResponse
			r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Raw: raw, Schema: s.Schema}}, &resp)
			var got []string
			for _, d := range resp.Diagnostics {
				got = append(got, d.Summary()+": "+d.Detail())
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("validation said %q, want %q", got, tt.want)
			}
		})
	}
}
