package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// The destroy of a file store with consumers detaches them first. That request
// can lose its answer like the delete can, whether or not the platform took it.
func TestAccDestroy_FileStoreDetachOutlastsALostAnswer(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it loses an answer in a proxy")
	for _, lands := range []bool{false, true} {
		t.Run(fmt.Sprintf("lands=%t", lands), func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("acc-detach-outage-%t", lands)
			other := fileStoreType + ".other"
			storePath := "/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/" + name
			c := newCLIRun(t)
			c.write(fileStoreConfig(name, "acceptance", 512, oneConsumer) +
				strings.Replace(fileStoreConfig(name+"-other", "acceptance", 512, oneConsumer), `"test"`, `"other"`, 1))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			otherUID := c.heldUID(other)

			var patches, otherWrites atomic.Int64
			lost := func(req *http.Request) bool {
				return req.Method == http.MethodPatch && req.URL.Path == storePath
			}
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				if lands && lost(resp.Request) && patches.Load() == 1 {
					return rewriteResponse(resp, http.StatusBadGateway, map[string]any{})
				}
				return nil
			}, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodGet && strings.HasPrefix(req.URL.Path, storePath+"-other") {
					otherWrites.Add(1)
				}
				if !lost(req) || patches.Add(1) != 1 || lands {
					return false
				}
				w.WriteHeader(http.StatusBadGateway)
				return true
			})
			c.must("destroy", "-auto-approve", "-target="+fileStoreType+".test")
			if got, want := patches.Load(), map[bool]int64{false: 2, true: 1}[lands]; got != want {
				t.Errorf("%d detaches went out, want %d", got, want)
			}
			awaitFakeGone(t, storePath)
			if got := c.heldUID(other); got != otherUID || otherWrites.Load() != 0 {
				t.Errorf("the other store has UID %q after %d writes, want %q and none", got, otherWrites.Load(), otherUID)
			}
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
		})
	}
}
