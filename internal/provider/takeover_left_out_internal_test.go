package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// omittedSetting is a setting that the object has from an earlier run and that the
// configuration no longer names.
type omittedSetting struct {
	kind, name string
	// had is what the earlier run configured, and without is what the
	// configuration has in its place now. Mostly that's nothing.
	had, without map[string]any
	// empty is an explicit empty value for it, if an apply can send one.
	empty map[string]any
	// field is where the platform shows the setting, under below if that's set.
	field, below string
	// seed is a part of the setting's JSON that only had puts there.
	seed string
	// clears is set for a setting that Terraform owns as a whole. The plan after
	// the takeover shows its removal.
	clears bool
}

func omittedSettings() []omittedSetting {
	pool := func(set map[string]any) map[string]any {
		return map[string]any{"node_pool": map[string]any{"gpu-workers": set}}
	}
	user := map[string]any{"username": "ops", "ssh_public_keys": []any{keyA}}
	out := []omittedSetting{
		{kind: ownership.Cluster, name: "groups", had: map[string]any{nameSecurityGroups: []any{"guard"}}, seed: "guard",
			empty: map[string]any{nameSecurityGroups: []any{}}, field: "securityGroups"},
		{kind: ownership.Cluster, name: "storage", had: map[string]any{nameStorageCeiling: 200}, seed: "200", field: "storage"},
		{kind: ownership.Cluster, name: "node pools", had: pool(map[string]any{"node_count": 2}), seed: `"nodeCount":2`, field: "nodePools"},
		{kind: ownership.Cluster, name: "pool labels", had: pool(map[string]any{"node_count": 1, "labels": map[string]any{"team": "blue"}}), seed: "blue",
			without: pool(map[string]any{"node_count": 1}), field: "nodePools"},
		{kind: ownership.Cluster, name: "SSH users", had: map[string]any{nameSSHAccess: []any{user}}, seed: "ops", below: "/ssh-access"},
		{kind: ownership.FileStore, name: "consumers", had: map[string]any{nameConsumers: map[string]any{"10.0.0.4": map[string]any{}}}, seed: "10.0.0.4",
			empty: map[string]any{nameConsumers: map[string]any{}}, field: "consumers", clears: true},
	}
	for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.SecurityGroup, ownership.FileStore, ownership.InstanceGroup, ownership.Project} {
		out = append(out,
			omittedSetting{kind: kind, name: "display name", had: map[string]any{nameDisplayName: "ours"}, seed: "ours",
				empty: map[string]any{nameDisplayName: ""}, field: "displayName", clears: true},
			omittedSetting{kind: kind, name: "description", had: map[string]any{nameDescription: "ours"}, seed: "ours",
				empty: map[string]any{nameDescription: ""}, field: "description", clears: true})
	}
	for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.SecurityGroup} {
		out = append(out, omittedSetting{kind: kind, name: "tags", had: map[string]any{"tags": map[string]any{"team": "blue"}}, seed: "blue",
			empty: map[string]any{"tags": map[string]any{}}, field: "tags", clears: true})
	}
	return out
}

// takeoverProofs are the ways to prove an object of the kind to a takeover.
func takeoverProofs(kind string) map[string]ownership.Proof {
	switch kind {
	case ownership.InstanceGroup:
		return map[string]ownership.Proof{adoptUIDAttribute: ownership.NoProof}
	case ownership.FileStore, ownership.Project:
		return map[string]ownership.Proof{createTokenAttribute: ownership.DerivedProof, adoptUIDAttribute: ownership.NoProof}
	}
	return map[string]ownership.Proof{createTokenAttribute: ownership.TokenProof, adoptUIDAttribute: ownership.NoProof}
}

// foundAgain is the object that an earlier run made with some settings, whose
// state is lost. The configuration proves it, and has other settings now.
func foundAgain(t *testing.T, kind string, proof ownership.Proof, had, now map[string]any) *ownedWorld {
	t.Helper()
	w := start(t, kind, ownership.NoRow, ownership.Absent, proof)
	if kind == ownership.Cluster {
		w.p.must(http.MethodPost, w.scope()+"/networking/security-groups", map[string]any{
			"id": "guard", "rules": map[string]any{"ingress": []any{}, "egress": []any{}},
		})
		w.p.await(w.scope()+"/networking/security-groups/guard", settledState)
	}
	w.losesState(had, now)
	return w
}

// losesState creates the object with the original settings, discards its
// state, and configures different settings while retaining proof of ownership.
func (w *ownedWorld) losesState(had, now map[string]any) {
	w.t.Helper()
	plain := w.config
	w.set(had)
	w.applies()
	w.at = rowText(w.t, w.row, "id")
	w.uid, w.row, w.applying = w.liveUID(), nil, false
	w.config = plain
	w.set(now)
	if w.cell.Proof == ownership.NoProof {
		w.set(map[string]any{adoptUIDAttribute: w.uid})
	}
	w.p.forget()
}

