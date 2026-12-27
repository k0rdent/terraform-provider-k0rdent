package provider

import (
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const addedNetworkOwner = "server"

type networkTagResume struct{ *resumeTagFixture }

func startNetworkTagResume(t *testing.T, owner string) *networkTagResume {
	t.Helper()
	w := &networkTagResume{newResumeTagFixture(t, "network", owner)}
	first := w.create(t)
	if !keptInterrupt(first.diags) || !r3Marker(t, first.private) {
		t.Fatalf("expected an interrupted create kept untainted, got %v", diagnosticErrors(first.diags))
	}
	w.prior, w.private = w.run.read(first.state, first.private)
	if stateOf(t, w.prior) != "creating" || !r3Marker(t, w.private) {
		t.Fatal("refresh lost the unfinished create")
	}
	checkResumeTags(t, w.prior, owner)
	return w
}

func (w *networkTagResume) plan(t *testing.T, want tftypes.Value) protoPlan {
	t.Helper()
	plan := w.run.plan(w.prior, w.private)
	if len(plan.replace) != 0 || plan.state.Equal(w.prior) {
		t.Fatalf("expected an in-place update, got %s", plan.state)
	}
	if got := recoveryValue(t, plan.state, tagsAllAttribute); !got.Equal(want) {
		t.Fatalf("planned tags_all = %s, want %s", got, want)
	}
	return plan
}

func (w *networkTagResume) settle(t *testing.T, plan protoPlan) applied {
	t.Helper()
	if !onlyResume(plan.state, w.prior) {
		t.Fatal("the plan includes an edit")
	}
	w.platform.settle()
	got := w.run.apply(t.Context(), w.prior, plan)
	w.checkWrites(t, 0)
	if stateOf(t, got.state) != "active" || r3Marker(t, got.private) {
		t.Fatalf("expected active state with the create marker cleared, got %s and %v", got.state, diagnosticErrors(got.diags))
	}
	return got
}

func (w *networkTagResume) checkClean(t *testing.T, got applied, owner string) {
	t.Helper()
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	w.checkConvergence(t, got, owner)
}

func TestNetworkResumeKeepsKnownTags(t *testing.T) {
	for _, tc := range []struct{ name, owner string }{
		{"explicit tags", ""}, {"inherited tag", initialTagOwner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startNetworkTagResume(t, tc.owner)
			plan := w.plan(t, resumeTeamTags(tc.owner))
			w.checkClean(t, w.settle(t, plan), tc.owner)
		})
	}
}

// Change the GET response only after planning. Leave the ownership tags intact.
func (w *networkTagResume) drift(t *testing.T, owner string) {
	t.Helper()
	w.platform.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Method != http.MethodGet || body["state"] != "active" {
			return
		}
		tags, ok := body["tags"].(map[string]any)
		if !ok || tags["team"] != "ml" {
			t.Error("expected the original team tag")
			return
		}
		changed := maps.Clone(tags)
		if owner == "" {
			delete(changed, "owner")
		} else {
			changed["owner"] = owner
		}
		body["tags"] = changed
	})
}

func checkNetworkTagDrift(t *testing.T, got applied, owner string) {
	t.Helper()
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 {
		t.Fatalf("expected one error about tag drift, got %v", errs)
	}
	containsAll(t, "tag drift", errs[0], tagsAllAttribute, "Plan again")
	// The confirmed read includes a new server tag in both maps.
	want := resumeTeamTags(owner)
	for _, key := range []string{"tags", tagsAllAttribute} {
		if v := recoveryValue(t, got.state, key); !v.Equal(want) {
			t.Fatalf("confirmed %s = %s, want %s", key, v, want)
		}
	}
}

func TestNetworkResumeReportsTagDrift(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"server adds a tag", "", addedNetworkOwner}, {"inherited tag disappears", initialTagOwner, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startNetworkTagResume(t, tc.before)
			plan := w.plan(t, resumeTeamTags(tc.before))
			w.drift(t, tc.after)
			got := w.settle(t, plan)
			checkNetworkTagDrift(t, got, tc.after)
			fresh, private := w.run.read(got.state, got.private)
			if !fresh.Equal(got.state) || r3Marker(t, private) {
				t.Fatalf("refresh changed the confirmed state to %s", fresh)
			}
			next := w.run.plan(fresh, private)
			if len(next.replace) != 0 || next.state.Equal(fresh) {
				t.Fatal("expected a tag edit after drift")
			}
			checkResumeTags(t, next.state, tc.before)
			w.checkWrites(t, 0)
		})
	}
}

func (w *networkTagResume) setInput(t *testing.T, input string, value tftypes.Value) {
	t.Helper()
	if input == defaultTagsAttribute {
		w.configure(t, value)
		return
	}
	w.run.config = withValues(t, w.run.config, map[string]tftypes.Value{input: value})
}

