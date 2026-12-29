package provider

import (
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A takeover can reduce node counts only if the original plan showed the
// cluster and those counts. Terraform replans during apply without displaying
// the second plan.

func workerNodes(workers int) map[string]any {
	return map[string]any{"nodePools": []any{map[string]any{"id": "gpu-workers", "nodeCount": workers}}}
}

// scaled is a run that wants one worker, over a cluster of an earlier run with more.
func scaled(t *testing.T, workers int) *ownedWorld {
	t.Helper()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, ownership.TokenProof)
	w.set(workerPool(1))
	w.scaleTo(workers)
	w.p.forget()
	return w
}

func loginOf(name string) map[string]any {
	return map[string]any{nameSSHAccess: []any{map[string]any{"username": name, "ssh_public_keys": []any{keyA}}}}
}

func (w *ownedWorld) scaleTo(workers int) {
	w.t.Helper()
	if w.workers() == workers {
		return
	}
	w.p.must(http.MethodPost, w.path()+"/scale", workerNodes(workers))
	w.p.await(w.path(), settledState)
	if got := w.workers(); got != workers {
		w.t.Fatalf("setup: the cluster has %d workers, want %d", got, workers)
	}
}

// makeAnother replaces the cluster by a new one of the same shape.
func (w *ownedWorld) makeAnother(workers int) {
	w.t.Helper()
	w.p.must(http.MethodDelete, w.path(), nil)
	w.p.await(w.path(), "")
	body := maps.Clone(w.p.posted.body)
	maps.Copy(body, workerNodes(workers))
	w.p.must(http.MethodPost, w.p.posted.path, body)
	w.p.await(w.path(), settledState)
}

// planShowsIt runs the next apply, whose own plan sees the cluster.
func (w *ownedWorld) planShowsIt(uid string, from string) {
	w.t.Helper()
	w.p.forget()
	done := w.apply()
	if done.failed() {
		w.t.Fatalf("the next apply failed: %q %q", done.planErrs, done.applyErrs)
	}
	containsAll(w.t, "the plan", strings.Join(done.planWarns, "\n"), "gpu-workers from "+from+" to 1", uid)
	w.keeps(uid)
	if got := w.sent(); got != "scale" {
		w.t.Errorf("the next apply sent %q, want one scale", got)
	}
	if got := w.workers(); got != 1 {
		w.t.Errorf("the platform has %d workers, want 1", got)
	}
	w.settled()
}

func TestATakeoverRemovesTheNodesItsPlanShowed(t *testing.T) {
	t.Parallel()
	w := scaled(t, 4)
	w.planShowsIt(w.liveUID(), "4")
	if got := rowText(t, w.row, takeoverShrinkAttribute); got != "" {
		t.Errorf("after a refresh the row still says %q", got)
	}
}

// scaledFor is scaled for a cluster that proof ties to the configuration, or doesn't.
func scaledFor(t *testing.T, proof ownership.Proof, workers int) *ownedWorld {
	t.Helper()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.Ready, proof)
	w.set(workerPool(1))
	w.scaleTo(workers)
	w.p.forget()
	return w
}

// TestATakeoverByUIDRemovesTheNodesItsPlanShowed checks that a matching
// `adopt_uid` can authorize takeover without a token. The plan must show the
// node removals so apply can proceed.
func TestATakeoverByUIDRemovesTheNodesItsPlanShowed(t *testing.T) {
	t.Parallel()
	for _, proof := range []ownership.Proof{ownership.UIDProof, ownership.UIDLostToken} {
		t.Run(string(proof), func(t *testing.T) {
			t.Parallel()
			w := scaledFor(t, proof, 4)
			uid := w.liveUID()
			done := w.apply()
			if done.failed() {
				t.Fatalf("the apply failed: %q %q", done.planErrs, done.applyErrs)
			}
			containsAll(t, "the plan", strings.Join(done.planWarns, "\n"), "gpu-workers from 4 to 1", uid)
			w.keeps(uid)
			if got := w.workers(); got != 1 {
				t.Errorf("the platform has %d workers, want 1", got)
			}
			w.settled()
		})
	}
}

