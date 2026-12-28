package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// These tests check that apply doesn't exit 0 when it finds a failed cluster
// after state loss. They cover failures that look alike in the platform
// response. TestOwnershipTable covers failed creates for each resource type.

// failsWithoutAWrite applies, and checks that the apply reports the failure and
// that the failed object is as it was.
func (w *ownedWorld) failsWithoutAWrite(uid string, wants ...string) coreRun {
	w.t.Helper()
	w.p.forget()
	done := w.apply()
	if len(done.planErrs) > 0 || len(done.applyErrs) == 0 {
		w.t.Fatalf("want an error of the apply, got %q %q", done.planErrs, done.applyErrs)
	}
	if got := w.sent(); got != "" {
		w.t.Errorf("sent %q to a failed object", got)
	}
	w.keeps(uid)
	if state := w.p.must(http.MethodGet, w.path(), nil)["state"]; state != failedState {
		w.t.Errorf("the object is %v, want it left failed", state)
	}
	containsAll(w.t, "the error", strings.Join(done.applyErrs, "\n"), wants...)
	return done
}

func (w *ownedWorld) securityGroup(id string) {
	w.t.Helper()
	path := w.scope() + "/networking/security-groups"
	w.p.must(http.MethodPost, path, map[string]any{"id": id, "rules": map[string]any{"ingress": []any{}, "egress": []any{}}})
	w.p.await(path+"/"+id, settledState)
}

// The platform accepts a group change on a cluster whose create failed, and the
// cluster then reads `active` although it was never built.
func TestATakeoverSendsNoGroupsToAFailedCreate(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailedCreate, ownership.TokenProof)
	uid := w.uid
	w.securityGroup("guard")
	w.set(map[string]any{nameSecurityGroups: []any{"guard"}})
	done := w.failsWithoutAWrite(uid, "create failed", "no hosts could be reserved", "the next plan replaces it")
	if done.row == nil || !done.row.tainted || w.boundTo(done.row) != uid {
		t.Fatalf("the failed cluster isn't recorded for the next plan to replace: %+v", done.row)
	}
	w.applies()
	if w.liveUID() == uid {
		t.Fatal("the next apply didn't replace the failed cluster")
	}
	w.settled()
}

// TestTheNextApplyReplacesAProvenFailedCreate checks that the provider records
// a confirmed create failure for replacement even when the token matches.
func TestTheNextApplyReplacesAProvenFailedCreate(t *testing.T) {
	t.Parallel()
	for kind, proof := range map[string]ownership.Proof{
		ownership.Cluster: ownership.TokenProof, ownership.Subnet: ownership.TokenProof, ownership.FileStore: ownership.DerivedProof,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.NoRow, ownership.FailedCreate, proof)
			uid := w.uid
			if done := w.failsWithoutAWrite(uid, "create failed", "the next plan replaces it"); done.row == nil || !done.row.tainted {
				t.Fatalf("the failed object isn't recorded for the next plan to replace: %+v", done.row)
			}
			w.applies()
			if w.liveUID() == uid {
				t.Fatal("the next apply didn't replace the failed object")
			}
			w.settled()
		})
	}
}

// A failed group change leaves no stages, and neither does a failed create once
// the platform dropped its record.
func TestATakeoverLeavesAnUnknownFailureAlone(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(t *testing.T) *ownedWorld{
		"a group change failed": func(t *testing.T) *ownedWorld {
			return start(t, ownership.Cluster, ownership.NoRow, ownership.FailedLater, ownership.TokenProof)
		},
		"a create whose record is gone": func(t *testing.T) *ownedWorld {
			w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailedCreate, ownership.TokenProof)
			w.p.showAs(w.uid, func(o map[string]any) {
				if op, ok := o["operation"].(map[string]any); ok {
					delete(op, "stages")
				}
			})
			return w
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := fail(t)
			uid := w.uid
			w.securityGroup("guard")
			w.set(map[string]any{nameSecurityGroups: []any{"guard"}})
			// It stays the same however often it's applied.
			for range 2 {
				done := w.failsWithoutAWrite(uid, "has failed", "No state was recorded", "`on_failed = \"keep\"`")
				if done.row != nil {
					t.Fatalf("the takeover saved a row for a failure it can't tell: %+v", done.row)
				}
			}
			// The recommended recovery procedure records the cluster
			// without changing it.
			w.set(map[string]any{onFailedAttribute: failedKept})
			w.p.forget()
			w.applies()
			w.keeps(uid)
			if w.row == nil || w.row.tainted || w.sent() != "" {
				t.Errorf("want the failed cluster in state and nothing sent, got row %+v and %q", w.row, w.sent())
			}
		})
	}
}
