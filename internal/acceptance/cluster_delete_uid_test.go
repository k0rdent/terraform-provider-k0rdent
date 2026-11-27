package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccDestroyRequiresTheRecordedUID(t *testing.T) {
	t.Parallel()
	const name = "acc-destroy-requires-uid"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	var hideUID atomic.Bool
	t.Cleanup(func() { hideUID.Store(false) })
	proxyCluster(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
			if hideUID.Load() {
				delete(row, "uid")
			}
			return http.StatusOK
		})
	})
	c.write(createOutcomeConfig(name, name, keepCreate))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create failed:\n%s", out)
	}
	uid := assertCreateOutcome(t, c, name, "active", false)
	if out, ok := c.run("plan", "-destroy", "-out=destroy.tfplan"); !ok {
		t.Fatalf("destroy plan failed:\n%s", out)
	}
	hideUID.Store(true)
	unchanged := clusterWrites(t, clusterAPIPath(name))
	out, code := c.runCode("apply", "destroy.tfplan")
	if code != 1 {
		t.Fatalf("destroy with an omitted UID exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "destroy without a confirmed UID", out, "read returned no UID", "Plan again")
	unchanged("destroy without a confirmed UID")
	assertCreateOutcome(t, c, name, "active", false)
	if got := c.cliInstance(clusterType + ".test"); got.Attributes.UID != uid {
		t.Fatalf("destroy changed the recorded UID to %s, want %s", got.Attributes.UID, uid)
	}

	hideUID.Store(false)
	if out, ok := c.run("apply", "destroy.tfplan"); !ok {
		t.Fatalf("destroy after the UID returned failed:\n%s", out)
	}
	if err := checkGoneAt(clusterAPIPath(name))(nil); err != nil {
		t.Fatal(err)
	}
	if out, code := c.runCode("plan", "-destroy"); code != 0 || !strings.Contains(out, "No changes") {
		t.Fatalf("plan after destroy exited %d:\n%s", code, out)
	}
}
