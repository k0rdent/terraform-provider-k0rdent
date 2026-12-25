package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func TestKeepSpelling(t *testing.T) {
	s := types.StringValue
	ports, prefix := securitygroup.NormalizePortRange, securitygroup.NormalizePrefix
	tests := []struct {
		normalize  func(string) string
		prior, got types.String
		want       types.String
	}{
		{ports, s("80-80"), s("80"), s("80-80")},
		{ports, s("80"), s("80"), s("80")},
		{ports, s("80-81"), s("80-81"), s("80-81")},
		{ports, s("0080-00081"), s("80-81"), s("0080-00081")},
		{ports, s("80-80"), s("443"), s("443")},
		{ports, types.StringNull(), s("80"), s("80")},
		{ports, s("-"), types.StringNull(), types.StringNull()},
		{prefix, s("2001:DB8:0::/32"), s("2001:db8::/32"), s("2001:DB8:0::/32")},
		{prefix, s("2001:DB8::/32"), s("2001:db8::/33"), s("2001:db8::/33")},
		{prefix, s("10.0.0.0/8"), s("10.0.0.0/8"), s("10.0.0.0/8")},
		{prefix, types.StringNull(), s("2001:db8::/32"), s("2001:db8::/32")},
	}
	for _, tt := range tests {
		if got := keepSpelling(tt.prior, tt.got, tt.normalize); !got.Equal(tt.want) {
			t.Errorf("keepSpelling(%s, %s) = %s, want %s", tt.prior, tt.got, got, tt.want)
		}
	}
}

// The platform adds no rules to a tenant group, and on the nico fabric
// traffic that no rule permits is denied both ways. The description once said
// the platform appended a permit-all ingress rule, which told people to end
// every group with a deny.
func TestTheDescriptionSaysUnmatchedTrafficIsDenied(t *testing.T) {
	var s resource.SchemaResponse
	(&securityGroupResource{}).Schema(context.Background(), resource.SchemaRequest{}, &s)
	desc := s.Schema.MarkdownDescription
	for _, want := range []string{"adds no rules to a group", "no rule permits is denied, in both directions"} {
		if !strings.Contains(desc, want) {
			t.Errorf("the security group description doesn't say %q: %s", want, desc)
		}
	}
	for _, old := range []string{"permit all ingress", "filters nothing"} {
		if strings.Contains(desc, old) {
			t.Errorf("the security group description still says %q: %s", old, desc)
		}
	}
}
