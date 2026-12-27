package provider

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// tagChange is a run with some tags and default tags, and what the
// configuration has instead now.
type tagChange struct {
	name                   string
	had, hadDefaults       map[string]any
	now, defaults, becomes map[string]any
}

func tagged(tags map[string]any) map[string]any {
	if tags == nil {
		return nil
	}
	return map[string]any{"tags": tags}
}

// tagsLeft are the live tags without the create token.
func (w *ownedWorld) tagsLeft() map[string]any {
	w.t.Helper()
	tags := w.tags()
	maps.DeleteFunc(tags, func(key string, _ any) bool { return isOwnershipTag(key) })
	return tags
}

// The provider's default tags count as configured. A takeover sends them beside
// the tags that the object has, and nothing else.
func TestATakeoverSendsDefaultTags(t *testing.T) {
	t.Parallel()
	for _, c := range []tagChange{
		{name: "a new one", had: map[string]any{"team": "blue"}, defaults: map[string]any{"cost": "7"},
			becomes: map[string]any{"team": "blue", "cost": "7"}},
		{name: "another value", had: map[string]any{"team": "blue"}, hadDefaults: map[string]any{"cost": "6"}, defaults: map[string]any{"cost": "7"},
			becomes: map[string]any{"team": "blue", "cost": "7"}},
		{name: "a tag of the resource wins", had: map[string]any{"team": "blue", "cost": "6"}, now: map[string]any{"cost": "5"}, defaults: map[string]any{"cost": "7", "env": "x"},
			becomes: map[string]any{"cost": "5", "env": "x"}},
	} {
		for _, kind := range []string{ownership.Cluster, ownership.Network, ownership.SecurityGroup} {
			for by, proof := range takeoverProofs(kind) {
				t.Run(fmt.Sprintf("%s/%s/%s", kind, c.name, by), func(t *testing.T) {
					t.Parallel()
					w := start(t, kind, ownership.NoRow, ownership.Absent, proof)
					w.defaults = c.hadDefaults
					w.losesState(tagged(c.had), tagged(c.now))
					w.defaults = c.defaults
					before, token := w.tagsLeft(), w.tags()[createTokenTag()]
					seeded := maps.Clone(c.had)
					maps.Copy(seeded, c.hadDefaults)
					if !reflect.DeepEqual(before, seeded) || token == nil {
						t.Fatalf("the platform starts with %v and the token %v, want %v", before, token, seeded)
					}
					w.applies()
					if fields := slices.Collect(maps.Keys(w.p.patched)); w.sent() != "update" || !slices.Equal(fields, []string{"tags"}) {
						t.Errorf("the takeover sent %q with %v, want the tags alone", w.sent(), w.p.patched)
					}
					if got := w.tagsLeft(); !reflect.DeepEqual(got, c.becomes) || w.tags()[createTokenTag()] != token {
						t.Errorf("the platform has %v after the takeover, want %v and the token %v", w.tags(), c.becomes, token)
					}
					w.keeps(w.uid)
				})
			}
		}
	}
}

// peeringTagChanges are changes to a peering, whose tags the API can't change.
// Those in kept only change what the default tags give it.
func peeringTagChanges() (kept, refused []tagChange) {
	blue, red := map[string]any{"team": "blue"}, map[string]any{"team": "red"}
	six, seven := map[string]any{"cost": "6"}, map[string]any{"cost": "7"}
	kept = []tagChange{
		{name: "nothing"},
		{name: "a new default tag", defaults: seven},
		{name: "a new default tag beside its own", had: blue, now: blue, defaults: seven},
		{name: "another value of a default tag", hadDefaults: six, defaults: seven},
		{name: "another value of a default tag beside its own", had: blue, hadDefaults: six, now: blue, defaults: seven},
		{name: "a tag that becomes a default tag", had: seven, defaults: seven},
		{name: "a default tag that becomes its own", hadDefaults: seven, now: seven},
	}
	refused = []tagChange{
		{name: "another tag", had: blue, now: red},
		{name: "another tag, new default tag", had: blue, now: red, defaults: seven},
		{name: "a tag that's gone", had: blue},
		{name: "a tag that's gone, new default tag", had: blue, defaults: seven},
		{name: "a tag it lacks", now: blue},
	}
	return kept, refused
}

