package provider

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// For clusters and other resource types, the provider treats recovery as a
// takeover when only a subsequent read identifies the object after an
// inconclusive create response.

// foundKind is a kind whose create can find an object. named is where a 504 of
// the platform has its ID, for the kinds that read it from there.
type foundKind struct {
	kind  string
	proof ownership.Proof
	named string
	// fixed is for a kind that the API can't change after its create.
	fixed bool
}

// settlingKinds are created over time, so a wait for one can run out.
func settlingKinds() []foundKind {
	return []foundKind{
		{kind: ownership.Network, proof: ownership.TokenProof},
		{kind: ownership.SecurityGroup, proof: ownership.TokenProof, named: "securityGroupId"},
		{kind: ownership.FileStore, proof: ownership.DerivedProof, named: "fileStoreId"},
		{kind: ownership.Subnet, proof: ownership.TokenProof, fixed: true},
		{kind: ownership.VPCPeering, proof: ownership.TokenProof, fixed: true},
	}
}

func foundKinds() []foundKind {
	return append(settlingKinds(), foundKind{kind: ownership.Project, proof: ownership.DerivedProof})
}

func (k foundKind) start(t *testing.T) *foundCreate {
	t.Helper()
	w := &foundCreate{ownedWorld: start(t, k.kind, ownership.NoRow, ownership.Absent, k.proof)}
	if k.proof == ownership.DerivedProof {
		w.at = start(t, k.kind, ownership.NoRow, ownership.Ready, k.proof).at
	}
	if !k.fixed {
		w.set(map[string]any{nameDisplayName: "wanted"})
	}
	return w
}

// answers are the unclear answers to a create of k. After the last of them,
// the first read doesn't find the object yet.
func (k foundKind) answers(t *testing.T, w *foundCreate) map[string]func(http.ResponseWriter) {
	t.Helper()
	all := unclearAnswers(t, map[string]any{k.named: w.at})
	if k.named == "" {
		delete(all, namedTimeout)
		return all
	}
	named := all[namedTimeout]
	all["named 504, found later"] = func(answer http.ResponseWriter) {
		var reads atomic.Int32
		w.p.hide = func(path string) bool { return path == w.path() && reads.Add(1) == 1 }
		named(answer)
	}
	return all
}

func (k foundKind) eachAnswer(t *testing.T, more []string, run func(t *testing.T, w *foundCreate)) {
	t.Helper()
	names := slices.Sorted(maps.Keys(k.answers(t, k.start(t))))
	for _, answer := range append(names, more...) {
		t.Run(k.kind+"/"+answer, func(t *testing.T) {
			t.Parallel()
			w := k.start(t)
			w.p.lose = k.answers(t, w)[answer]
			run(t, w)
		})
	}
}

// overtake lets the create of an earlier run land first, with another name.
func (w *foundCreate) overtake() {
	w.p.first = func(path string, body map[string]any) {
		body["displayName"] = "earlier"
		w.p.must(http.MethodPost, path, body)
		w.found = w.liveUID()
	}
}

func TestAnObjectOfAnEarlierRunGetsTheOpenChanges(t *testing.T) {
	t.Parallel()
	for _, k := range foundKinds() {
		k.eachAnswer(t, []string{conflictAnswer}, func(t *testing.T, w *foundCreate) {
			t.Helper()
			if k.kind == ownership.Subnet {
				w.set(map[string]any{nameDisplayName: "wanted"})
			}
			w.overtake()
			done := w.apply()
			if k.fixed {
				w.endsWithoutARow(done)
				containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "another `display_name` than the configuration")
				if k.kind == ownership.Subnet {
					w.retryWithEarlierSubnetName(done)
				}
				return
			}
			if done.failed() {
				t.Fatalf("apply failed: %q %q", done.planErrs, done.applyErrs)
			}
			w.keeps(w.found)
			if got := w.sent(); got != "create, update" {
				t.Errorf("sent %q, want the create and one update", got)
			}
			w.settled()
		})
	}
}

func (w *foundCreate) retryWithEarlierSubnetName(done coreRun) {
	w.t.Helper()
	containsAll(w.t, "the refusal", strings.Join(done.applyErrs, "\n"),
		"Restore the original settings and apply with the same create token")
	w.set(map[string]any{nameDisplayName: "earlier"})
	w.p.forget()
	w.applies()
	w.holds(w.found)
	if got := w.sent(); got != "" {
		w.t.Errorf("the retry sent %q, want nothing", got)
	}
}

func TestAnEarlierSubnetKeepsItsOmittedName(t *testing.T) {
	t.Parallel()
	k := foundKind{kind: ownership.Subnet, proof: ownership.TokenProof, fixed: true}
	k.eachAnswer(t, []string{conflictAnswer}, func(t *testing.T, w *foundCreate) {
		w.overtake()
		done := w.apply()
		if done.failed() {
			t.Fatalf("apply failed: %q %q", done.planErrs, done.applyErrs)
		}
		w.holds(w.found)
		containsAll(t, "the recovery warning", strings.Join(done.applyWarn, "\n"), "its create token matches")
		if got := w.sent(); got != "create" {
			t.Errorf("sent %q, want only the create", got)
		}
		if got := rowText(t, done.row, nameDisplayName); got != "earlier" {
			t.Errorf("display_name in state is %q, want earlier", got)
		}
	})
}

// TestAWaitForAFoundObjectThatRunsOutSavesNoRow checks that a timeout leaves
// no row. Terraform would taint a row returned with an error and could delete
// the object on the next apply.
func TestAWaitForAFoundObjectThatRunsOutSavesNoRow(t *testing.T) {
	t.Parallel()
	for _, k := range settlingKinds() {
		k.eachAnswer(t, nil, func(t *testing.T, w *foundCreate) {
			t.Helper()
			lose := w.p.lose
			w.p.lose = func(answer http.ResponseWriter) {
				w.found = w.liveUID()
				w.p.showAs(w.found, func(object map[string]any) { object["state"] = creatingState })
				lose(answer)
			}
			w.set(map[string]any{nameTimeouts: map[string]any{"create": "2s"}})
			w.endsWithoutARow(w.apply())

			w.p.showTheTruth()
			w.set(map[string]any{nameTimeouts: nil})
			w.p.forget()
			w.applies()
			w.keeps(w.found)
			if got := w.sent(); got != "" {
				t.Errorf("the next apply sent %q, want nothing", got)
			}
			w.settled()
		})
	}
}