// reads is what the platform answers for a path below the object.
func (w *ownedWorld) reads(below string) any {
	w.t.Helper()
	status, raw := w.p.call(http.MethodGet, w.path()+below, nil)
	var got any
	if err := json.Unmarshal(raw, &got); err != nil || status != http.StatusOK {
		w.t.Fatalf("read %s: %d %v", w.path()+below, status, err)
	}
	return got
}

// shows is the setting as the platform has it.
func (s omittedSetting) shows(w *ownedWorld) any {
	w.t.Helper()
	got := w.reads(s.below)
	object, ok := got.(map[string]any)
	if !ok || s.field == "" {
		return got
	}
	return object[s.field]
}

// found is the object of an earlier run with this setting, and what the
// platform shows for it.
func (s omittedSetting) found(t *testing.T, proof ownership.Proof, now map[string]any) (*ownedWorld, any) {
	t.Helper()
	w := foundAgain(t, s.kind, proof, s.had, now)
	before := s.shows(w)
	raw, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), s.seed) {
		t.Fatalf("the platform starts with %s, which isn't %v", raw, s.had)
	}
	return w, before
}

// isEmpty reports a value that no configuration gave. The provider's own tag
// isn't one that a configuration gives.
func isEmpty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		for key := range v {
			if !isOwnershipTag(key) {
				return false
			}
		}
		return true
	}
	return false
}

// wentOut checks that the last update emptied the setting, and that any other
// field in it has the value from before.
func (s omittedSetting) wentOut(w *ownedWorld, before any) {
	w.t.Helper()
	if v, sent := w.p.patched[s.field]; !sent || !isEmpty(v) {
		w.t.Errorf("the update is %v, want an empty %s in it", w.p.patched, s.field)
	}
	object, ok := before.(map[string]any)
	if !ok {
		w.t.Fatalf("the object is %T", before)
	}
	for field, v := range w.p.patched {
		if field != s.field && (!isEmpty(v) || !isEmpty(object[field])) && !reflect.DeepEqual(v, object[field]) {
			w.t.Errorf("the update changes %s from %v to %v", field, object[field], v)
		}
	}
	if left := s.shows(w); !isEmpty(left) {
		w.t.Errorf("the platform still has %v", left)
	}
}

// TestATakeoverKeepsWhatTheConfigurationLeavesOut checks that takeover
// preserves omitted settings without sending them. If Terraform manages a
// setting, the next plan proposes removing it.
func TestATakeoverKeepsWhatTheConfigurationLeavesOut(t *testing.T) {
	t.Parallel()
	for _, s := range omittedSettings() {
		for by, proof := range takeoverProofs(s.kind) {
			t.Run(fmt.Sprintf("%s/%s/%s", s.kind, s.name, by), func(t *testing.T) {
				t.Parallel()
				w, before := s.found(t, proof, s.without)
				w.applies()
				if got := w.sent(); got != "" {
					t.Errorf("the takeover sent %q", got)
				}
				if after := s.shows(w); !reflect.DeepEqual(before, after) {
					t.Fatalf("the platform had %v and has %v after the takeover", before, after)
				}
				w.keeps(w.uid)
				if !s.clears {
					w.settled()
					return
				}
				w.p.forget()
				object := w.reads("")
				if done := w.apply(); done.failed() || done.action != coreUpdate || w.sent() != "update" {
					t.Fatalf("want the next plan to show the removal, got %q, sent %q: %q %q", done.action, w.sent(), done.planErrs, done.applyErrs)
				}
				s.wentOut(w, object)
				w.keeps(w.uid)
				w.settled()
			})
		}
	}
}

// An empty value in the configuration is a setting like any other, so the
// takeover sends it.
func TestATakeoverSendsAnExplicitEmptyValue(t *testing.T) {
	t.Parallel()
	for _, s := range omittedSettings() {
		if s.empty == nil {
			continue
		}
		for by, proof := range takeoverProofs(s.kind) {
			t.Run(fmt.Sprintf("%s/%s/%s", s.kind, s.name, by), func(t *testing.T) {
				t.Parallel()
				w, _ := s.found(t, proof, s.empty)
				object := w.reads("")
				w.applies()
				if got := w.sent(); got != "update" {
					t.Errorf("the takeover sent %q", got)
				}
				s.wentOut(w, object)
				w.keeps(w.uid)
				w.settled()
			})
		}
	}
}

// resolves are the settings whose value the plan doesn't know. At apply it's
// null, which leaves the setting out, or an empty value, which removes it.
func (s omittedSetting) resolves() map[string]map[string]any {
	out := map[string]map[string]any{}
	if s.empty == nil {
		return out
	}
	null, empty := map[string]any{}, map[string]any{}
	for name, v := range s.empty {
		null[name], empty[name] = later{nil}, later{v}
	}
	return map[string]map[string]any{"null": null, "empty": empty}
}

