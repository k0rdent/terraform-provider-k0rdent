//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// A 504 gives no UID. If the last read after Ctrl-C is refused, the provider
// can't record an owner. The next apply must leave the live network alone
// until the operator names its UID.
func TestAccCancel_GatewayTimeoutWithUnreadableNetwork(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hides a network after the gateway timeout")
	const name = "gateway-stopped-unreadable"
	kind := unreadKinds()[0]
	c, _, config := newBesideRun(t, kind, name)
	s := openCreate{c: c, kind: kind, beside: projectAPIPath("/networking/networks/" + name + "-beside")}
	s.besideUID = fakeUID(t, s.beside)
	s.u = &unreadCreate{collection: kind.collection, spoil: func(resp *http.Response) error {
		return rewriteResponse(resp, http.StatusGatewayTimeout, map[string]any{"message": "upstream timed out"})
	}}
	reached := make(chan struct{}, 1)
	var stopped, readable atomic.Bool
	var refused atomic.Int32
	proxyClusterRequests(t, c, s.u.modify, func(w http.ResponseWriter, req *http.Request) bool {
		_, path, _ := s.u.seen()
		if path == "" || req.Method != http.MethodGet || req.URL.Path != path || readable.Load() {
			return false
		}
		if stopped.CompareAndSwap(false, true) {
			reached <- struct{}{}
			holdRequest(req)
			return false
		}
		refused.Add(1)
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	c.write(config)
	s.stop(t, reached, syscall.SIGINT)
	if refused.Load() == 0 {
		t.Fatal("the provider did not try a last read after Ctrl-C")
	}
	path := requireOneCreate(t, s.u, 0)
	uid := fakeUID(t, path)
	if got := c.must("state", "list"); strings.Contains(got, stoppedAddress(kind)) {
		t.Fatalf("the stopped apply recorded a network without confirming the UID:\n%s\n%s", got, s.out)
	}
	t.Log("POST returned 201 at the fake and 504 to the provider. Ctrl-C interrupted its first GET, then the last GET returned 403. State has no row for that network.")

	readable.Store(true)
	c.step("apply again", 1, `adopt_uid = "`+uid+`"`, "apply", "-auto-approve")
	requireOneCreate(t, s.u, 0)
	c.write(withArguments(config, "  adopt_uid = \""+uid+"\"\n"))
	c.step("apply with verified UID", 0, "0 destroyed", "apply", "-auto-approve")
	if got := c.heldUID(stoppedAddress(kind)); got != uid {
		t.Fatalf("after adoption the row holds UID %q, want %q", got, uid)
	}
	requireOneCreate(t, s.u, 0)
	s.requireDestroyed(t, path)
}
