package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestUnknownFailureAdvice(t *testing.T) {
	t.Parallel()
	list := func(ids ...string) types.List {
		values := make([]attr.Value, 0, len(ids))
		for _, id := range ids {
			values = append(values, types.StringValue(id))
		}
		return types.ListValueMust(types.StringType, values)
	}
	for name, tc := range map[string]struct {
		configured bool
		held       types.List
		body       string // empty for no advice
	}{
		"groups held":                 {false, list("a", "b"), `{"securityGroups": ["a", "b"]}`},
		"groups configured and held":  {true, list("a"), `{"securityGroups": ["a"]}`},
		"groups taken off":            {true, list(), `{"securityGroups": []}`},
		"no groups":                   {false, list(), ""},
		"no groups and none reported": {false, types.ListNull(types.StringType), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := unknownFailureAdvice(clusterTarget{region: "r", project: "p"}, "c", tc.configured, tc.held)
			if (got == "") != (tc.body == "") || !strings.Contains(got, tc.body) {
				t.Errorf("the advice is %q, want %q in it", got, tc.body)
			}
		})
	}
}

// TestUnknownFailureAdviceLeavesOutTheOwnCreate checks that advice for a
// confirmed create failure omits the security group request. Sending it could
// make the platform report the failed cluster as `active`.
func TestUnknownFailureAdviceLeavesOutTheOwnCreate(t *testing.T) {
	t.Parallel()
	groups := types.ListValueMust(types.StringType, []attr.Value{types.StringValue("a")})
	for execution, advised := range map[string]bool{"own-create": false, "another-operation": true} {
		u := &clusterUpdate{
			h:        heldCluster{target: clusterTarget{region: "r", project: "p"}, id: "c", uid: "u"},
			record:   createRecord{UID: "u", Execution: "own-create"},
			observed: clusterModel{SecurityGroups: groups},
			confirmation: clusterNow{found: true, uid: "u", state: k0rdent.ClusterStateFailed, execution: execution,
				status: k0rdent.OperationStatusFailed, completed: time.Unix(1, 0)},
		}
		if got := u.unknownFailureAdvice(); (got != "") != advised {
			t.Errorf("a cluster that failed in %s gets %q", execution, got)
		}
	}
}
