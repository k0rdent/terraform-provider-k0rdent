//go:build unix

package acceptance

import (
	"encoding/json"
	"testing"
)

func TestAccUpgrade_RollbackRowLosesItsUID(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it checks the requests made with a v0.1.0 state fixture")
	const name, display = "rollback-token-uid", "Rollback fixture"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	t.Cleanup(func() { removeFromFake(t, name) })
	c.write(importedFailed(name, display, tokenLine(earlierToken)))
	c.must("apply", "-auto-approve")
	uid := c.holds(clusterAddr, path)

	// v0.1.0 doesn't carry the new token fields. It normally has the UID in
	// private data, but a stopped change can lose that too.
	forgetToken(t, c)
	editStateRow(t, c, clusterAddr, func(row map[string]json.RawMessage) {
		for _, attr := range []string{"adopt_uid", "adopt_only", "api_endpoint", "cluster_ca_certificate", "create_token",
			"doubtful_create", "on_create_timeout", "owned_create_token_digest", "takeover_shrink"} {
			delete(row, attr)
		}
	})
	c.write(importedFailed(name, display, ""))
	plan := c.must("plan", "-destroy")
	mustSay(t, "destroy plan with the private UID", plan, clusterAddr+" will be destroyed")
	mustNotSay(t, "destroy plan with the private UID", plan, "Could not recover a row from v0.1.0")
	editStateInstance(t, c, clusterAddr, func(instance map[string]json.RawMessage) { delete(instance, "private") })

	writes := clusterWrites(t, path, 0)
	c.step("plan without a UID", 0, clusterAddr+" will be destroyed", "plan", "-destroy")
	c.step("refused delete", 1, "its create token isn't one that v0.1.0 writes", "destroy", "-auto-approve")
	writes("the refused destroy")
	mustSay(t, "row after refusal", c.must("state", "list"), clusterAddr)
	mustSay(t, "refused delete", c.must("state", "show", clusterAddr), name)
	c.must("state", "rm", clusterAddr)
	c.must("import", clusterAddr, name)
	if got := c.holds(clusterAddr, path); got != uid {
		t.Fatalf("import recovered UID %s, want %s", got, uid)
	}
	c.deletesOnce(path)
	t.Log("UID present: destroy plan succeeds. UID lost: plan succeeds, destroy exits 1, sends no writes and keeps the row. Remove, import and destroy succeeds.")
}
