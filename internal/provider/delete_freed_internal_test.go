package provider

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// A create after a delete waits for the capacity the delete gives back. A
// destroy that finds another object before its DELETE gives back nothing.
func TestADestroyRecordsFreedCapacityOnlyForItsOwnDelete(t *testing.T) {
	kinds := map[string]string{clusterResourceSuffix: nameCluster, instanceGroupResourceSuffix: nameInstanceGroup}
	for _, c := range uidDeleteCases() {
		kind, frees := kinds[c.suffix]
		if !frees {
			continue
		}
		delete(kinds, c.suffix)
		t.Run(c.name, func(t *testing.T) {
			stopped, sent := 0, 0
			for swapAt, finished := 1, false; !finished; swapAt++ {
				api := &tokenWaitAPI{swapAt: swapAt, slow: time.Second}
				var freed []freedCapacity
				synctest.Test(t, func(t *testing.T) {
					api.deleteUIDAPI = &deleteUIDAPI{t: t, c: c, read: api.view, answer: always(http.StatusAccepted)}
					configured := &protocolHandlerProvider{t: t, handler: api.handler(), signsIn: true,
						aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
					server, schemas := configuredDeleteServer(t, configured, "http://127.0.0.1", "5m")
					c.destroyThrough(t, api.deleteUIDAPI, server, schemas)
					freed = configured.meta.freed.recent()
				})
				finished = !api.swapped
				if !api.accepted {
					stopped++
					if len(freed) != 0 {
						t.Errorf("replaced during token request %d: no DELETE was sent, but the run recorded %+v", swapAt, freed)
					}
					continue
				}
				sent++
				if len(freed) != 1 || freed[0].kind != kind || freed[0].region != "us-texas-1" || freed[0].project != "demo" {
					t.Errorf("replaced during token request %d: recorded %+v after the DELETE, want one %s", swapAt, freed, kind)
				}
			}
			if stopped < 2 || sent < 2 {
				t.Errorf("%d destroys stopped before the DELETE and %d sent it, want at least 2 each", stopped, sent)
			}
		})
	}
	if len(kinds) != 0 {
		t.Errorf("no destroy ran for %v", kinds)
	}
}
