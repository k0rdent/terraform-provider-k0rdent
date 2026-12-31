package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func TestKeptFailedClusterRefusalNamesSecurityGroups(t *testing.T) {
	groups := func(id string) types.List {
		return types.ListValueMust(types.StringType, []attr.Value{types.StringValue(id)})
	}
	u := &clusterUpdate{
		plan:  clusterModel{OnFailed: types.StringValue(failedKept), SecurityGroups: groups("new")},
		state: clusterModel{State: types.StringValue(failedState), SecurityGroups: groups("old")},
	}
	u.plan.NodePool = types.MapNull(clusterNodePoolObjectType())
	u.state.NodePool = u.plan.NodePool
	failed := k0rdent.ClusterStateFailed
	var live cluster.Observation
	live.State, live.SecurityGroups = &failed, []string{"old"}
	got := u.allowUpdateWrite(t.Context(), live)
	if got == nil || !strings.Contains(got.Error(), "take the change to `security_groups` out of the configuration") {
		t.Fatalf("security groups refusal = %v", got)
	}
}
