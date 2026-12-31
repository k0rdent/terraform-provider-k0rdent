package acceptance

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
)

// busyPool shows an address pool as `updating` for the next reads.
type busyPool struct {
	t    *testing.T
	path string

	mu    sync.Mutex
	reads int
}

func (b *busyPool) set(reads int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reads = reads
}

func (b *busyPool) left() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reads
}

func (b *busyPool) intercept(w http.ResponseWriter, req *http.Request) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.Method != http.MethodGet || req.URL.Path != b.path || b.reads == 0 {
		return false
	}
	b.reads--
	_, body, err := readFake(b.path)
	pool := map[string]any{}
	if err == nil {
		err = json.Unmarshal(body, &pool)
	}
	if err != nil {
		b.t.Error(err)
	}
	pool["state"] = "updating"
	if body, err = json.Marshal(pool); err != nil {
		b.t.Error(err)
	}
	createAnswered(http.StatusOK, string(body))(w)
	return true
}

// The first create is lost, and the second is refused while the address pool is
// mid-change. The apply waits for the pool, as it does after a first create.
func TestAccCreate_SecondSendWaitsOutABusyRefusal(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers creates in front of the fake")
	kind := unreadKinds()[1]
	const name = "second-busy"
	pool := &busyPool{t: t, path: "/v1/regions/" + accRegion + "/networking/address-pools/" + accAddressPool}
	refuse := createAnswered(http.StatusConflict, `{"error":{"code":409,"message":"the address pool is being changed","details":[{"reason":"CONFLICT_IN_USE","message":"busy"}]}}`)
	s := &secondSend{t: t, collection: kind.collection, answers: []func(http.ResponseWriter){
		dropConnection,
		func(w http.ResponseWriter) { pool.set(5); refuse(w) },
	}}
	c, _, config := newBesideRun(t, kind, name)
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
		return pool.intercept(w, req) || s.intercept(w, req)
	})
	beside := projectAPIPath("/networking/networks/" + name + "-beside")
	besideUID := fakeUID(t, beside)
	c.write(config)
	c.must("apply", "-auto-approve")
	sent, path := s.creates()
	if sent != 3 || pool.left() != 0 {
		t.Errorf("%d creates were sent with %d busy reads left, want 3 and none", sent, pool.left())
	}
	c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
	if got := fakeUID(t, beside); got != besideUID {
		t.Errorf("the network beside it went from %s to %s", besideUID, got)
	}
	c.must("destroy", "-auto-approve")
	awaitFakeGone(t, path)
	requireNoManagedState(t, c)
}