func TestNetworkResumeDefersTagsForUnknownInputs(t *testing.T) {
	unknown := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	partial := tftypes.NewValue(unknownResumeTags().Type(), map[string]tftypes.Value{"team": unknown})
	for _, tc := range []struct {
		name, input       string
		pending, resolved tftypes.Value
	}{
		{"tags", "tags", unknownResumeTags(), resumeTeamTags("")},
		{"team value", "tags", partial, resumeTeamTags("")},
		{"default tags", defaultTagsAttribute, unknownResumeTags(), resumeOwnerDefaults(initialTagOwner)},
		{"description", nameDescription, unknown, tftypes.NewValue(tftypes.String, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := startNetworkTagResume(t, initialTagOwner)
			w.setInput(t, tc.input, tc.pending)
			initial := w.plan(t, unknownResumeTags())
			if tc.input != defaultTagsAttribute && !recoveryValue(t, initial.state, tc.input).Equal(tc.pending) {
				t.Fatalf("plan changed the unresolved %s input", tc.input)
			}
			w.setInput(t, tc.input, tc.resolved)
			final := w.plan(t, resumeTeamTags(initialTagOwner))
			w.checkClean(t, w.settle(t, final), initialTagOwner)
		})
	}
}

func TestNetworkResumeAppliesChangedDefaultTags(t *testing.T) {
	t.Run("known", func(t *testing.T) {
		w := startNetworkTagResume(t, initialTagOwner)
		link := w.refreshWithDefaults(t, resumeOwnerDefaults(updatedTagOwner))
		w.applyChangedDefaults(t, w.run.plan(w.prior, w.private), link)
	})
	t.Run("resolved_at_apply", func(t *testing.T) {
		w := startNetworkTagResume(t, initialTagOwner)
		link := w.refreshWithDefaults(t, unknownResumeTags())
		initial := w.plan(t, unknownResumeTags())
		w.configure(t, resumeOwnerDefaults(updatedTagOwner))
		final := w.run.plan(w.prior, w.private)
		// Every known value, including self_link, must survive replanning.
		conforms(t, initial.state, final.state)
		w.applyChangedDefaults(t, final, link)
	})
}

func (w *networkTagResume) refreshWithDefaults(t *testing.T, defaults tftypes.Value) string {
	t.Helper()
	w.configure(t, defaults)
	// Refresh under the new provider configuration. The old default
	// still belongs to the provider, even when its new value is unknown.
	w.platform.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+w.platform.id) {
			body["selfLink"] = r.URL.Path
		}
	})
	w.prior, w.private = w.run.read(w.prior, w.private)
	checkResumeTags(t, w.prior, initialTagOwner)
	link := stringFromState(t, w.prior, nameSelfLink)
	if link == nil || *link == "" || stateOf(t, w.prior) != creatingState || !r3Marker(t, w.private) {
		t.Fatal("expected a pending network with a known self_link")
	}
	return *link
}

func (w *networkTagResume) applyChangedDefaults(t *testing.T, plan protoPlan, link string) {
	t.Helper()
	if len(plan.replace) != 0 || plan.state.Equal(w.prior) {
		t.Fatal("expected an in-place network update")
	}
	if all := recoveryValue(t, plan.state, tagsAllAttribute); !all.Equal(resumeTeamTags(updatedTagOwner)) {
		t.Errorf("resolved plan lost the default edit, tags_all = %s", all)
	}
	w.checkWrites(t, 0)
	uid := protocolPrivateUID(t, w.private)
	w.observeDefaultEdit(t, link, uid)
	got := w.run.apply(t.Context(), w.prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	if n := w.platform.sent(http.MethodPatch, link); n != 1 {
		t.Errorf("resume apply sent %d network PATCH requests, want 1", n)
	}
	conforms(t, plan.state, got.state)
	if stateOf(t, got.state) != "active" || r3Marker(t, got.private) || protocolPrivateUID(t, got.private) != uid {
		t.Fatal("apply failed to settle the original network")
	}
	if !recoveryValue(t, got.state, nameSelfLink).Equal(str(link)) {
		t.Error("apply changed the network self_link")
	}
	w.checkConvergence(t, got, updatedTagOwner)
	w.checkWrites(t, 1)
}

func (w *networkTagResume) observeDefaultEdit(t *testing.T, link, uid string) {
	t.Helper()
	var confirmed atomic.Bool
	w.platform.setAnswer(func(r *http.Request, body map[string]any) {
		if r.URL.Path != link {
			if r.Method == http.MethodPatch {
				t.Error("PATCH targeted another network")
			}
			return
		}
		body["selfLink"] = link
		if body["uid"] != uid {
			t.Error("network UID changed during recovery")
		}
		switch r.Method {
		case http.MethodGet:
			switch body["state"] {
			case creatingState:
				// Return this pending observation before the next GET sees active.
				w.platform.settle()
			case "active":
				confirmed.Store(true)
			}
		case http.MethodPatch:
			checkResumeTagPatch(t, body, confirmed.Load())
		}
	})
}