// A cluster that no proof ties to the configuration is never taken over, so no
// plan says that it would lose nodes.
func TestAPlanShowsNoLostNodesOfAClusterItCannotTakeOver(t *testing.T) {
	t.Parallel()
	for _, proof := range []ownership.Proof{
		ownership.OtherUID, ownership.UIDOtherToken, ownership.OtherToken, ownership.LostToken, ownership.NoProof,
	} {
		t.Run(string(proof), func(t *testing.T) {
			t.Parallel()
			w := scaledFor(t, proof, 4)
			uid := w.liveUID()
			done := w.apply()
			if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
				t.Fatalf("want an error of the apply and no row, got row=%v plan=%q apply=%q", done.row, done.planErrs, done.applyErrs)
			}
			containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "already exists")
			if said := strings.Join(done.planWarns, "\n"); strings.Contains(said, "lose nodes") {
				t.Errorf("the plan says %q", said)
			}
			if got := w.sent(); got != "" {
				t.Errorf("the apply sent %q", got)
			}
			w.keeps(uid)
			if got := w.workers(); got != 4 {
				t.Errorf("the platform has %d workers, want 4", got)
			}
		})
	}
}

// TestAPlanShowsLostNodesWhileTheProofIsUnknown checks that the plan shows
// potential node removals even when the provider can verify
// ownership only during apply.
func TestAPlanShowsLostNodesWhileTheProofIsUnknown(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		proof     ownership.Proof
		attribute string
	}{
		"adopt_uid":                 {ownership.UIDProof, adoptUIDAttribute},
		"adopt_uid beside a token":  {ownership.UIDLostToken, adoptUIDAttribute},
		"create_token":              {ownership.TokenProof, createTokenAttribute},
		"create_token of adopt_uid": {ownership.UIDLostToken, createTokenAttribute},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := scaledFor(t, tc.proof, 4)
			known := w.config[tc.attribute]
			if known == nil {
				t.Fatalf("setup: the configuration has no `%s`", tc.attribute)
			}
			w.set(map[string]any{tc.attribute: tftypes.UnknownValue})
			w.between = func() { w.set(map[string]any{tc.attribute: known}) }
			w.applies()
			w.between = nil
			if got := w.workers(); got != 1 {
				t.Errorf("the platform has %d workers, want 1", got)
			}
			w.settled()
		})
	}
}

func TestASavedPlanNeverRemovesNodesItDidNotShow(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		start func(*testing.T) *ownedWorld
		// change is what happens between the plan and the apply.
		change func(*ownedWorld)
		from   string
	}{
		"the cluster came after the plan": {
			start: func(t *testing.T) *ownedWorld {
				t.Helper()
				w := scaled(t, 4)
				w.p.must(http.MethodDelete, w.path(), nil)
				w.p.await(w.path(), "")
				return w
			},
			change: func(w *ownedWorld) {
				w.p.must(http.MethodPost, w.p.posted.path, mergedBody(w.p.posted.body, workerNodes(4)))
				w.p.await(w.path(), settledState)
			},
			from: "4",
		},
		"it grew after the plan": {
			start:  func(t *testing.T) *ownedWorld { t.Helper(); return scaled(t, 4) },
			change: func(w *ownedWorld) { w.scaleTo(5) },
			from:   "5",
		},
		"another cluster has the ID": {
			start:  func(t *testing.T) *ownedWorld { t.Helper(); return scaled(t, 4) },
			change: func(w *ownedWorld) { w.makeAnother(4) },
			from:   "4",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := tc.start(t)
			w.between = func() { tc.change(w); w.p.forget() }
			done := w.apply()
			w.between = nil
			uid := w.liveUID()
			if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil {
				t.Fatalf("want an error of the apply and no row, got row=%v plan=%q apply=%q", done.row, done.planErrs, done.applyErrs)
			}
			if got := w.sent(); got != "" {
				t.Errorf("the apply sent %q, want nothing", got)
			}
			containsAll(t, "the apply", strings.Join(done.applyWarn, "\n"), "gpu-workers from "+tc.from+" to 1", "Plan again")
			w.planShowsIt(uid, tc.from)
		})
	}
}

func mergedBody(body, more map[string]any) map[string]any {
	out := maps.Clone(body)
	maps.Copy(out, more)
	return out
}