func (c tagChange) peering(t *testing.T, proof ownership.Proof) *ownedWorld {
	t.Helper()
	w := start(t, ownership.VPCPeering, ownership.NoRow, ownership.Absent, proof)
	w.defaults = c.hadDefaults
	w.losesState(tagged(c.had), tagged(c.now))
	w.defaults = c.defaults
	seeded := map[string]any{}
	maps.Copy(seeded, c.had)
	maps.Copy(seeded, c.hadDefaults)
	if got := w.tagsLeft(); !reflect.DeepEqual(got, seeded) {
		t.Fatalf("the peering starts with the tags %v, want %v", got, seeded)
	}
	return w
}

// If only default tags differ, an ordinary plan warns that the peering keeps
// the tags it was made with. A takeover does the same, and no later plan
// replaces the peering.
func TestAPeeringTakeoverKeepsTagsThatOnlyDefaultTagsChange(t *testing.T) {
	t.Parallel()
	kept, _ := peeringTagChanges()
	for _, c := range kept {
		t.Run(c.name+"/with its row", func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.VPCPeering, ownership.NoRow, ownership.Absent, ownership.TokenProof)
			plain := w.config
			w.defaults = c.hadDefaults
			w.set(tagged(c.had))
			w.applies()
			w.at, w.uid, w.config, w.defaults = rowText(t, w.row, "id"), w.liveUID(), plain, c.defaults
			w.set(tagged(c.now))
			w.p.forget()
			c.keptAsOrdinary(w, w.core().apply(t.Context(), w.row), w.core().apply)
		})
		for by, proof := range takeoverProofs(ownership.VPCPeering) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := c.peering(t, proof)
				c.keptAsOrdinary(w, w.core().apply(t.Context(), nil), w.core().apply)
			})
		}
	}
}

// TestAccOwnership_APeeringTakeoverKeepsTags runs the takeovers above on the
// real CLI, which compares every planned value with the one that gets saved.
func TestAccOwnership_APeeringTakeoverKeepsTags(t *testing.T) {
	cli := cliUnderTest(t)
	kept, _ := peeringTagChanges()
	for _, c := range kept {
		for by, proof := range takeoverProofs(ownership.VPCPeering) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := c.peering(t, proof)
				w.cli = cli
				c.keptAsOrdinary(w, w.onTheCLI().apply(t.Context(), nil), w.onTheCLI().apply)
			})
		}
	}
}

// keptAsOrdinary checks a takeover of the peering and the applies after it.
func (c tagChange) keptAsOrdinary(w *ownedWorld, done coreRun, apply func(context.Context, *coreRow) coreRun) {
	w.t.Helper()
	before := w.tags()
	warned := func(said []string) bool {
		return slices.ContainsFunc(said, func(s string) bool {
			return strings.Contains(s, "keeps the tags it was created with")
		})
	}
	for _, step := range []string{"the takeover", "the next apply", "the one after"} {
		if done.failed() || w.sent() != "" {
			w.t.Fatalf("%s sent %q and failed: %q %q", step, w.sent(), done.planErrs, done.applyErrs)
		}
		if step != "the takeover" && done.action != coreNoOp {
			w.t.Errorf("%s plans %q", step, done.action)
		}
		if differs := !reflect.DeepEqual(c.wantsTags(), w.tagsLeft()); warned(done.planWarns) != differs {
			w.t.Errorf("%s warns that the tags stay: %v, want %v: %q", step, !differs, differs, done.planWarns)
		}
		w.row = done.row
		if w.row == nil || w.row.tainted || rowText(w.t, w.row, "uid") != w.uid {
			w.t.Fatalf("%s left the row %+v", step, w.row)
		}
		w.keeps(w.uid)
		done = apply(w.t.Context(), w.row)
	}
	if got := w.tags(); !reflect.DeepEqual(got, before) {
		w.t.Errorf("the peering has %v, want %v", got, before)
	}
}

