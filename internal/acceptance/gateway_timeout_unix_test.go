//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// The gateway's 504 says nothing about what became of the create. The provider
// must not say that the service never saw it.
func TestAccNetwork_GatewayTimeoutLeavesTheCreateOpen(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it answers a create with a gateway's 504 and hides the object")
	kind := unreadKinds()[0]
	c, _, config := newBesideRun(t, kind, "gateway-open")
	var over atomic.Bool
	u := &unreadCreate{collection: kind.collection, spoil: func(r *http.Response) error {
		return rewriteResponse(r, http.StatusGatewayTimeout, map[string]any{"message": "upstream timed out"})
	}}
	proxyClusterRequests(t, c, u.modify, func(w http.ResponseWriter, r *http.Request) bool {
		if _, path, _ := u.seen(); path != "" && !over.Load() && r.Method == http.MethodGet && r.URL.Path == path {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	})
	c.write(config)
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Errorf("the apply exits %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply", out, "The request may still have reached the service")
	if strings.Contains(strings.Join(strings.Fields(out), " "), "didn't reach the service") {
		t.Errorf("the 504 is said not to have reached the service, and the network exists:\n%s", out)
	}
	over.Store(true)
	uid := fakeUID(t, requireOneCreate(t, u, 0))
	c.write(withArguments(config, "  adopt_uid = \""+uid+"\"\n"))
	c.step("take it over", 0, "0 destroyed", "apply", "-auto-approve")
	c.step("destroy", 0, "", "destroy", "-auto-approve")
}