// The cluster can also appear between the second plan and the create.
func TestACreateNeverRemovesNodesNoPlanShowed(t *testing.T) {
	t.Parallel()
	eachOvertakingAnswer(t, func(t *testing.T, answer string) {
		w := overtaken(t, answer, workerNodes(4))
		w.set(workerPool(1))
		done := w.apply()
		w.endsWithoutARow(done)
		containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), "gpu-workers from 4 to 1", "Plan again")
		w.p.await(w.path(), settledState)
		w.planShowsIt(w.found, "4")
	})
}

// TestASavedPlanStillGrowsAClusterItDidNotShow checks that a takeover can
// proceed if it adds nodes or another run already reduced the count to the
// requested size.
func TestASavedPlanStillGrowsAClusterItDidNotShow(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		live, want int
		sends      string
	}{
		"grows": {live: 2, want: 3, sends: "scale"},
		"same":  {live: 3, want: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := scaled(t, tc.live)
			w.set(workerPool(tc.want))
			w.p.must(http.MethodDelete, w.path(), nil)
			w.p.await(w.path(), "")
			w.between = func() {
				w.p.must(http.MethodPost, w.p.posted.path, mergedBody(w.p.posted.body, workerNodes(tc.live)))
				w.p.await(w.path(), settledState)
				w.p.forget()
			}
			w.applies()
			w.between = nil
			if got := w.sent(); got != tc.sends {
				t.Errorf("sent %q, want %q", got, tc.sends)
			}
			if got := w.workers(); got != tc.want {
				t.Errorf("the platform has %d workers, want %d", got, tc.want)
			}
			w.settled()
		})
	}
}

// TestAReplacementWithFewerNodesGoesThrough checks that planned node removals
// stay the same when Terraform replans during apply. The first create plan
// omits the old row, and by the second plan the old cluster is gone.
func TestAReplacementWithFewerNodesGoesThrough(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*ownedWorld){
		"tainted":      func(w *ownedWorld) { w.row.tainted = true },
		"another user": func(w *ownedWorld) { w.set(loginOf("eve")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Cluster, ownership.ReadyRow, ownership.Ready, ownership.TokenProof)
			w.p.must(http.MethodDelete, w.path(), nil)
			w.p.await(w.path(), "")
			w.row = nil
			w.set(map[string]any{allowReplaceAttribute: true})
			w.set(loginOf("adam"))
			w.set(workerPool(4))
			w.applies()
			first := w.liveUID()
			w.set(workerPool(1))
			change(w)
			w.p.forget()
			done := w.apply()
			if done.failed() || done.action != coreReplace {
				t.Fatalf("the replacement (%s) failed: %q %q", done.action, done.planErrs, done.applyErrs)
			}
			containsAll(t, "the plan", strings.Join(done.planWarns, "\n"), "gpu-workers from 4 to 1", first)
			if got := w.sent(); got != "delete, create" {
				t.Errorf("sent %q, want one delete and one create", got)
			}
			if uid := w.liveUID(); uid == "" || uid == first {
				t.Errorf("the platform has %q after the replacement of %q", uid, first)
			}
			w.settled()
		})
	}
}

// TestAnUpdateWithoutARefreshDropsWhatTheTakeoverShowed checks that planning
// an update without a refresh clears the previous takeover's node removals.
func TestAnUpdateWithoutARefreshDropsWhatTheTakeoverShowed(t *testing.T) {
	t.Parallel()
	w := scaled(t, 4)
	w.applies()
	if got := rowText(t, w.row, takeoverShrinkAttribute); !strings.Contains(got, "gpu-workers from 4 to 1") {
		t.Fatalf("the row of the takeover says %q", got)
	}
	w.set(map[string]any{nameDisplayName: "renamed"})
	p := w.core().start()
	planned := p.plan(w.row.value, w.row.private)
	done := p.apply(t.Context(), w.row.value, planned)
	if errs := diagnosticErrors(done.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	if why := incompatible(tftypes.NewAttributePath(), planned.state, done.state); why != "" {
		t.Errorf("Terraform would refuse the result: %s", why)
	}
	if got := rowText(t, &coreRow{value: done.state}, takeoverShrinkAttribute); got != "" {
		t.Errorf("the row still says %q", got)
	}
}