// wantsTags are the tags that the configuration and the default tags ask for.
func (c tagChange) wantsTags() map[string]any {
	out := map[string]any{}
	maps.Copy(out, c.defaults)
	maps.Copy(out, c.now)
	return out
}

// If the resource's own tags differ, taking the peering over would make the
// next plan replace it. So the takeover is refused and names them.
func TestAPeeringTakeoverRefusesOtherTags(t *testing.T) {
	t.Parallel()
	_, refused := peeringTagChanges()
	for _, c := range refused {
		for by, proof := range takeoverProofs(ownership.VPCPeering) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := c.peering(t, proof)
				before := w.tags()
				done := w.apply()
				if len(done.planErrs) > 0 || len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
					t.Fatalf("sent %q and left %+v: %q %q", w.sent(), done.row, done.planErrs, done.applyErrs)
				}
				if said := strings.Join(done.applyErrs, "\n"); !strings.Contains(said, "another `tags` than the configuration") {
					t.Errorf("the error doesn't name the tags: %s", said)
				}
				if got := w.tags(); !reflect.DeepEqual(got, before) {
					t.Errorf("the peering has %v, want %v", got, before)
				}
				w.keeps(w.uid)
			})
		}
	}
}

// A subnet has no tags in its schema. The provider's default tags don't reach
// it, and a takeover doesn't compare them.
func TestASubnetTakeoverIgnoresDefaultTags(t *testing.T) {
	t.Parallel()
	for by, proof := range takeoverProofs(ownership.Subnet) {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Subnet, ownership.NoRow, ownership.Absent, proof)
			w.losesState(nil, nil)
			w.defaults = map[string]any{"cost": "7"}
			w.applies()
			if got := w.tagsLeft(); w.sent() != "" || len(got) > 0 {
				t.Fatalf("the takeover sent %q, and the subnet has the tags %v", w.sent(), got)
			}
			w.keeps(w.uid)
			w.settled()
		})
	}
}

// A replacement whose new name has a peering of ours takes it over with the
// tags it has if only default tags differ. Both plans and the delete half have
// to agree on that, or the row's own peering goes first or never.
func TestAReplacementComparesDefaultTags(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	kinds := ownership.Kinds()
	kind := kinds[slices.IndexFunc(kinds, func(k ownership.Kind) bool { return k.Name == ownership.VPCPeering })]
	n := 0
	for _, row := range []ownership.Row{ownership.ReadyRow, ownership.TaintedRow} {
		for name, own := range map[string]map[string]any{"only default tags": nil, "a tag of its own too": {"team": "red"}} {
			n++
			at := n
			t.Run(string(row)+"/"+name, func(t *testing.T) {
				t.Parallel()
				differs := own != nil
				w := newRenamedWorld(t, ownership.Replacement{
					Kind: kind, Row: row, Order: ownership.DeleteFirst, There: ownership.Ready,
					Proof: ownership.UIDProof, Differs: differs, Command: ownership.Apply,
				}, at, api)
				w.p.showAs(w.next.uid, func(o map[string]any) { o["tags"] = map[string]any{"cost": "6"} })
				w.defaults = map[string]any{"cost": "7"}
				if differs {
					w.set(tagged(own))
				}
				done := w.run()
				got := w.ended(done)
				want, _ := w.r.End()
				if want.Says = got.Says; got != want {
					t.Errorf("got %+v, want %+v: %q %q", got, want, done.planErrs, done.applyErrs)
				}
				if warned := strings.Join(done.planWarns, "\n"); strings.Contains(warned, "Apply refuses") != differs {
					t.Errorf("the plan says that apply refuses it: %t, want %t: %s", !differs, differs, warned)
				}
			})
		}
	}
}
