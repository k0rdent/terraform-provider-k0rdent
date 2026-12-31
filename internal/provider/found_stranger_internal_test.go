package provider

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// After the provider finds the name available, a different client creates the
// object first. Regardless of the response to the provider's create request,
// the provider sends no further writes and saves no row.

func strangerKinds() []foundKind {
	return []foundKind{
		{kind: ownership.Cluster, proof: ownership.TokenProof, named: "clusterId"},
		{kind: ownership.Network, proof: ownership.TokenProof},
		{kind: ownership.Subnet, proof: ownership.TokenProof, fixed: true},
		{kind: ownership.SecurityGroup, proof: ownership.TokenProof, named: "securityGroupId"},
	}
}

// strangers are the tags of somebody else's object.
func strangers() map[string]map[string]any {
	return map[string]map[string]any{
		"with a token of its own": {createTokenTag(): foreignToken},
		"without a token":         {},
	}
}

func TestAnObjectThatSomebodyElseMadeFirstIsLeftAlone(t *testing.T) {
	t.Parallel()
	for _, k := range strangerKinds() {
		for name, tags := range strangers() {
			for _, proof := range []ownership.Proof{ownership.TokenProof, ownership.NoProof} {
				k := k
				k.proof = proof
				check := func(t *testing.T, w *foundCreate) {
					t.Helper()
					called := strangersName
					if k.fixed {
						// Another name alone would stop the takeover of this kind.
						called = ""
					}
					w.overtakenByAStranger(called, tags)
					w.endsWithoutARow(w.apply())
					if now, named := w.live()["displayName"].(string); now != called {
						t.Errorf("the other object is called %q now (%t), want %q", now, named, called)
					}
				}
				t.Run(name+"/proof "+string(proof), func(t *testing.T) {
					t.Parallel()
					k.eachAnswer(t, []string{conflictAnswer}, check)
					t.Run(k.kind+"/lost answer, found later", func(t *testing.T) {
						t.Parallel()
						w := k.start(t)
						w.hideTheFirstRead()
						check(t, w)
					})
				})
			}
		}
	}
}

const strangersName = "somebody-elses"

// overtakenByAStranger lets somebody else's create land before the provider's.
func (w *foundCreate) overtakenByAStranger(name string, tags map[string]any) {
	w.p.first = func(path string, body map[string]any) {
		body["tags"] = tags
		if name != "" {
			body["displayName"] = name
		}
		w.p.must(http.MethodPost, path, body)
		w.found = w.liveUID()
	}
}

// hideTheFirstRead loses the create's answer, and the read after it doesn't
// find the object yet.
func (w *foundCreate) hideTheFirstRead() {
	lost := unclearAnswers(w.t, nil)["lost answer"]
	w.p.lose = func(answer http.ResponseWriter) {
		var reads atomic.Int32
		w.p.hide = func(path string) bool { return path == w.path() && reads.Add(1) == 1 }
		lost(answer)
	}
}

// TestAFoundObjectWithoutAUIDIsNotTakenOver checks that the provider refuses
// takeover without a UID even when the token matches.
func TestAFoundObjectWithoutAUIDIsNotTakenOver(t *testing.T) {
	t.Parallel()
	for _, k := range strangerKinds() {
		t.Run(k.kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, k.kind, ownership.NoRow, ownership.Ready, ownership.TokenProof)
			w.p.showAs(w.uid, func(object map[string]any) { delete(object, "uid") })
			done := w.apply()
			if len(done.applyErrs) == 0 || done.row != nil {
				t.Errorf("want an error of the apply and no row, got %+v: %q %q", done.row, done.planErrs, done.applyErrs)
			}
			if got := w.sent(); got != "" {
				t.Errorf("sent %q, want nothing", got)
			}
			w.p.showTheTruth()
			w.keeps(w.uid)
		})
	}
}

// TestATakeoverSendsNothingBesideAFixedDifference checks that an immutable
// difference blocks all writes, even when other settings can be updated.
func TestATakeoverSendsNothingBesideAFixedDifference(t *testing.T) {
	t.Parallel()
	fixed := map[string]map[string]any{
		ownership.Cluster: {"cluster_type": ownedRegionPath + "/compute/cluster-types/gpu-inference"},
		ownership.Network: {"evpn": map[string]any{"service_type": "l3vpn", "vlan_id": "auto", "mtu": 1400}},
	}
	for kind, other := range fixed {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.NoRow, ownership.Ready, ownership.TokenProof)
			w.set(map[string]any{nameDisplayName: "renamed"})
			w.set(other)
			done := w.apply()
			if len(done.applyErrs) == 0 || done.row != nil {
				t.Errorf("want an error of the apply and no row, got %+v: %q %q", done.row, done.planErrs, done.applyErrs)
			}
			if got := w.sent(); got != "" {
				t.Errorf("sent %q, want nothing", got)
			}
			w.keeps(w.uid)
		})
	}
}

// An update of tags replaces all of them, so it has to send the token along.
// The next run that loses its state still finds the object by it.
func TestATakeoverThatChangesTagsLeavesTheToken(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.SecurityGroup} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.NoRow, ownership.Ready, ownership.TokenProof)
			w.set(map[string]any{"tags": map[string]any{"team": "storage"}})
			w.applies()
			w.keeps(w.uid)
			tags, tagged := w.live()["tags"].(map[string]any)
			if !tagged || tags["team"] != "storage" || tags[createTokenTag()] != ownedToken {
				t.Errorf("the object has the tags %v", tags)
			}
			w.settled()
		})
	}
}

// TestATakeoverLeavesAnObjectThatThisRunDeletes checks that a takeover by
// token saves no row if it is stopped while another address in the same run
// is deleting the object.
func TestATakeoverLeavesAnObjectThatThisRunDeletes(t *testing.T) {
	t.Parallel()
	for _, k := range strangerKinds() {
		t.Run(k.kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, k.kind, ownership.ReadyRow, ownership.Ready, ownership.TokenProof)
			applying := w.provider()
			p := startAs(w, applying)
			null := tftypes.NewValue(p.obj, nil)
			drop, take := p.planDelete(w.row), p.plan(null, nil)

			// The delete of the old address stops at its first read of the object.
			var reads atomic.Int32
			reading, goOn := make(chan struct{}), make(chan struct{})
			w.p.gate = func(path string) {
				if path == w.path() && reads.Add(1) == 1 {
					close(reading)
					<-goOn
				}
			}
			dropped := make(chan applied, 1)
			go func() { dropped <- p.apply(context.Background(), w.row.value, drop) }()
			<-reading
			looks := applying.takeovers.lookForUID(w.uid)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				select {
				case <-looks.ended:
					cancel()
				case <-ctx.Done():
				}
			}()
			done := p.apply(withSearch(ctx, looks), null, take)
			if !done.state.IsNull() || !strings.Contains(strings.Join(diagnosticErrors(done.diags), "\n"), "also deletes it") {
				t.Errorf("want no row and an error that names the delete, got %s and %q", done.state, diagnosticErrors(done.diags))
			}
			if got := w.sent(); got != "" {
				t.Errorf("sent %q, want nothing", got)
			}
			close(goOn)
			if errs := diagnosticErrors((<-dropped).diags); len(errs) > 0 || w.liveUID() != "" {
				t.Errorf("the delete left %q: %q", w.liveUID(), errs)
			}
		})
	}
}
