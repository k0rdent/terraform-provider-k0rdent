package provider

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// takenOverNetwork is a network created under a derived ID. takeOver puts
// another network with the same create token under that ID.
type takenOverNetwork struct {
	run      *protocolRun
	platform *slowPlatform
	made     applied
	null     tftypes.Value
}

func newTakenOverNetwork(t *testing.T, wrap func(*takenOverNetwork, http.Handler) http.Handler) *takenOverNetwork {
	t.Helper()
	const token = "network-another-address-takes-over"
	kind := pendingKinds()["network"]
	scope := derivedIDScope{clusterTarget{region: "test", project: "elsewhere"}, networkResourceSuffix}
	id := scope.derive(token)
	config, body := kind.plan(t, kind.build(&Meta{})), kind.body
	delete(config, "id")
	config[createTokenAttribute] = str(token)
	body["id"], body["uid"] = id, identityHeld
	body["selfLink"] = "/v1/regions/test/projects/elsewhere/networking/networks/" + id
	n := &takenOverNetwork{platform: &slowPlatform{t: t, id: id, body: body, createState: "active"}}
	handler := n.platform.handler()
	if wrap != nil {
		handler = wrap(n, handler)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	n.run = newProtocolRun(t, server.URL, networkResourceSuffix, config, map[string]string{"create": "5s", "delete": "5s"})
	n.null = tftypes.NewValue(n.run.obj, nil)
	n.made = n.run.apply(t.Context(), n.null, n.run.plan(n.null, nil))
	if errs := diagnosticErrors(n.made.diags); len(errs) != 0 || n.made.state.IsNull() {
		t.Fatalf("create gave %v", errs)
	}
	return n
}

func (n *takenOverNetwork) takeOver() {
	n.platform.setField("uid", identityOther)
}

// A destroy sends nothing to another network under the ID, whatever token it
// carries, and drops the row.
func TestADestroyAfterATakeoverSendsNothing(t *testing.T) {
	t.Parallel()
	n := newTakenOverNetwork(t, nil)
	n.takeOver()
	removed := n.run.destroy(n.made.state, n.made.private)
	if errs := diagnosticErrors(removed.diags); len(errs) != 0 || !removed.state.IsNull() {
		t.Fatalf("destroy gave %v and state %v", errs, removed.state)
	}
	if deletes := n.platform.sent(http.MethodDelete, ""); deletes != 0 {
		t.Fatalf("sent %d deletes to an object another address holds", deletes)
	}
}

// TestALostDeleteIsNotSentAgainToAnotherNetwork simulates a lost response to a
// successful delete. If another network reuses the ID before the retry,
// destroy must drop the old row without sending another delete.
func TestALostDeleteIsNotSentAgainToAnotherNetwork(t *testing.T) {
	t.Parallel()
	var reads atomic.Int32
	n := newTakenOverNetwork(t, func(n *takenOverNetwork, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			deleted := n.platform.sent(http.MethodDelete, "") != 0
			switch {
			case req.Method == http.MethodDelete && !deleted:
				n.platform.mu.Lock()
				n.platform.requests = append(n.platform.requests, req.Method+" "+req.URL.Path)
				n.platform.mu.Unlock()
				writeTestError(t, w, http.StatusBadGateway, "the answer was lost")
				return
			case req.Method == http.MethodGet && deleted && reads.Add(1) == 2:
				n.takeOver()
			}
			next.ServeHTTP(w, req)
		})
	})
	removed := n.run.destroy(n.made.state, n.made.private)
	if deletes := n.platform.sent(http.MethodDelete, ""); deletes != 1 || reads.Load() < 2 {
		t.Errorf("sent %d deletes and read %d times after the first, want one delete and a read that finds the takeover", deletes, reads.Load())
	}
	if errs := diagnosticErrors(removed.diags); len(errs) != 0 || !removed.state.IsNull() {
		t.Errorf("the destroy kept a row whose network is gone, state removed = %t:\n%s", removed.state.IsNull(), protoDiagText(removed.diags))
	}
}
