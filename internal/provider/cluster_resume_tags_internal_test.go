package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClusterResumeAppliesChangedDefaultTags(t *testing.T) {
	t.Run("original_defaults_at_refresh", func(t *testing.T) {
		w := startClusterTagResume(t)
		w.configure(t, resumeOwnerDefaults(updatedTagOwner))
		applyClusterTagEdit(t, w)
	})
	t.Run("changed_defaults_at_refresh", func(t *testing.T) {
		w := startClusterTagResume(t)
		w.configure(t, resumeOwnerDefaults(updatedTagOwner))
		refreshPendingClusterTags(t, w)
		applyClusterTagEdit(t, w)
	})
}

func startClusterTagResume(t *testing.T) *resumeTagFixture {
	t.Helper()
	w := newResumeTagFixture(t, "cluster", initialTagOwner)
	first := w.create(t)
	if !keptInterrupt(first.diags) {
		t.Fatalf("expected an interrupted create kept untainted, got %v", diagnosticErrors(first.diags))
	}
	if first.state.IsNull() || !r3Marker(t, first.private) {
		t.Fatal("the interrupt lost the unfinished cluster")
	}

	w.prior, w.private = first.state, first.private
	refreshPendingClusterTags(t, w)
	return w
}

func refreshPendingClusterTags(t *testing.T, w *resumeTagFixture) {
	t.Helper()
	w.prior, w.private = w.run.read(w.prior, w.private)
	if stateOf(t, w.prior) != creatingState || !r3Marker(t, w.private) {
		t.Fatal("refresh lost the unfinished cluster")
	}
	checkResumeTags(t, w.prior, initialTagOwner)
}

func applyClusterTagEdit(t *testing.T, w *resumeTagFixture) {
	t.Helper()
	plan := w.run.plan(w.prior, w.private)
	if len(plan.replace) != 0 || plan.state.Equal(w.prior) {
		t.Fatalf("expected an in-place recovery, got %s", plan.state)
	}
	creating, active := observeClusterTagEdit(t, w.platform)
	got := w.run.apply(t.Context(), w.prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatalf("recovery failed: %v", errs)
	}
	if !creating.Load() || !active.Load() || stateOf(t, got.state) != "active" || r3Marker(t, got.private) {
		t.Fatal("recovery didn't finish the pending create")
	}
	w.checkWrites(t, 1)
	if n := w.platform.sent(http.MethodPatch, "/"+w.platform.id); n != 1 {
		t.Errorf("got %d PATCH requests for cluster %s, want one", n, w.platform.id)
	}
	conforms(t, plan.state, got.state)
	w.checkConvergence(t, got, updatedTagOwner)
}

func observeClusterTagEdit(t *testing.T, p *slowPlatform) (*atomic.Bool, *atomic.Bool) {
	t.Helper()
	var creating, active atomic.Bool
	p.setAnswer(func(req *http.Request, body map[string]any) {
		if !strings.HasSuffix(req.URL.Path, "/"+p.id) {
			return
		}
		switch req.Method {
		case http.MethodGet:
			switch body["state"] {
			case "creating":
				// This response still says creating. The next read sees active.
				creating.Store(true)
				p.settle()
			case "active":
				active.Store(true)
			}
		case http.MethodPatch:
			checkResumeTagPatch(t, body, active.Load())
		}
	})
	return &creating, &active
}
