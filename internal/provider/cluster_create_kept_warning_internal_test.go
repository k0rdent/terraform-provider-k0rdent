package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// A kept cluster's reserve reads that fail and leave fields unset warn,
// naming those fields and quoting what the reads said. The VPC lookup fails
// with an error and the version lookup with a warning. Reads that leave
// nothing unset, or report nothing, add no warning.
func TestAKeptClusterWarnsForTheFieldsItsReserveReadsLeftUnset(t *testing.T) {
	t.Parallel()
	vpcFailed := diag.Diagnostics{diag.NewErrorDiagnostic("Could not list the VPCs", "listVPCs: context deadline exceeded")}
	versionFailed := diag.Diagnostics{diag.NewWarningDiagnostic("Could not read the cluster's Kubernetes version", "the lookup failed")}
	for _, tc := range []struct {
		name  string
		model clusterModel
		ds    diag.Diagnostics
		want  string
	}{
		{"vpc lookup failed", clusterModel{KubernetesVersion: types.StringValue("v1.35.1+k0s.0"), VPC: types.StringNull()}, vpcFailed, "state leaves `vpc` unset"},
		{"version lookup failed", clusterModel{KubernetesVersion: types.StringNull(), VPC: types.StringValue("vpc-c1")}, versionFailed, "state leaves `kubernetes_version` unset"},
		{"both unset", clusterModel{KubernetesVersion: types.StringNull(), VPC: types.StringNull()}, vpcFailed, "`kubernetes_version` and `vpc`"},
		{"nothing unset", clusterModel{KubernetesVersion: types.StringValue("v1"), VPC: types.StringValue("vpc-c1")}, vpcFailed, ""},
		{"nothing reported", clusterModel{KubernetesVersion: types.StringNull(), VPC: types.StringNull()}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var diags diag.Diagnostics
			warnKeptReadsFailed(tc.model, tc.ds, &diags)
			text := diagText(diags)
			if diags.HasError() || tc.want == "" && len(diags) != 0 || tc.want != "" && (!strings.Contains(text, tc.want) || !strings.Contains(text, tc.ds[0].Summary())) {
				t.Errorf("want a warning saying %q, got:\n%s", tc.want, text)
			}
		})
	}
}
