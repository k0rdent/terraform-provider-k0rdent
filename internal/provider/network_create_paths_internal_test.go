package provider

import (
	"context"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// A network sets exactly one fabric block. Validation names every block that
// is set when there are several, in fabric order, and waits for one that is
// not known yet unless two are already set.
func TestNetworkValidationCountsTheFabricBlocks(t *testing.T) {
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
		{"no block", nil, []string{"A network needs a fabric"}},
		{"two blocks", map[string]tftypes.Value{"nvlink": set("nvlink"), "evpn": set("evpn")},
			[]string{"evpn", "nvlink"}},
		{"three blocks", map[string]tftypes.Value{"nvlink": set("nvlink"), "infiniband": set("infiniband"), "evpn": set("evpn")},
			[]string{"evpn", "infiniband", "nvlink"}},
		{"a block not known yet", map[string]tftypes.Value{"evpn": unknown("evpn")}, nil},
		{"one block and one not known yet", map[string]tftypes.Value{"evpn": unknown("evpn"), "nvlink": set("nvlink")}, nil},
		{"two blocks and one not known yet",
			map[string]tftypes.Value{"evpn": unknown("evpn"), "infiniband": set("infiniband"), "nvlink": set("nvlink")},
			[]string{"infiniband", "nvlink"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, s := testValue(t, r, tt.blocks)
			var resp resource.ValidateConfigResponse
			r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Raw: raw, Schema: s.Schema}}, &resp)
			var got []string
			for _, d := range resp.Diagnostics {
				if attr, ok := d.(diag.DiagnosticWithPath); ok {
					got = append(got, attr.Path().String())
				} else {
					got = append(got, d.Summary())
				}
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("validation said %q, want %q", got, tt.want)
			}
		})
	}
}
