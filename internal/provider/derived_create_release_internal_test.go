package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

const releasedCreateID = generatedIDPrefix + "0123456789abcdef"

// A create whose answer was lost can still have made the object, so a later
// refusal must leave the ID reserved. A second address could otherwise send
// its own create under that ID.
func TestARefusalAfterALostCreateKeepsTheReservation(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]bool{"refused at once": false, "refused after a lost answer": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			meta := &Meta{Endpoint: "https://api.example.test", derivedIDs: &derivedCreateIDs{}}
			var ds diag.Diagnostics
			pending, ok := reserveCreatingDerivedID(meta, clusterResourceSuffix, releasedCreateID, &ds)
			if !ok {
				t.Fatal(ds)
			}
			c, _, _ := submissionCreate(createAnswer{}, createLookup{})
			c.key.reservation = pending
			sends := 0
			c.send = func(context.Context) createAnswer {
				if sends++; lost && sends == 1 {
					return createAnswer{err: errors.New("connection reset")}
				}
				return submissionAnswer(http.StatusBadRequest, `{"error":{"code":400,"message":"refused"}}`)
			}
			if outcome, _, diags := c.run(t.Context()); outcome != createFailed || !diags.HasError() {
				t.Fatalf("outcome %v with %v, want a refused create", outcome, summaries(diags))
			}
			if want := map[bool]int{false: 1, true: 2}[lost]; sends != want {
				t.Fatalf("sent %d creates, want %d", sends, want)
			}
			_, free := reserveCreatingDerivedID(meta, clusterResourceSuffix, releasedCreateID, &ds)
			if free == lost {
				t.Errorf("another address could reserve the ID = %t, want %t", free, !lost)
			}
		})
	}
}

// A delete releases the reservation only when it belongs to the object it
// deleted. The same ID can already be reserved for a later object.
func TestADeleteReleasesOnlyItsOwnReservation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		reserved createrun.Creation
		released bool
	}{
		"its own object":             {createrun.Creation{UID: "uid", Receipt: "receipt"}, true},
		"its own unconfirmed create": {createrun.Creation{Receipt: "receipt"}, true},
		"another object":             {createrun.Creation{UID: "another", Receipt: "another"}, false},
		"another UID, same receipt":  {createrun.Creation{UID: "another", Receipt: "receipt"}, false},
		"another create in flight":   {createrun.Creation{Receipt: "another"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			meta := &Meta{Endpoint: "https://api.example.test", derivedIDs: &derivedCreateIDs{}}
			reservation := openCreatingReservation(meta, releasedCreateID)
			if reserved, err := reservation.swap(createrun.Creation{}, tc.reserved); err != nil || !reserved {
				t.Fatalf("reserve = %t, %v", reserved, err)
			}
			var ds diag.Diagnostics
			guard, ok := checkDerivedDelete(t.Context(), meta, deleteIdentity{id: releasedCreateID, uid: "uid"}, heldPrivate(t), &ds)
			if !ok {
				t.Fatalf("the delete was refused: %v", ds)
			}
			guard.confirm(derivedIDScope{resourceType: networkResourceSuffix}, &ds)
			left, err := reservation.read()
			if err != nil || len(ds) != 0 {
				t.Fatalf("read = %v, diagnostics %v", err, ds)
			}
			want := tc.reserved
			if tc.released {
				want = createrun.Creation{}
			}
			if left != want {
				t.Errorf("the reservation is %+v after the delete, want %+v", left, want)
			}
		})
	}
}

// takenOverNetwork is a network created under a derived ID. takeOver gives it
// another address's create receipt, which leaves the UID and token alone.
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
	n.platform.mu.Lock()
	defer n.platform.mu.Unlock()
	tags := map[string]any{}
	if sent, ok := n.platform.body["tags"].(map[string]any); ok {
		for k, v := range sent {
			tags[k] = v
		}
	}
	tags[derivedOwnershipTag] = "another-address"
	n.platform.body["tags"] = tags
}

// The address that took the object over still holds its ID, so a destroy of
// the old address sends nothing and leaves the ID reserved.
func TestADestroyAfterATakeoverKeepsTheIDReserved(t *testing.T) {
	t.Parallel()
	n := newTakenOverNetwork(t, nil)
	n.run.plan(n.made.state, n.made.private)
	n.takeOver()
	removed := n.run.destroy(n.made.state, n.made.private)
	if errs := diagnosticErrors(removed.diags); len(errs) != 0 || !removed.state.IsNull() {
		t.Fatalf("destroy gave %v and state %v", errs, removed.state)
	}
	if deletes := n.platform.sent(http.MethodDelete, ""); deletes != 0 {
		t.Fatalf("sent %d deletes to an object another address holds", deletes)
	}
	if _, errs := n.run.tryPlan(n.null, nil); !strings.Contains(strings.Join(errs, "\n"), "already held in state") {
		t.Errorf("planning another create gave %v, want the ID still held", errs)
	}
}

// A lost delete can still remove the object after another address takes it
// over. When the takeover shows only on the last read before the resend, the
// destroy sends nothing more and reports the lost answer.
func TestADestroyReportsALostDeleteAfterATakeover(t *testing.T) {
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
	if errs := strings.Join(diagnosticErrors(removed.diags), "\n"); !strings.Contains(errs, "may or may not be deleting") || removed.state.IsNull() {
		t.Errorf("the destroy hid its lost delete, state removed = %t:\n%s", removed.state.IsNull(), protoDiagText(removed.diags))
	}
}
