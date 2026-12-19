package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

// What the cluster data source reports for health, the upgrade target and a
// hosted control plane, including what it leaves null when the reply omits it.
func TestClusterDataReadsHealthAndTargetOrLeavesThemNull(t *testing.T) {
	const base = `"id":"c","uid":"00000000-0000-4000-8000-000000000001","selfLink":"/c","nodePools":[]`
	for _, tt := range []struct {
		name, body                 string
		state, reason, target, cpv types.String
	}{
		{"nothing reported", `{` + base + `}`, types.StringNull(), types.StringNull(), types.StringNull(), types.StringNull()},
		{"a health state and reason", `{` + base + `,"health":{"state":"degraded","reason":"NodesNotReady"}}`,
			types.StringValue("degraded"), types.StringValue("NodesNotReady"), types.StringNull(), types.StringNull()},
		{"a health reason without a state", `{` + base + `,"health":{"reason":"Stale"}}`,
			types.StringNull(), types.StringValue("Stale"), types.StringNull(), types.StringNull()},
		{"an upgrade target and a hosted control plane", `{` + base +
			`,"targetClusterTypeVersionId":"00000000-0000-4000-8000-0000000000aa","controlPlane":{"hosted":{"version":"v1.31.2"}}}`,
			types.StringNull(), types.StringNull(), types.StringValue("00000000-0000-4000-8000-0000000000aa"), types.StringValue("v1.31.2")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := filledCluster(t, tt.body)
			for _, c := range []struct {
				field     string
				got, want types.String
			}{
				{"health_state", data.HealthState, tt.state},
				{"health_reason", data.HealthReason, tt.reason},
				{"upgrade_target_version_id", data.UpgradeTargetVersionID, tt.target},
				{"control_plane_version", data.ControlPlaneVersion, tt.cpv},
			} {
				if !c.got.Equal(c.want) {
					t.Errorf("%s = %s, want %s", c.field, c.got, c.want)
				}
			}
		})
	}
}
