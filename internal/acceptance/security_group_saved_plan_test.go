package acceptance

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccSecurityGroup_UpdatingNeedsFreshDestroyPlan(t *testing.T) {
	fakeOnly(t, "it returns a conflict while one group is updating")
	t.Parallel()
	const id = "acc-group-destroy-replan"
	address := securityGroupType + ".test"
	path := securityGroupPath(map[string]string{"region": accRegion, "project": accProject, "id": id})
	c := newCLIRun(t)
	var updating atomic.Bool
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodDelete || req.URL.Path != path || !updating.Load() {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		if _, err := io.WriteString(w, `{"error":{"code":409,"status":"CONFLICT","message":"security group is updating","details":[{"reason":"CONFLICT_IN_USE"}]}}`); err != nil {
			t.Error(err)
		}
		return true
	})
	c.destroyOnCleanup()
	c.write(dynamicIngressConfig(id, "tcp", "443") + `
resource "terraform_data" "after_group" {
  input = ` + address + `.id
}
`)
	c.must("apply", "-auto-approve")
	c.must("plan", "-destroy", "-out=first.tfplan")
	updating.Store(true)
	refusal, code := c.runCode("apply", "first.tfplan")
	updating.Store(false)
	if code != 1 || !strings.Contains(refusal, "CONFLICT_IN_USE") {
		t.Fatalf("saved destroy apply exited %d, want a conflict:\n%s", code, refusal)
	}
	if got := strings.Fields(c.must("state", "list")); len(got) != 1 || got[0] != address {
		t.Fatalf("state after the refusal = %v, want only %s", got, address)
	}
	stale, code := c.runCode("apply", "first.tfplan")
	if code != 1 || !strings.Contains(stale, "Saved plan is stale") {
		t.Fatalf("reapplying the saved destroy plan exited %d, want a stale plan error:\n%s", code, stale)
	}
	c.must("plan", "-destroy", "-out=retry.tfplan")
	c.must("apply", "retry.tfplan")
	requireNoManagedState(t, c)
	if status, _, err := readFake(path); status != http.StatusNotFound || err != nil {
		t.Errorf("security group reads HTTP %d after destroy, want 404: %v", status, err)
	}
	mustSay(t, "security group conflict", refusal, "If a change is in progress, wait for it to finish.",
		"If you applied a saved plan, make a new plan first. Then run the command again.")
}
