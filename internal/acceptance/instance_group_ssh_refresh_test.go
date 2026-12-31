package acceptance

import (
	"encoding/json"
	"testing"
)

func TestAccInstanceGroup_SSHAccessFirstRefresh(t *testing.T) {
	fakeOnly(t, "it checks the first refresh against the local fake")
	t.Parallel()
	c := newCLIRun(t)
	c.write(sshAccessConfig("acc-ssh-first-refresh", sshZoe+sshAdam))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")

	out, code := c.runCode("plan", "-refresh-only", "-detailed-exitcode", "-out=refresh.tfplan")
	raw := c.must("show", "-json", "refresh.tfplan")
	var plan struct {
		ResourceDrift []json.RawMessage `json:"resource_drift"`
	}
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		t.Fatal(err)
	}
	t.Logf("first refresh-only plan exited %d with %d resource drift entries", code, len(plan.ResourceDrift))
	if code != 0 || len(plan.ResourceDrift) != 0 {
		t.Fatalf("first refresh-only plan exited %d with drift %s:\n%s", code, plan.ResourceDrift, out)
	}
}
