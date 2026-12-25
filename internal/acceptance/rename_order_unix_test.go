//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// claimDeleteOrder is a proxy that tries to put one object's DELETE right after
// a claim's PATCH. It holds each until the other arrives. A provider that
// lets only one of them go ahead at a time outlasts the hold instead. With
// claimStarted set, the claim goes first: its PATCH creates that file, which
// the old address's destroy waits for, and is held while the delete starts.
type claimDeleteOrder struct {
	path     string
	forward  http.Handler
	asked    chan struct{}
	claimed  chan struct{}
	askOnce  sync.Once
	markOnce sync.Once

	claimStarted string

	mu      sync.Mutex
	patched bool
	late    bool
}

const claimDeleteHold = 2 * time.Second

func newClaimDeleteOrder(t *testing.T, path string) (order *claimDeleteOrder, address string) {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	order = &claimDeleteOrder{
		path: path, asked: make(chan struct{}), claimed: make(chan struct{}),
		forward: &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }},
	}
	server := httptest.NewServer(order)
	t.Cleanup(server.Close)
	return order, server.URL
}

func (o *claimDeleteOrder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != o.path {
		o.forward.ServeHTTP(w, r)
		return
	}
	switch r.Method {
	case http.MethodPatch:
		if o.claimStarted != "" {
			if err := os.WriteFile(o.claimStarted, nil, 0o600); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		waitOrHold(o.asked)
		answer := &statusWriter{ResponseWriter: w}
		o.forward.ServeHTTP(answer, r)
		if answer.status/100 == 2 {
			o.mu.Lock()
			o.patched = true
			o.mu.Unlock()
			o.markOnce.Do(func() { close(o.claimed) })
		}
	case http.MethodDelete:
		o.askOnce.Do(func() { close(o.asked) })
		if o.claimStarted == "" {
			waitOrHold(o.claimed)
		}
		o.mu.Lock()
		o.late = o.late || o.patched
		o.mu.Unlock()
		o.forward.ServeHTTP(w, r)
	default:
		o.forward.ServeHTTP(w, r)
	}
}

func waitOrHold(arrived <-chan struct{}) {
	select {
	case <-arrived:
	case <-time.After(claimDeleteHold):
	}
}

// deletedAfterClaim reports whether a DELETE came after a claim's PATCH
// succeeded.
func (o *claimDeleteOrder) deletedAfterClaim() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.late
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// A rename without a `moved` block deletes at the old address and claims at the
// new one, in either order. Once the claim is written, the old address no
// longer owns the object and mustn't delete it.
func TestAccExplicitCreate_RenameNeverDeletesAClaimedObject(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		for _, mode := range []string{"one-provider", "alias", "no-shared-store"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				id, extra := "acc-order-id-"+k.name+"-"+mode, ""
				if mode == "alias" {
					extra = "  provider = " + provider.ProviderTypeName + ".b\n"
				}
				c := newCLIRun(t)
				if mode == "no-shared-store" {
					// The provider shares no store in a directory its group can write.
					if err := os.Chmod(c.dir, 0o775); err != nil {
						t.Fatal(err)
					}
				}
				c.destroyOnCleanup()
				writeAliased(c, k.block("a", id, ""))
				c.must("apply", "-auto-approve")
				writeAliased(c, k.block("b", id, extra))
				if out, ok := renameInOrder(t, c, k, id, ""); !ok {
					if strings.Contains(out, "Two addresses use the same ID") {
						t.Fatalf("the rename was refused as a second address:\n%s", out)
					}
					c.must("apply", "-auto-approve")
				}
				requireOneObject(t, c, k, id)
			})
		}
	})
}

// The delete reads its ownership again after waiting for the claim.
func TestAccExplicitCreate_RenameAfterTheClaimKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it orders requests in front of the fake")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		id := "acc-order-claim-first-" + k.name
		c := newCLIRun(t)
		c.destroyOnCleanup()
		started := filepath.Join(c.dir, "claim-started")
		// Its destroy keeps the old address waiting until the claim is sent.
		last := func(count int, after string) string {
			return fmt.Sprintf(`resource "terraform_data" "last" {
  count = %d
%s  provisioner "local-exec" {
    when    = destroy
    command = "i=0; until [ -e claim-started ] || [ $i -ge 200 ]; do sleep 0.1; i=$((i+1)); done"
  }
}
`, count, after)
		}
		writeAliased(c, k.block("a", id, ""), last(1, fmt.Sprintf("  depends_on = [%s.a]\n", k.resource)))
		c.must("apply", "-auto-approve")
		writeAliased(c, k.block("b", id, ""), last(0, ""))
		out, ok := renameInOrder(t, c, k, id, started)
		if !ok {
			t.Errorf("the rename failed after the new address claimed the object:\n%s", out)
		}
		mustSay(t, "rename", out, "The replacement adopted the same")
		requireOneObject(t, c, k, id)
	})
}

// A failed cluster is claimed through its own receipt transfer.
func TestAccExplicitCreate_RenameNeverDeletesAFailedClusterItClaimed(t *testing.T) {
	fakeOnly(t, "it renames a cluster the fake fails to create")
	t.Parallel()
	k, id := adoptingKinds()[2], "acc-order-failed-cluster"
	extra := "  display_name = \"" + createFails + "\"\n  on_create_timeout = \"keep\"\n"
	c := newCLIRun(t)
	c.destroyOnCleanup()
	writeAliased(c, k.block("a", id, extra))
	mustSay(t, "failed create", c.must("apply", "-auto-approve"), "the platform reports the cluster as failed")
	writeAliased(c, k.block("b", id, extra))
	renameInOrder(t, c, k, id, "")
}

// renameInOrder applies the rename through claimDeleteOrder and fails the test
// when a DELETE follows the claim.
func renameInOrder(t *testing.T, c *cliRun, k adoptingKind, id, claimStarted string) (out string, ok bool) {
	t.Helper()
	order, address := newClaimDeleteOrder(t, k.collection+"/"+id)
	order.claimStarted = claimStarted
	ordered := *c
	ordered.addEnv(provider.EnvVar("ENDPOINT"), address)
	out, ok = ordered.run("apply", "-auto-approve")
	if order.deletedAfterClaim() {
		t.Errorf("the old address deleted the object after the new one claimed it:\n%s", out)
	}
	return out, ok
}
