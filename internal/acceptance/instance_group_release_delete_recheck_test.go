package acceptance

import (
	"fmt"
	"net/http"
	"path"
	"slices"
	"sync/atomic"
	"testing"
)

func TestAccInstanceGroup_ReplacementRechecksHostAtDelete(t *testing.T) {
	t.Parallel()
	for _, atDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("busy at delete %t", atDelete), func(t *testing.T) {
			t.Parallel()
			testReplacementReleaseRace(t, atDelete, false)
		})
	}
}

func TestAccInstanceGroup_ReplacementRechecksHostAfterLostDeleteAnswer(t *testing.T) {
	t.Parallel()
	testReplacementReleaseRace(t, true, true)
}

func testReplacementReleaseRace(t *testing.T, atDelete, lostAnswer bool) {
	t.Helper()
	name := fmt.Sprintf("acc-ig-release-delete-recheck-%t", atDelete)
	if lostAnswer {
		name += "-lost"
	}
	taken, workers := newReleaseRun(t, name+"-taken")
	taken.deprovision(workers[1])
	c := newCLIRun(t)
	own := path.Dir(taken.path) + "/" + name
	list := path.Dir(path.Dir(taken.path)) + "/instances"
	flipOn := http.MethodGet
	var writes []string
	if atDelete {
		flipOn = http.MethodDelete
		writes = []string{http.MethodDelete + " " + own}
	}
	var applying, checked, busy atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if !applying.Load() || resp.Request.URL.Query().Get("instanceGroupId") != taken.name {
			return nil
		}
		return editClusterRead(resp, list, func(page map[string]any) int {
			checked.Store(true)
			if busy.Load() {
				markReleaseHostActive(page, workers[1])
			}
			return http.StatusOK
		})
	}, func(w http.ResponseWriter, req *http.Request) bool {
		if applying.Load() && checked.Load() && req.URL.Path == own && req.Method == flipOn {
			busy.Store(true)
			if lostAnswer {
				// The platform can still be acting on the request. Until a
				// later read shows it, the provider can only stop the retry.
				w.WriteHeader(http.StatusGatewayTimeout)
				return true
			}
		}
		return false
	})
	c.write(instanceGroupConfig(name, 1))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.heldUID(instanceGroupAddr)
	c.write(inLast(instanceGroupConfig(taken.name, 2), fmt.Sprintf("  allow_replace = true\n  adopt_uid = %q\n  release_instances = { %q = [%q] }\n",
		fakeUID(t, taken.path), accWorkerPool, workers[1])))
	c.must("plan", "-out=takeover.tfplan")
	applying.Store(true)
	sent := c.sendsOnly(writes, own)
	noDestinationWrite := c.sendsNothingTo(taken.path)
	out, code := c.runCode("apply", "takeover.tfplan")
	applying.Store(false)
	if !busy.Load() || code != 1 {
		t.Errorf("late host change %t, apply exited %d, want 1:\n%s", busy.Load(), code, out)
	}
	mustSay(t, "refused takeover", out, workers[1], "not_provisioned")
	noDestinationWrite("the refused takeover")
	sent("the refused takeover")
	if got := taken.workers(); !slices.Equal(got, workers) {
		t.Errorf("the destination kept %v, want %v", got, workers)
	}
	if lostAnswer {
		mustSay(t, "refused retry", out, "may already be deleting", "terraform plan")
		c.requireRow(instanceGroupAddr, uid, "after the refused retry")
		c.must("plan")
		c.must("apply", "-auto-approve")
		awaitFakeGone(t, own)
	} else if atDelete {
		// The API admits this delete without a condition on the destination.
		awaitFakeGone(t, own)
		t.Log("the old group was deleted, and the takeover sent no write to the destination")
		c.must("apply", "-auto-approve")
	} else {
		mustSay(t, "refused delete", out, "terraform apply", "terraform destroy")
		c.requireRow(instanceGroupAddr, uid, "after the refused takeover")
		t.Log("the provider sent no delete or release and kept the old row")
	}
	c.must("destroy", "-auto-approve")
}

func markReleaseHostActive(page map[string]any, id string) {
	rows, listed := page["instances"].([]any)
	if !listed {
		return
	}
	for _, row := range rows {
		host := asObject(row)
		if host["id"] == id {
			host["state"] = "active"
		}
	}
}