// resolved checks a takeover whose setting was unknown at plan.
func (s omittedSetting) resolved(w *ownedWorld, done coreRun, to string, before, object any) {
	w.t.Helper()
	if done.failed() || done.action != coreCreate {
		w.t.Fatalf("the takeover is %q: %q %q", done.action, done.planErrs, done.applyErrs)
	}
	if to == "empty" {
		if w.sent() != "update" {
			w.t.Errorf("the takeover sent %q", w.sent())
		}
		s.wentOut(w, object)
	} else if after := s.shows(w); w.sent() != "" || !reflect.DeepEqual(before, after) {
		w.t.Errorf("the takeover sent %q, and the platform had %v and has %v", w.sent(), before, after)
	}
	w.keeps(w.uid)
}

// TestATakeoverWithASettingThatIsKnownAtApply checks both ways an unknown
// setting can resolve at apply. Takeover sends an explicit empty value and
// omits a null value.
func TestATakeoverWithASettingThatIsKnownAtApply(t *testing.T) {
	t.Parallel()
	for _, s := range omittedSettings() {
		for by, proof := range takeoverProofs(s.kind) {
			for to, now := range s.resolves() {
				t.Run(fmt.Sprintf("%s/%s/%s/%s", s.kind, s.name, to, by), func(t *testing.T) {
					t.Parallel()
					w, before := s.found(t, proof, now)
					object := w.reads("")
					done := w.apply()
					s.resolved(w, done, to, before, object)
				})
			}
		}
	}
}

// TestAccOwnership_ATakeoverWithASettingKnownAtApply runs the takeovers above on
// the real CLI, where the value comes from a resource of the same apply.
func TestAccOwnership_ATakeoverWithASettingKnownAtApply(t *testing.T) {
	cli := cliUnderTest(t)
	for _, s := range omittedSettings() {
		for by, proof := range takeoverProofs(s.kind) {
			for to, now := range s.resolves() {
				t.Run(fmt.Sprintf("%s/%s/%s/%s", s.kind, s.name, to, by), func(t *testing.T) {
					t.Parallel()
					w, before := s.found(t, proof, now)
					w.cli = cli
					object := w.reads("")
					s.resolved(w, w.onTheCLI().apply(t.Context(), nil), to, before, object)
				})
			}
		}
	}
}

// An update sends a consumer's failed grant again. A takeover whose
// configuration names no consumers doesn't, whatever else it changes.
func TestATakeoverSendsNoGrantTheConfigurationLeavesOut(t *testing.T) {
	t.Parallel()
	const consumer = "10.0.0.4"
	for name, named := range map[string]bool{"left out": false, "configured": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			had := map[string]any{nameConsumers: map[string]any{consumer: map[string]any{}}}
			now := map[string]any{nameDescription: "new"}
			if named {
				maps.Copy(now, had)
			}
			w := foundAgain(t, ownership.FileStore, ownership.NoProof, had, now)
			w.p.showAs(w.uid, func(o map[string]any) {
				o["consumerStatus"] = []any{map[string]any{
					"ref": consumer, "state": "failed", "stateReason": "GROUP_MEMBERSHIP_DRIFTED", "resolvedAddresses": []any{consumer},
				}}
			})
			w.applies()
			if w.sent() != "update" || w.p.patched["description"] != "new" {
				t.Fatalf("sent %q with %v", w.sent(), w.p.patched)
			}
			if _, sent := w.p.patched["consumers"]; sent != named {
				t.Errorf("the update has %v, want consumers in it: %v", w.p.patched, named)
			}
		})
	}
}

// TestAccOwnership_ATakeoverKeepsWhatIsLeftOut runs the takeovers above on the
// real CLI, which has its own rules for what a plan proposes for a setting that
// is left out.
func TestAccOwnership_ATakeoverKeepsWhatIsLeftOut(t *testing.T) {
	cli := cliUnderTest(t)
	for _, s := range omittedSettings() {
		for by, proof := range takeoverProofs(s.kind) {
			t.Run(fmt.Sprintf("%s/%s/%s", s.kind, s.name, by), func(t *testing.T) {
				t.Parallel()
				w, before := s.found(t, proof, s.without)
				w.cli = cli
				done := w.onTheCLI().apply(t.Context(), nil)
				if after := s.shows(w); done.failed() || w.sent() != "" || !reflect.DeepEqual(before, after) {
					t.Fatalf("sent %q, and the platform had %v and has %v: %q %q", w.sent(), before, after, done.planErrs, done.applyErrs)
				}
				w.keeps(w.uid)
				want := coreNoOp
				if s.clears {
					want = coreUpdate
				}
				if next := w.onTheCLI().apply(t.Context(), done.row); next.failed() || next.action != want {
					t.Fatalf("the next plan is %q, want %q: %q %q", next.action, want, next.planErrs, next.applyErrs)
				}
				w.keeps(w.uid)
			})
		}
	}
}
